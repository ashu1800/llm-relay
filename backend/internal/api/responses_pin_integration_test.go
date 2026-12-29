package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"llm-relay/internal/config"
	"llm-relay/internal/model"
	"llm-relay/internal/relay"
	"llm-relay/internal/secure"
	"llm-relay/internal/store"
)

// 复刻 store.migrateLegacySchema 的新增列补齐（测试库的表可能早已存在，
// 实体无 gorm default 的 NOT NULL 列不能直接交给 AutoMigrate 加列）。
func migratePinTestColumns(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, stmt := range []string{
		"ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS upstream_protocol varchar(32) NOT NULL DEFAULT ''",
		"ALTER TABLE request_logs ADD COLUMN IF NOT EXISTS channel_key_id bigint NOT NULL DEFAULT 0",
		"ALTER TABLE request_logs ADD COLUMN IF NOT EXISTS channel_key_name varchar(64) NOT NULL DEFAULT ''",
		"ALTER TABLE request_logs ADD COLUMN IF NOT EXISTS protocol_passthrough boolean NOT NULL DEFAULT false",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("补列失败: %v", err)
		}
	}
}

type upstreamCallRecord struct {
	Path string
	Auth string
	Body string
}

func TestResponsesPinAndNativePassthroughPG(t *testing.T) {
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("需独立 PostgreSQL 测试库")
	}
	st, err := store.OpenByDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := st.DB()
	pool, _ := db.DB()
	// 先注册关闭池的 Cleanup：t.Cleanup 是 LIFO，后注册的数据清理先执行，最后才关连接池。
	t.Cleanup(func() {
		if pool != nil {
			_ = pool.Close()
		}
	})

	for _, stmt := range []string{
		"ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS cache_enabled boolean NOT NULL DEFAULT false",
		"ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS upstream_protocol varchar(32) NOT NULL DEFAULT ''",
		"CREATE TABLE IF NOT EXISTS request_logs (id bigserial PRIMARY KEY)",
		"CREATE TABLE IF NOT EXISTS request_payloads (id bigserial PRIMARY KEY, log_id bigint)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("预建表失败: %v", err)
		}
	}
	if err := db.AutoMigrate(&model.Channel{}, &model.ChannelKey{}, &model.ChannelModel{}, &model.APIKey{}); err != nil {
		t.Fatal(err)
	}
	migratePinTestColumns(t, db)
	if err := db.AutoMigrate(&model.RequestLog{}, &model.RequestPayload{}); err != nil {
		t.Fatal(err)
	}

	cipher, err := secure.NewCipher(strings.Repeat("k", 32))
	if err != nil {
		t.Fatal(err)
	}

	// ---- 假上游：Responses 密钥与 Chat 密钥各自的行为可编程 ----
	const (
		chatOnlyMarker = "CHAT_COMPLETION_KEY_WAS_USED"
		upstreamModel  = "gpt-upstream-resp"
	)
	nativeOKBody := `{"id":"resp_native_1","object":"response","created_at":1767000000,"status":"completed","model":"` + upstreamModel + `",` +
		`"output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thought"}],"encrypted_content":"ENC_BLOB_123"},` +
		`{"type":"web_search_call","id":"ws_1","status":"completed"},` +
		`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"native answer","annotations":[{"type":"url_citation","url":"https://example.com","title":"ex"}]}]}],` +
		`"output_text":"native answer","usage":{"input_tokens":25,"output_tokens":9,"total_tokens":34,"input_tokens_details":{"cached_tokens":5},"output_tokens_details":{"reasoning_tokens":4}}}`

	nativeOKSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_sse_1\",\"object\":\"response\",\"created_at\":1767000001,\"status\":\"in_progress\",\"model\":\"" + upstreamModel + "\",\"output\":[]}}\n\n" +
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":0,\"delta\":\"deep thought\"}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0,\"delta\":\"native stream answer\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse_1\",\"object\":\"response\",\"created_at\":1767000001,\"status\":\"completed\",\"model\":\"" + upstreamModel + "\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"native stream answer\",\"annotations\":[]}]}],\"usage\":{\"input_tokens\":30,\"output_tokens\":12,\"total_tokens\":42,\"input_tokens_details\":{\"cached_tokens\":10},\"output_tokens_details\":{\"reasoning_tokens\":6}}}}\n\n"

	nativeFailedSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fail_1\",\"object\":\"response\",\"created_at\":1767000002,\"status\":\"in_progress\",\"model\":\"" + upstreamModel + "\",\"output\":[]}}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_fail_1\",\"object\":\"response\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"upstream model crashed mid-stream\"}}}\n\n"

	type upstreamState struct {
		mu       sync.Mutex
		calls    []upstreamCallRecord
		respMode string // ok | auth401 | sse_ok | sse_fail
	}
	var us upstreamState
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth := r.Header.Get("Authorization")
		us.mu.Lock()
		us.calls = append(us.calls, upstreamCallRecord{Path: r.URL.Path, Auth: auth, Body: string(raw)})
		mode := us.respMode
		us.mu.Unlock()

		switch auth {
		case "Bearer sk-itest-pin-resp":
			switch mode {
			case "auth401":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid responses key","type":"invalid_request_error","code":"invalid_api_key"}}`))
				return
			case "sse_ok":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(nativeOKSSE))
				return
			case "sse_fail":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(nativeFailedSSE))
				return
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(nativeOKBody))
				return
			}
		case "Bearer sk-itest-pin-chat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-chatkey","object":"chat.completion","created":1767000003,"model":"` + upstreamModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"` + chatOnlyMarker + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":5,"total_tokens":16}}`))
			return
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unexpected key"}}`))
		}
	}))
	defer up.Close()

	setMode := func(m string) {
		us.mu.Lock()
		us.respMode = m
		us.mu.Unlock()
	}
	callsSnapshot := func() []upstreamCallRecord {
		us.mu.Lock()
		defer us.mu.Unlock()
		return append([]upstreamCallRecord(nil), us.calls...)
	}
	resetCalls := func() {
		us.mu.Lock()
		us.calls = nil
		us.mu.Unlock()
	}
	countChatCalls := func(calls []upstreamCallRecord) int {
		n := 0
		for _, c := range calls {
			if c.Auth == "Bearer sk-itest-pin-chat" {
				n++
			}
		}
		return n
	}

	// ---- 库夹具：渠道旧 protocol 列故意设成 openai-chat，不影响凭据各自协议 ----
	// Responses 凭据显式 protocol=openai-responses；Chat 凭据显式 protocol=openai-chat。
	// 两者都写死自己的协议，路由只看 channel_keys.protocol。
	ch := model.Channel{
		Name: "itest-pin-channel", BaseURL: up.URL, Currency: model.CurrencyUSD,
		Enabled: true, Protocol: model.ProtocolOpenAIChat, HealthStatus: "unknown",
	}
	if err := db.Create(&ch).Error; err != nil {
		t.Fatal(err)
	}
	encKey := func(plain string) string {
		e, err := cipher.Encrypt(plain)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	keyResp := model.ChannelKey{
		ChannelID: ch.ID, Name: "resp-cred", Protocol: model.ProtocolOpenAIResponses,
		APIKeyEnc: encKey("sk-itest-pin-resp"), APIKeyHint: "sk-****resp", Enabled: true, Priority: 1,
		Models: model.StringList{"itest-pin-mix"},
	}
	keyChat := model.ChannelKey{
		ChannelID: ch.ID, Name: "chat-cred", Protocol: model.ProtocolOpenAIChat,
		APIKeyEnc: encKey("sk-itest-pin-chat"), APIKeyHint: "sk-****chat", Enabled: true, Priority: 2, Models: model.StringList{},
	}
	if err := db.Create(&keyResp).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&keyChat).Error; err != nil {
		t.Fatal(err)
	}
	// keyChat 范围只覆盖共享模型 + 仅 Chat 模型；通过模型范围再验证一次「仅 Chat 模型绝不外泄给限定 Responses 的密钥」
	keyChat.Models = model.StringList{"itest-pin-mix", "itest-pin-chat-only"}
	if err := db.Model(&keyChat).Update("models", keyChat.Models).Error; err != nil {
		t.Fatal(err)
	}
	for _, pub := range []string{"itest-pin-mix", "itest-pin-chat-only"} {
		if err := db.Create(&model.ChannelModel{
			ChannelID: ch.ID, PublicName: pub, UpstreamName: upstreamModel, Enabled: true,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		db.Exec(`DELETE FROM request_payloads WHERE log_id IN (SELECT id FROM request_logs WHERE channel_id = ?)`, ch.ID)
		db.Exec(`DELETE FROM request_logs WHERE channel_id = ?`, ch.ID)
		db.Exec(`DELETE FROM channel_models WHERE channel_id = ?`, ch.ID)
		db.Exec(`DELETE FROM channel_keys WHERE channel_id = ?`, ch.ID)
		db.Exec(`DELETE FROM channels WHERE id = ?`, ch.ID)
		db.Exec(`DELETE FROM api_keys WHERE name LIKE 'itest-pin-%'`)
	})

	// ---- 服务与路由 ----
	cfg := config.Default()
	cfg.Relay.MaxRetries = 4 // 故意给足重试预算：如果过滤没生效，同渠道 Chat 密钥一定会被重试撞上
	stObj := relay.NewChannelState()
	router := relay.NewRouter(db, cipher)
	router.SetChannelState(stObj)
	svc := relay.NewService(db, router, relay.Options{
		MaxRetries: cfg.Relay.MaxRetries, FirstByteTimeout: 5 * time.Second,
	}, nil)
	svc.SetChannelState(stObj)
	logs := relay.NewLogWriterWithClientMap(db, 64, nil, relay.ClientMapOptions{Limit: 4, TTL: time.Hour})
	defer logs.CloseAndFlush(2*time.Second, nil)

	gin.SetMode(gin.TestMode)
	adminSrv := &Server{deps: &Deps{Store: st, Cipher: cipher, State: stObj, Config: cfg}, keys: newKeyCache(), lastTouch: map[uint]time.Time{}}
	srv := &Server{deps: &Deps{
		Config: cfg, Store: st, Cipher: cipher, Service: svc, Logs: logs, State: stObj,
	}}
	// 让转发热路径能读到测试密钥（直接塞进 keyCache 与 APIKey 实体，绕过 HTTP 鉴权）
	adminR := gin.New()
	adminR.POST("/keys", adminSrv.createKey)
	adminR.PUT("/keys/:id", adminSrv.updateKey)

	// 1) 管理接口创建限定 openai-responses 的下游密钥，并验证非法值被 400 拒绝
	callAdmin := func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		adminR.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	badCode, _ := callAdmin("POST", "/keys", `{"name":"itest-pin-bad","allowed_models":["itest-pin-mix"],"model_channels":{"itest-pin-mix":[`+fmt.Sprint(ch.ID)+`]},"upstream_protocol":"openai-embeddings"}`)
	if badCode != http.StatusBadRequest {
		t.Fatalf("非法限定值 openai-embeddings 应返回 400，实际 %d", badCode)
	}
	createdCode, createdBody := callAdmin("POST", "/keys",
		`{"name":"itest-pin-resp-only","allowed_models":["itest-pin-mix","itest-pin-chat-only"],"model_channels":{"itest-pin-mix":[`+
			fmt.Sprint(ch.ID)+`],"itest-pin-chat-only":[`+fmt.Sprint(ch.ID)+`]},"upstream_protocol":"openai-responses"}`)
	if createdCode != http.StatusOK {
		t.Fatalf("创建限定密钥失败: %d %v", createdCode, createdBody)
	}
	plainClientKey := createdBody["key"].(string)
	var apiKey model.APIKey
	if err := db.Where("name = ?", "itest-pin-resp-only").First(&apiKey).Error; err != nil {
		t.Fatal(err)
	}
	if apiKey.UpstreamProtocol != model.ProtocolOpenAIResponses {
		t.Fatalf("创建后 UpstreamProtocol 未落库: %+v", apiKey)
	}

	// 带真实下游密钥鉴权的转发路由
	r := gin.New()
	withKey := func(c *gin.Context) {
		cur := apiKey
		c.Set(ctxAPIKey, &cur)
		c.Next()
	}
	r.POST("/v1/responses", withKey, srv.responses)
	r.POST("/v1/chat/completions", withKey, srv.chatCompletions)
	r.GET("/v1/models", withKey, srv.listModels)

	doClient := func(method, path, body string) (int, string, http.Header) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+plainClientKey)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String(), w.Header()
	}

	waitLog := func(minID uint) model.RequestLog {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var entries []model.RequestLog
			if err := db.Where("api_key_id = ? AND id > ?", apiKey.ID, minID).Order("id DESC").Limit(1).Find(&entries).Error; err == nil && len(entries) > 0 {
				return entries[0]
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("超时未等到请求日志落库")
		return model.RequestLog{}
	}
	maxLogID := func() uint {
		var ids []uint
		db.Model(&model.RequestLog{}).Where("api_key_id = ?", apiKey.ID).Order("id DESC").Limit(1).Pluck("id", &ids)
		if len(ids) == 0 {
			return 0
		}
		return ids[0]
	}

	// 用例 1：Responses 入站 → Responses 凭据原生直通（保留 previous_response_id / encrypted_content / web_search / annotations）
	setMode("ok")
	resetCalls()
	beforeLogs := maxLogID()
	pinBody := `{"model":"itest-pin-mix","previous_response_id":"resp_previous_abc","store":false,"stream":false,` +
		`"text":{"verbosity":"high"},"tools":[{"type":"web_search"}],"input":"what is new?"}`
	code, respBody, _ := doClient("POST", "/v1/responses", pinBody)
	if code != http.StatusOK {
		t.Fatalf("限定 Responses 直通失败: status=%d body=%s", code, respBody)
	}
	if respBody != nativeOKBody {
		t.Errorf("客户端收到的非流式响应必须与上游原生 Responses 逐字节一致（含 encrypted_content / web_search_call / annotations）\n期望: %s\n实际: %s", nativeOKBody, respBody)
	}
	calls := callsSnapshot()
	if len(calls) != 1 || calls[0].Path != "/v1/responses" || calls[0].Auth != "Bearer sk-itest-pin-resp" {
		t.Fatalf("上游应恰好收到一次 Responses 调用，实际 %+v", calls)
	}
	if !strings.Contains(calls[0].Body, `"previous_response_id":"resp_previous_abc"`) ||
		!strings.Contains(calls[0].Body, `"type":"web_search"`) ||
		!strings.Contains(calls[0].Body, `"verbosity":"high"`) ||
		!strings.Contains(calls[0].Body, `"model":"`+upstreamModel+`"`) {
		t.Errorf("发往上游的原生请求未保留原生字段或模型映射: %s", calls[0].Body)
	}
	lg := waitLog(beforeLogs)
	if lg.ChannelKeyID != keyResp.ID || lg.ChannelKeyName != keyResp.Name ||
		lg.UpstreamProto != model.ProtocolOpenAIResponses || !lg.ProtocolPassthrough ||
		lg.InboundProto != model.ProtocolOpenAIResponses {
		t.Errorf("直通日志字段不符预期: key=%d/%q in=%s up=%s pt=%v", lg.ChannelKeyID, lg.ChannelKeyName, lg.InboundProto, lg.UpstreamProto, lg.ProtocolPassthrough)
	}
	if lg.PromptTokens != 20 || lg.CachedTokens != 5 || lg.CompletionTokens != 9 || lg.ReasoningTokens != 4 {
		t.Errorf("非流式直通 usage 计量错误: prompt=%d cached=%d completion=%d reasoning=%d", lg.PromptTokens, lg.CachedTokens, lg.CompletionTokens, lg.ReasoningTokens)
	}

	// 用例 2：Responses 密钥 401 失败 → 即便 MaxRetries=4 且同渠道有健康 Chat 密钥，也绝不跨协议降级；冷却期内后续请求同样不串
	setMode("auth401")
	resetCalls()
	beforeLogs = maxLogID()
	code, respBody, _ = doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"hello","stream":false}`)
	if code != http.StatusUnauthorized {
		t.Errorf("Responses 密钥 401 应如实返回 401（未被 Chat 接管成 200），实际 %d body=%s", code, respBody)
	}
	if strings.Contains(respBody, chatOnlyMarker) || countChatCalls(callsSnapshot()) != 0 {
		t.Fatalf("Responses 密钥失败后绝不能用 Chat 密钥接管，实际 chat 调用次数=%d body=%s", countChatCalls(callsSnapshot()), respBody)
	}
	lg = waitLog(beforeLogs)
	if lg.StatusCode != http.StatusUnauthorized || lg.UpstreamProto != model.ProtocolOpenAIResponses {
		t.Errorf("失败日志应如实记 401 且出站协议为 Responses（未被 Chat 接管），实际 status=%d up=%s", lg.StatusCode, lg.UpstreamProto)
	}

	// 紧接着第二次：resp-cred 已因 401 进入 30s 凭据冷却，候选在第一跳就被剔除 —— 依然绝不串到 Chat 密钥
	resetCalls()
	beforeLogs = maxLogID()
	code, respBody, _ = doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"hello again","stream":false}`)
	if code != http.StatusBadGateway {
		t.Errorf("唯一符合协议的上游凭据冷却中时应报无可用渠道（502），实际 %d body=%s", code, respBody)
	}
	if !strings.Contains(respBody, "openai-responses") {
		t.Errorf("无可用渠道错误应说明限定的上游协议，实际 %s", respBody)
	}
	if countChatCalls(callsSnapshot()) != 0 {
		t.Fatalf("凭据冷却接管时串到了 Chat 密钥！calls=%+v", callsSnapshot())
	}
	waitLog(beforeLogs)

	// 用例 3：/v1/models 只列出限定协议凭据真正能提供的模型；仅有 Chat 凭据的模型绝不列、也调不通
	setMode("ok")
	stObj.ClearKeyCooldown(keyResp.ID) // 清除冷却，专注测模型协议可见性
	code, modelsBody, _ := doClient("GET", "/v1/models", "")
	if code != http.StatusOK || !strings.Contains(modelsBody, "itest-pin-mix") || strings.Contains(modelsBody, "itest-pin-chat-only") {
		t.Errorf("/v1/models 应只列 Responses 凭据覆盖的模型，实际 %s", modelsBody)
	}
	resetCalls()
	beforeLogs = maxLogID()
	code, _, _ = doClient("POST", "/v1/responses", `{"model":"itest-pin-chat-only","input":"hi","stream":false}`)
	if code != http.StatusBadGateway || countChatCalls(callsSnapshot()) != 0 {
		t.Errorf("只有 Chat 凭据提供模型范围的模型对限定 Responses 的密钥不可用，实际 code=%d calls=%+v", code, callsSnapshot())
	}
	waitLog(beforeLogs)

	// 用例 4a：流式原生直通——SSE 字节与上游一致，用量从 response.completed.response.usage 抓取
	setMode("sse_ok")
	resetCalls()
	beforeLogs = maxLogID()
	code, sseBody, hdr := doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"stream please","stream":true}`)
	if code != http.StatusOK || !strings.Contains(hdr.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("流式直通请求失败: code=%d ct=%s body=%s", code, hdr.Get("Content-Type"), sseBody)
	}
	if sseBody != nativeOKSSE {
		t.Errorf("流式直通 SSE 必须与上游逐字节一致（保留 reasoning 事件、原生 output 项、不包 Chat delta）\n期望:\n%s\n实际:\n%s", nativeOKSSE, sseBody)
	}
	lg = waitLog(beforeLogs)
	if lg.StatusCode != http.StatusOK || !lg.ProtocolPassthrough ||
		lg.PromptTokens != 20 || lg.CachedTokens != 10 || lg.CompletionTokens != 12 || lg.ReasoningTokens != 6 {
		t.Errorf("流式直通日志计量/标记错误: status=%d pt=%v prompt=%d cached=%d completion=%d reasoning=%d",
			lg.StatusCode, lg.ProtocolPassthrough, lg.PromptTokens, lg.CachedTokens, lg.CompletionTokens, lg.ReasoningTokens)
	}

	// 用例 4b：流内 response.failed 原样透传给客户端（绝不补 response.completed 伪装成功），且日志如实记 502
	setMode("sse_fail")
	resetCalls()
	beforeLogs = maxLogID()
	code, sseFailBody, _ := doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"stream fail","stream":true}`)
	if code != http.StatusOK || !strings.Contains(sseFailBody, "response.failed") || strings.Contains(sseFailBody, "response.completed") {
		t.Errorf("response.failed 必须原样保留给客户端且不补完成事件: code=%d body=%s", code, sseFailBody)
	}
	lg = waitLog(beforeLogs)
	if lg.StatusCode != http.StatusBadGateway || !strings.Contains(lg.Error, "upstream model crashed mid-stream") {
		t.Errorf("流内 response.failed 应让日志记为 502 并带原因，实际 status=%d err=%q", lg.StatusCode, lg.Error)
	}

	// 用例 5：updateKey 传空串恢复不限制 → 冷却中的 Responses 凭据不再成为障碍，Chat 凭据可以接管并明确记为非直通（向后兼容默认行为）
	code, _ = callAdmin("PUT", fmt.Sprintf("/keys/%d", apiKey.ID), `{"upstream_protocol":""}`)
	if code != http.StatusOK {
		t.Fatalf("清除限定失败: %d", code)
	}
	if err := db.First(&apiKey, apiKey.ID).Error; err != nil {
		t.Fatal(err)
	}
	if apiKey.UpstreamProtocol != "" {
		t.Fatalf("updateKey 空串应把 UpstreamProtocol 清回 ''，实际 %q", apiKey.UpstreamProtocol)
	}
	srv.deps.Service.SetChannelState(stObj)
	setMode("ok")
	stObj.CooldownKey(keyResp.ID, 30*time.Second) // 人为让 Responses 凭据处于冷却中
	resetCalls()
	beforeLogs = maxLogID()
	code, unpinnedBody, _ := doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"unpinned fallback","stream":false}`)
	if code != http.StatusOK || !strings.Contains(unpinnedBody, chatOnlyMarker) || strings.Count(unpinnedBody, `"object":"response"`) != 1 {
		t.Fatalf("取消限定后应允许回退到 Chat 凭据并由入站改写器包装为 Responses: code=%d body=%s", code, unpinnedBody)
	}
	lg = waitLog(beforeLogs)
	if lg.UpstreamProto != model.ProtocolOpenAIChat || lg.ProtocolPassthrough || lg.ChannelKeyID != keyChat.ID {
		t.Errorf("回退到 Chat 凭据的日志应如实记 upstream=openai-chat、pt=false、channel_key_id=chatKey: %+v", lg)
	}
	if countChatCalls(callsSnapshot()) != 1 {
		t.Errorf("取消限定后 Chat 密钥应被调用 1 次，实际 %d", countChatCalls(callsSnapshot()))
	}

	// 用例 6：非限定密钥的「惰性归一化」与「错误体原生 code 保真」
	// 6a. 另建一把不限定上游协议（upstream_protocol=""）的密钥，但把 Chat 凭据优先级调到最前：
	//     Responses 凭据优先级调后。验证默认不限制时 Chat 入站/Responses 入站仍能正常跨协议转换，
	//     而限定 Responses 的密钥完全不受上游密钥 priority 调整影响。
	code, _ = callAdmin("PUT", fmt.Sprintf("/keys/%d", apiKey.ID), `{"upstream_protocol":"openai-responses"}`)
	if code != http.StatusOK {
		t.Fatalf("重新开启限定失败: %d", code)
	}
	if err := db.First(&apiKey, apiKey.ID).Error; err != nil {
		t.Fatal(err)
	}
	stObj.ClearKeyCooldown(keyResp.ID)
	stObj.ClearKeyCooldown(keyChat.ID)
	// 故意把 Responses 密钥优先级设为 99（低于 Chat 密钥的 priority=2），严格过滤仍必须选中它！
	if err := db.Model(&keyResp).Update("priority", 99).Error; err != nil {
		t.Fatal(err)
	}
	setMode("ok")
	resetCalls()
	beforeLogs = maxLogID()
	code, _, _ = doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"priority inverted","stream":false}`)
	if code != http.StatusOK || countChatCalls(callsSnapshot()) != 0 {
		t.Fatalf("限定协议优先于上游密钥 priority：即使 Responses 凭据 priority=99 也必须选它，code=%d calls=%+v", code, callsSnapshot())
	}
	waitLog(beforeLogs)
	_ = db.Model(&keyResp).Update("priority", 1)

	// 6b. 未限定密钥（upstream_protocol=""）调 /v1/responses 带 previous_response_id：
	//     Responses 凭据排第一且健康时，直接原生直通成功，入口惰性归一化不会提前报 400！
	unpinnedKey := model.APIKey{
		Name: "itest-pin-unpinned", KeyHash: "itest-pin-unpinned-hash", KeyPrefix: "sk-it-unpin",
		Enabled: true, AllowedModels: model.StringList{"itest-pin-mix"},
		ModelRoutes: model.JSONMap{"itest-pin-mix": []any{float64(ch.ID)}}, UpstreamProtocol: "",
	}
	if err := db.Create(&unpinnedKey).Error; err != nil {
		t.Fatal(err)
	}
	unpinnedReqBody := `{"model":"itest-pin-mix","previous_response_id":"resp_chain_state_1","input":"continue previous","stream":false}`
	resetCalls()
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(unpinnedReqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		gin.New()
		rUnpinned := gin.New()
		rUnpinned.POST("/v1/responses", func(c *gin.Context) { c.Set(ctxAPIKey, &unpinnedKey); srv.responses(c) })
		rUnpinned.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.String() != nativeOKBody {
			t.Errorf("未限定密钥在 Responses 候选可用时也应原生直通（不因入口预转换拒绝 previous_response_id）: code=%d body=%s", w.Code, w.Body.String())
		}
	}
	calls = callsSnapshot()
	if len(calls) != 1 || !strings.Contains(calls[0].Body, `"previous_response_id":"resp_chain_state_1"`) {
		t.Errorf("未限定密钥直通上游应收到原样 previous_response_id，实际 %+v", calls)
	}

	// 6c. 未限定密钥 + previous_response_id + Responses 凭据 401 → 轮到 Chat 凭据时惰性归一化失败，
	//     必须返回 400 而不是把丢掉 previous_response_id 的残缺上下文发给 Chat 上游！
	setMode("auth401")
	stObj.ClearKeyCooldown(keyResp.ID)
	resetCalls()
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(unpinnedReqBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		rUnpinned := gin.New()
		rUnpinned.POST("/v1/responses", func(c *gin.Context) { c.Set(ctxAPIKey, &unpinnedKey); srv.responses(c) })
		rUnpinned.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "previous_response_id") {
			t.Errorf("跨协议回退遇到 Chat 表达不了的 previous_response_id 时应如实 400，实际 code=%d body=%s", w.Code, w.Body.String())
		}
	}
	if countChatCalls(callsSnapshot()) != 0 {
		t.Fatalf("previous_response_id 绝不能被静默丢掉后发给 Chat 上游，Chat 调用次数=%d", countChatCalls(callsSnapshot()))
	}

	// 6d. 上游返回 HTTP 400 context_length_exceeded 时，限定 Responses 客户端拿到上游原始 error.code，
	//     不被重写成笼统的 upstream_error。
	setMode("ok")
	stObj.ClearKeyCooldown(keyResp.ID)
	// 临时让 Responses 上游返回 400 context_length_exceeded
	prevHandler := up.Config.Handler
	up.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-itest-pin-resp" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","param":"input","code":"context_length_exceeded"}}`))
			return
		}
		prevHandler.ServeHTTP(w, r)
	})
	code, errBody, _ := doClient("POST", "/v1/responses", `{"model":"itest-pin-mix","input":"too long context","stream":false}`)
	up.Config.Handler = prevHandler
	if code != http.StatusBadRequest || !strings.Contains(errBody, `"code":"context_length_exceeded"`) {
		t.Errorf("Responses 原生错误体 code 必须原样保留（不被重写），实际 code=%d body=%s", code, errBody)
	}
}
