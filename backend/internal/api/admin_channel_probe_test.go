package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-relay/internal/model"
	"llm-relay/internal/relay"
	"llm-relay/internal/secure"
	"llm-relay/internal/store"
)

// 「测试连通性」要在界面上给出一个「确实通了」的证据。
//
// 这里的坑：推理型模型（GLM / deepseek-reasoner 这一类）常把输出预算
// 全花在思考上，正文 content 是空串。如果只认 content，界面会显示
// 「通了但什么都没返回」—— 明明成功却看起来像失败。
//
// 站内统一把思维链放在 reasoning 字段（Anthropic / Responses / Gemini 三个
// 出站适配器都写这里），OpenAI 原生上游则用 reasoning_content，两个都要认。
// finish_reason 一并带出：正文仍为空时它能说明为什么（length = 预算耗尽）。
func TestExtractReplyFallsBackToReasoning(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		want       string
		wantFinish string
	}{
		{"正文优先", `{"choices":[{"message":{"content":"hello","reasoning":"think"}}]}`, "hello", ""},
		{"OpenAI 原生思维链", `{"choices":[{"message":{"content":"","reasoning_content":"thinking"}}]}`, "thinking", ""},
		{"站内统一 reasoning", `{"choices":[{"message":{"content":"","reasoning":"thinking"}}]}`, "thinking", ""},
		{"两者都有时优先 reasoning_content", `{"choices":[{"message":{"reasoning_content":"a","reasoning":"b"}}]}`, "a", ""},
		{"全空则返回空串", `{"choices":[{"message":{"content":"","reasoning":""}}]}`, "", ""},
		{"全空带 finish_reason", `{"choices":[{"finish_reason":"length","message":{"content":""}}]}`, "", "length"},
		{"没有 choices", `{"error":{"message":"boom"}}`, "", ""},
		{"非法 JSON", `not json`, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, finish := extractReply([]byte(c.body))
			if got != c.want {
				t.Errorf("期望 %q，实际 %q", c.want, got)
			}
			if finish != c.wantFinish {
				t.Errorf("finish_reason 期望 %q，实际 %q", c.wantFinish, finish)
			}
		})
	}
}

// 上游无视 stream:false 硬回 SSE 时，正文在流里。逐块拼接、思维链兜底、
// finish_reason 取最后一个非空值。
func TestReadReplyFromStream(t *testing.T) {
	cases := []struct {
		name       string
		sse        string
		want       string
		wantFinish string
	}{
		{
			"正文分块拼接",
			"data: {\"choices\":[{\"delta\":{\"content\":\"He\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"llo\"},\"finish_reason\":null}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
			"Hello", "stop",
		},
		{
			"思维链兜底（正文一个字都没有）",
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"思考中\"}}]}\n\ndata: [DONE]\n\n",
			"思考中", "",
		},
		{
			"站内 reasoning 字段兜底",
			"data: {\"choices\":[{\"delta\":{\"reasoning\":\"嗯\"}}]}\n\ndata: [DONE]\n\n",
			"嗯", "",
		},
		{
			"正文优先于思维链",
			"data: {\"choices\":[{\"delta\":{\"content\":\"答\",\"reasoning_content\":\"思\"}}]}\n\ndata: [DONE]\n\n",
			"答", "",
		},
		{
			"不讲理的上游：整块 chat.completion JSON 直接按 chunked 传输（无 data: 前缀）",
			"{\"id\":\"cmb-1\",\"model\":\"glm\",\"object\":\"chat.completion\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"\",\"content\":\"完整正文\",\"reasoning_content\":\"思维链\"}}]}",
			"完整正文", "",
		},
		{
			"多行 JSON + SSE 混合也能拼",
			"data: {\"choices\":[{\"delta\":{\"content\":\"流式\"}}]}\n\n{\"choices\":[{\"message\":{\"content\":\"+整块\"}}]}\n\ndata: [DONE]\n\n",
			"流式+整块", "",
		},
		{"空流", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, finish := readReplyFromStream(strings.NewReader(c.sse))
			if got != c.want {
				t.Errorf("期望 %q，实际 %q", c.want, got)
			}
			if finish != c.wantFinish {
				t.Errorf("finish_reason 期望 %q，实际 %q", c.wantFinish, finish)
			}
		})
	}
}

// 空流：上游偶尔直接回一个空 body，正文与结束原因都是空串，
// 界面据此显示「上游没有返回内容」而不是误报成功。
func TestReadReplyFromStreamEmpty(t *testing.T) {
	got, finish := readReplyFromStream(strings.NewReader(""))
	if got != "" || finish != "" {
		t.Fatalf("空流期望空串，实际 %q/%q", got, finish)
	}
}

// 多协议响应形状：探测拿到的是上游原生形状，正文/结束原因的字段名各说各话。
func TestExtractReplyMultiProtocol(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		want       string
		wantFinish string
	}{
		{
			"Anthropic content 块",
			`{"content":[{"type":"thinking","text":"…"},{"type":"text","text":"你好"}],"stop_reason":"end_turn"}`,
			"你好", "end_turn",
		},
		{
			"Responses output_text",
			`{"output":[{"type":"message","content":[{"type":"output_text","text":"回复"}]}],"status":"completed"}`,
			"回复", "completed",
		},
		{
			"Gemini candidates parts",
			`{"candidates":[{"content":{"parts":[{"text":"答案"}]},"finishReason":"STOP"}]}`,
			"答案", "STOP",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, finish := extractReply([]byte(c.body))
			if got != c.want {
				t.Errorf("期望 %q，实际 %q", c.want, got)
			}
			if finish != c.wantFinish {
				t.Errorf("finish_reason 期望 %q，实际 %q", c.wantFinish, finish)
			}
		})
	}
}

func TestProbeModelNotFound(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{404, `{"error":{"code":"model_not_found"}}`, true},
		{400, `{"error":{"type":"model_not_found"}}`, true},
		{404, `{"error":{"message":"route not found"}}`, false},
		{401, `{"error":{"code":"invalid_api_key"}}`, false},
		{429, `{"error":{"type":"rate_limit_error"}}`, false},
		{500, `not JSON`, false},
		{200, `{"error":{"code":"model_not_found"}}`, false},
	} {
		att := &relay.Attempt{StatusCode: tc.status, Body: []byte(tc.body)}
		if got := probeModelNotFound(att); got != tc.want {
			t.Errorf("HTTP %d %s: 模型不存在判定为 %v", tc.status, tc.body, got)
		}
	}
}

func TestChannelProbeModelNotFound(t *testing.T) {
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
	defer pool.Close()
	if err := db.AutoMigrate(&model.Channel{}, &model.ChannelKey{}, &model.ChannelModel{}); err != nil {
		t.Fatal(err)
	}
	cipher, err := secure.NewCipher(strings.Repeat("z", 32))
	if err != nil {
		t.Fatal(err)
	}
	const public = "deepseek-v4.1-flash"
	const mapped = public + "-1214"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var req struct {
			Model string `json:"model"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != mapped {
			t.Errorf("上游模型错误: %q", req.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer fixture-gpt" {
				t.Errorf("第一把密钥或协议错误: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"message":"unknown model","code":"model_not_found"}}`)
			return
		}
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture-deepseek" {
			t.Errorf("接管密钥或协议错误: %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer upstream.Close()
	ch := model.Channel{Name: "probe-mixed", BaseURL: upstream.URL, Protocol: model.ProtocolOpenAIChat, Enabled: true}
	if err := db.Create(&ch).Error; err != nil {
		t.Fatal(err)
	}
	defer db.Delete(&ch)
	binding := model.ChannelModel{ChannelID: ch.ID, PublicName: public, UpstreamName: mapped, Enabled: true}
	if err := db.Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	defer db.Delete(&binding)
	keys := []model.ChannelKey{
		{Name: "GPT", Protocol: model.ProtocolOpenAIResponses, Enabled: true, Models: model.StringList{}},
		{Name: "other", Protocol: model.ProtocolOpenAIChat, Enabled: true, Models: model.StringList{"other"}},
		{Name: "disabled", Protocol: model.ProtocolOpenAIChat, Enabled: false, Models: model.StringList{public}},
		{Name: "DeepSeek", Protocol: model.ProtocolOpenAIChat, Enabled: true, Models: model.StringList{public}},
	}
	for i := range keys {
		keys[i].ChannelID, keys[i].Priority = ch.ID, i+1
		keys[i].APIKeyEnc, err = cipher.Encrypt("fixture-" + strings.ToLower(keys[i].Name))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&keys).Error; err != nil {
		t.Fatal(err)
	}
	defer db.Where("channel_id = ?", ch.ID).Delete(&model.ChannelKey{})
	s := &Server{deps: &Deps{Store: st, Cipher: cipher, Service: relay.NewService(db, relay.NewRouter(db, cipher), relay.Options{}, nil)}}
	r := gin.New()
	r.POST("/channels/:id/test", s.testChannel)
	for _, tc := range []struct {
		name      string
		keyID     uint
		wantCalls int32
		wantKey   uint
		ok        bool
	}{
		{"手动不切换", keys[0].ID, 1, keys[0].ID, false},
		{"自动切换", 0, 2, keys[3].ID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls.Store(0)
			body := fmt.Sprintf(`{"model":%q,"key_id":%d}`, public, tc.keyID)
			req := httptest.NewRequest("POST", fmt.Sprintf("/channels/%d/test", ch.ID), strings.NewReader(body))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			var got struct {
				OK                     bool
				KeyID                  uint `json:"key_id"`
				Model, Protocol, Reply string
				Attempted              []uint `json:"attempted_key_ids"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Model != public || got.OK != tc.ok || got.KeyID != tc.wantKey || calls.Load() != tc.wantCalls {
				t.Fatalf("调用 %d 次, 结果 %s", calls.Load(), w.Body.String())
			}
			if len(got.Attempted) != int(tc.wantCalls) || got.Attempted[0] != keys[0].ID || got.Attempted[len(got.Attempted)-1] != got.KeyID {
				t.Errorf("尝试顺序错误: %v", got.Attempted)
			}
			if got.OK && (got.Protocol != ch.Protocol || got.Reply != "ok") {
				t.Errorf("接管结果错误: %s", w.Body.String())
			}
		})
	}
}
