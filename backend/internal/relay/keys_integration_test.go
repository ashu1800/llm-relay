package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

// 渠道多密钥路由的真实 PG 验收（LLMRELAY_TEST_DSN 门控，与其余集成测试同一约定）。
//
// 覆盖：
//   - model.ChannelKeyJoin 实际按「启用 + 覆盖该模型（models:[] 表示全部）」展开候选；
//   - 候选顺序：路由列表的渠道顺序 → 渠道内密钥 priority,id 升序；
//   - 凭据明文按每把密钥自己的 api_key_enc 解密，坏密文只剔一把；
//   - 同渠道 401/429 接管：失败凭据单独冷却，同渠道下一把成功，渠道不被标失败/熔断；
//   - 全部凭据失败也不熔断整渠道；ClearKeyCooldown 让改过密钥的凭据立刻回路由；
//   - 诊断查询（channelIDsForModel / coolingCount）同步认启用凭据与凭据冷却。

const relayITPrefix = "relay-mk-it-"

type relayPGEnv struct {
	db     *gorm.DB
	cipher *secure.Cipher
}

func openRelayPGEnv(t *testing.T) *relayPGEnv {
	t.Helper()
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 LLMRELAY_TEST_DSN，跳过 PG 集成测试")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("连测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&model.ChannelKey{}, &model.Channel{}, &model.ChannelModel{}); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	cipher, err := secure.NewCipher("relay-mk-test-secret")
	if err != nil {
		t.Fatalf("建 cipher 失败: %v", err)
	}
	purge := func() {
		db.Exec(`DELETE FROM channel_keys WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE '` + relayITPrefix + `%')`)
		db.Exec(`DELETE FROM channel_models WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE '` + relayITPrefix + `%')`)
		db.Exec(`DELETE FROM channels WHERE name LIKE '` + relayITPrefix + `%'`)
	}
	t.Cleanup(func() {
		purge()
		if sqlDB, _ := db.DB(); sqlDB != nil {
			_ = sqlDB.Close()
		}
	})
	// 清掉上次失败留下的同名数据（只清自己的前缀，不碰 api 包测试的行）。
	purge()
	return &relayPGEnv{db: db, cipher: cipher}
}

func makeRelayITChannel(t *testing.T, env *relayPGEnv, suffix, baseURL string, enabled bool) model.Channel {
	t.Helper()
	return makeRelayITChannelProtocol(t, env, suffix, model.ProtocolOpenAIChat, baseURL, enabled)
}

func makeRelayITChannelProtocol(t *testing.T, env *relayPGEnv, suffix, protocol, baseURL string, enabled bool) model.Channel {
	t.Helper()
	ch := model.Channel{
		Name: relayITPrefix + suffix, Protocol: protocol,
		BaseURL: baseURL, Enabled: enabled,
	}
	if err := env.db.Create(&ch).Error; err != nil {
		t.Fatalf("创建渠道 %s 失败: %v", suffix, err)
	}
	return ch
}

func makeRelayITBinding(t *testing.T, env *relayPGEnv, channelID uint, publicName, upstreamName string) {
	t.Helper()
	b := model.ChannelModel{ChannelID: channelID, PublicName: publicName, UpstreamName: upstreamName, Enabled: true}
	if err := env.db.Create(&b).Error; err != nil {
		t.Fatalf("创建白名单失败: %v", err)
	}
}

func makeRelayITKey(t *testing.T, env *relayPGEnv, channelID uint, name, plain string, priority int, models model.StringList, enabled bool) model.ChannelKey {
	t.Helper()
	// 测试夹具默认取渠道当前 protocol 作为建库时该密钥自己的协议（写入后即固化）。
	// 运行时代码绝不这样回退；此处只是免去给每个普通用例重复写协议名。
	var ch model.Channel
	proto := model.ProtocolOpenAIChat
	if err := env.db.Select("protocol").First(&ch, channelID).Error; err == nil && ch.Protocol != "" {
		proto = ch.Protocol
	}
	return makeRelayITKeyWithProtocol(t, env, channelID, name, plain, priority, models, enabled, proto)
}

// makeRelayITKeyWithProtocol 造一把显式声明出站协议的密钥（protocol 必填非空）。
func makeRelayITKeyWithProtocol(t *testing.T, env *relayPGEnv, channelID uint, name, plain string, priority int, models model.StringList, enabled bool, protocol string) model.ChannelKey {
	t.Helper()
	if protocol == "" {
		t.Fatalf("测试夹具必须显式指定密钥协议（%s）", name)
	}
	enc := ""
	if plain != "" {
		var err error
		enc, err = env.cipher.Encrypt(plain)
		if err != nil {
			t.Fatalf("加密密钥失败: %v", err)
		}
	}
	k := model.ChannelKey{
		ChannelID: channelID, Name: name, APIKeyEnc: enc, Enabled: enabled,
		Priority: priority, Models: models, Protocol: protocol,
	}
	if err := env.db.Create(&k).Error; err != nil {
		t.Fatalf("创建渠道密钥 %s 失败: %v", name, err)
	}
	return k
}

// makeRelayITBadCipherKey 造一把密文用别的密钥加密、本服务解不开的凭据。
func makeRelayITBadCipherKey(t *testing.T, env *relayPGEnv, channelID uint, name string, priority int, models model.StringList) model.ChannelKey {
	t.Helper()
	other, err := secure.NewCipher("relay-mk-other-secret")
	if err != nil {
		t.Fatal(err)
	}
	enc, err := other.Encrypt("sk-unopenable")
	if err != nil {
		t.Fatal(err)
	}
	k := model.ChannelKey{
		ChannelID: channelID, Name: name, APIKeyEnc: enc, Enabled: true,
		Protocol: model.ProtocolOpenAIChat,
		Priority: priority, Models: models,
	}
	if err := env.db.Create(&k).Error; err != nil {
		t.Fatalf("创建坏密文凭据失败: %v", err)
	}
	return k
}

func relayITKeyIDs(cs []Candidate) []uint {
	out := make([]uint, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.ChannelKeyID)
	}
	return out
}

func relayITEqualIDs(a, b []uint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRouterCandidatesWithRealChannelKeysPG(t *testing.T) {
	env := openRelayPGEnv(t)
	const modelName = "relay-mk-it-model"
	const otherModel = "relay-mk-it-other"
	dummyURL := "http://127.0.0.1:1"

	chA := makeRelayITChannel(t, env, "a", dummyURL, true)
	chB := makeRelayITChannel(t, env, "b", dummyURL, true)
	chNoKeys := makeRelayITChannel(t, env, "nokeys", dummyURL, true)
	chOffKey := makeRelayITChannel(t, env, "offkey", dummyURL, true)
	makeRelayITBinding(t, env, chA.ID, modelName, "up-a")
	makeRelayITBinding(t, env, chB.ID, modelName, "up-b")
	makeRelayITBinding(t, env, chNoKeys.ID, modelName, "up-nokeys")
	makeRelayITBinding(t, env, chOffKey.ID, modelName, "up-offkey")

	// 渠道 A 的凭据：优先级 0 只覆盖别的模型（必须排除）；priority 1 精确覆盖；
	// priority 2 密文解不开（必须剔除）；priority 3 models:[] 表示全部；
	// 外加上一把停用凭据（必须排除）。
	makeRelayITKey(t, env, chA.ID, "a-other", "sk-a-other", 0, model.StringList{otherModel}, true)
	kA1 := makeRelayITKey(t, env, chA.ID, "a-primary", "sk-a1", 1, model.StringList{modelName}, true)
	makeRelayITBadCipherKey(t, env, chA.ID, "a-bad-cipher", 2, model.StringList{modelName})
	kA2 := makeRelayITKey(t, env, chA.ID, "a-all", "sk-a2", 3, model.StringList{}, true)
	makeRelayITKey(t, env, chA.ID, "a-off", "sk-a-off", 0, model.StringList{modelName}, false)

	// 渠道 B 的凭据：priority 1 精确覆盖在前，priority 5 models:[] 在后。
	kB1 := makeRelayITKey(t, env, chB.ID, "b-all", "sk-b1", 5, model.StringList{}, true)
	kB2 := makeRelayITKey(t, env, chB.ID, "b-primary", "sk-b2", 1, model.StringList{modelName}, true)

	// 渠道 C 没有任何启用凭据：不能成为候选，也不能出现在诊断的渠道集里。
	makeRelayITKey(t, env, chNoKeys.ID, "c-off", "sk-c-off", 0, model.StringList{}, false)
	// 渠道 D 的启用凭据只覆盖别的模型：同样不算能服务 modelName。
	makeRelayITKey(t, env, chOffKey.ID, "d-other", "sk-d-other", 0, model.StringList{otherModel}, true)

	router := NewRouter(env.db, env.cipher)
	st := NewChannelState()
	router.SetChannelState(st)
	ctx := context.Background()

	// 路由列表顺序优先于渠道 ID：B 在 A 前。渠道内按 priority,id 升序。
	cs, err := router.Candidates(ctx, CandidateQuery{
		PublicModel:     modelName,
		AllowedChannels: []uint{chB.ID, chA.ID},
	})
	if err != nil {
		t.Fatalf("查询候选失败: %v", err)
	}
	want := []uint{kB2.ID, kB1.ID, kA1.ID, kA2.ID}
	if !relayITEqualIDs(relayITKeyIDs(cs), want) {
		t.Fatalf("候选凭据顺序应为 %v，实际 %v", want, relayITKeyIDs(cs))
	}
	wantPlain := map[uint]string{
		kA1.ID: "sk-a1", kA2.ID: "sk-a2", kB1.ID: "sk-b1", kB2.ID: "sk-b2",
	}
	wantName := map[uint]string{
		kA1.ID: "a-primary", kA2.ID: "a-all", kB1.ID: "b-all", kB2.ID: "b-primary",
	}
	for _, c := range cs {
		if c.APIKeyPlain != wantPlain[c.ChannelKeyID] {
			t.Errorf("凭据 %d 明文 = %q，期望 %q", c.ChannelKeyID, c.APIKeyPlain, wantPlain[c.ChannelKeyID])
		}
		if c.ChannelKeyName != wantName[c.ChannelKeyID] {
			t.Errorf("凭据 %d 名称 = %q，期望 %q", c.ChannelKeyID, c.ChannelKeyName, wantName[c.ChannelKeyID])
		}
	}

	// 不按密钥路由限制时，渠道按 id 升序，渠道内仍按 priority,id。
	cs, err = router.Candidates(ctx, CandidateQuery{PublicModel: modelName})
	if err != nil {
		t.Fatal(err)
	}
	want = []uint{kA1.ID, kA2.ID, kB2.ID, kB1.ID}
	if !relayITEqualIDs(relayITKeyIDs(cs), want) {
		t.Fatalf("全范围候选顺序应为 %v，实际 %v", want, relayITKeyIDs(cs))
	}

	// 即使旧配置指定了默认模型且有全范围凭据，也不能接管未声明的模型。
	if err := env.db.Model(&chA).Update("extra_config", model.JSONMap{"default_model_enabled": true, "default_model": modelName}).Error; err != nil {
		t.Fatal(err)
	}
	cs, err = router.Candidates(ctx, CandidateQuery{PublicModel: "relay-mk-it-nowhere"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 0 {
		t.Fatalf("无凭据覆盖的模型不该有候选，实际 %v", relayITKeyIDs(cs))
	}

	// 诊断：能服务该模型的渠道只含 A/B；无启用凭据的 C 与范围不符的 D 排除。
	svc := NewService(env.db, router, Options{}, nil)
	svc.SetChannelState(st)
	ids := svc.channelIDsForModel(&RelayRequest{
		PublicModel:     modelName,
		AllowedChannels: []uint{chA.ID, chB.ID, chNoKeys.ID, chOffKey.ID},
	})
	if len(ids) != 2 || !((ids[0] == chA.ID && ids[1] == chB.ID) || (ids[0] == chB.ID && ids[1] == chA.ID)) {
		t.Fatalf("诊断渠道集应只有 A/B，实际 %v", ids)
	}

	// 诊断：某渠道的全部覆盖凭据都在凭据冷却时，coolingCount 要数到它。
	// 渠道 A 有 a-other（不覆盖）、a-primary、a-bad-cipher、a-all（覆盖）。
	st.CooldownKey(kA1.ID, 30*time.Second)
	st.CooldownKey(kA2.ID, 30*time.Second)
	makeRelayITKey(t, env, chA.ID, "a-placeholder", "sk-ph", 4, model.StringList{modelName}, true)
	total, _ := svc.coolingCount(&RelayRequest{PublicModel: modelName, AllowedChannels: []uint{chA.ID}})
	if total != 0 {
		t.Fatalf("渠道 A 还有可用的覆盖凭据时不该算冷却，实际 %d", total)
	}
	// 再冷却全部覆盖凭据（包括占位凭据与坏密文凭据），此时渠道 A 应计 1。
	var extraKeys []model.ChannelKey
	if err := env.db.Where("channel_id = ?", chA.ID).Find(&extraKeys).Error; err != nil {
		t.Fatal(err)
	}
	for _, k := range extraKeys {
		if k.Name == "a-placeholder" {
			st.CooldownKey(k.ID, 30*time.Second)
		}
	}
	// 把 a-bad-cipher 也打进冷却（它也是覆盖 modelName 的启用凭据）。
	var allKeys []model.ChannelKey
	if err := env.db.Where("channel_id = ?", chA.ID).Find(&allKeys).Error; err != nil {
		t.Fatal(err)
	}
	for _, k := range allKeys {
		if k.Name == "a-bad-cipher" {
			st.CooldownKey(k.ID, 30*time.Second)
		}
	}
	total, _ = svc.coolingCount(&RelayRequest{PublicModel: modelName, AllowedChannels: []uint{chA.ID}})
	if total != 1 {
		t.Fatalf("渠道 A 全部覆盖凭据冷却时应计 1，实际 %d", total)
	}
	// 诊断文案必须把「模型在可用列表里但没有候选」解释为凭据/渠道冷却，
	// 同时 SQL 的 HasChannelKey 条件要能正常执行。
	hint := svc.availableModelsHint(context.Background(), &RelayRequest{PublicModel: modelName, AllowedChannels: []uint{chA.ID}})
	if !strings.Contains(hint, "1 条渠道能接这个模型") || !strings.Contains(hint, "冷却") {
		t.Errorf("全部凭据冷却的提示应点名冷却，实际 %q", hint)
	}

	// 凭据冷却在候选查询里生效；ClearKeyCooldown 后立即可再路由且保持优先级顺序。
	st.CooldownKey(kB2.ID, 30*time.Second)
	cs, err = router.Candidates(ctx, CandidateQuery{PublicModel: modelName, AllowedChannels: []uint{chB.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{kB1.ID}) {
		t.Fatalf("冷却 b-primary 后应只剩 b-all，实际 %v", relayITKeyIDs(cs))
	}
	st.ClearKeyCooldown(kB2.ID)
	cs, err = router.Candidates(ctx, CandidateQuery{PublicModel: modelName, AllowedChannels: []uint{chB.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{kB2.ID, kB1.ID}) {
		t.Fatalf("ClearKeyCooldown 后应恢复 b-primary 优先，实际 %v", relayITKeyIDs(cs))
	}
}

// 同渠道 401/429 接管与全部凭据失败不熔断整渠道的真实转发验收。
func TestRelaySameChannelKeyTakeoverPG(t *testing.T) {
	env := openRelayPGEnv(t)
	const modelName = "relay-mk-it-model"

	var mu sync.Mutex
	var calls []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		calls = append(calls, auth)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(auth, "sk-limit"):
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
		case strings.Contains(auth, "sk-bad"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"relay-mk-it-up","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}
	}))
	defer upstream.Close()
	body := []byte(`{"model":"` + modelName + `","messages":[{"role":"user","content":"hi"}]}`)

	router := NewRouter(env.db, env.cipher)
	st := NewChannelState()
	router.SetChannelState(st)
	svc := NewService(env.db, router, Options{MaxRetries: 4, FirstByteTimeout: 5 * time.Second}, nil)
	svc.SetChannelState(st)

	newChannelWithKeys := func(suffix string, keys []struct {
		name, plain string
		priority    int
	}) (model.Channel, []model.ChannelKey) {
		t.Helper()
		ch := makeRelayITChannel(t, env, suffix, upstream.URL, true)
		makeRelayITBinding(t, env, ch.ID, modelName, "relay-mk-it-up")
		created := make([]model.ChannelKey, 0, len(keys))
		for _, spec := range keys {
			created = append(created, makeRelayITKey(t, env, ch.ID, spec.name, spec.plain, spec.priority, model.StringList{modelName}, true))
		}
		return ch, created
	}

	// ---- 401 接管：priority 1 的坏凭据先失败 → 凭据级冷却 → 同渠道 priority 2 成功 ----
	chA, keysA := newChannelWithKeys("take-401", []struct {
		name, plain string
		priority    int
	}{{"bad", "sk-bad", 1}, {"good", "sk-good", 2}})
	res, err := svc.Relay(context.Background(), &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		UpstreamPath: "/v1/chat/completions", Body: body, Headers: http.Header{},
	})
	if err != nil {
		t.Fatalf("401 后同渠道接管应成功，实际错误 %v", err)
	}
	if res.Candidate.ChannelKeyID != keysA[1].ID || res.Candidate.ChannelKeyName != "good" {
		t.Fatalf("应由同渠道第二把凭据接管，实际 key=%d/%q", res.Candidate.ChannelKeyID, res.Candidate.ChannelKeyName)
	}
	if res.Retries != 1 || len(res.Trail) != 1 {
		t.Fatalf("应恰好失败 1 次后接管，retries=%d trail=%d", res.Retries, len(res.Trail))
	}
	if res.Trail[0].ChannelKeyID != keysA[0].ID || res.Trail[0].ChannelKeyName != "bad" || res.Trail[0].StatusCode != 401 {
		t.Fatalf("失败链路应记 bad 凭据 401，实际 %+v", res.Trail[0])
	}
	if _, in := st.InKeyCooldown(keysA[0].ID, time.Now()); !in {
		t.Fatal("401 的凭据应进入凭据冷却")
	}
	if _, in := st.InKeyCooldown(keysA[1].ID, time.Now()); in {
		t.Fatal("成功接管的凭据不应被冷却")
	}
	if _, in := st.InCooldown(chA.ID, time.Now()); in {
		t.Fatal("同渠道接管成功后不应熔断整条渠道")
	}
	time.Sleep(150 * time.Millisecond)
	var rowA model.Channel
	if err := env.db.First(&rowA, chA.ID).Error; err != nil {
		t.Fatal(err)
	}
	if rowA.HealthStatus == "degraded" {
		t.Fatal("同渠道接管成功后渠道不能被标记为 degraded")
	}
	st.mu.Lock()
	chStreakA := st.failStreak[chA.ID]
	st.mu.Unlock()
	if chStreakA != 0 {
		t.Fatalf("同渠道接管成功后渠道连击应为 0，实际 %d", chStreakA)
	}

	// ---- 429 接管：读 Retry-After，仅冷却该凭据；同渠道第二把立刻接管 ----
	chB, keysB := newChannelWithKeys("take-429", []struct {
		name, plain string
		priority    int
	}{{"limit", "sk-limit", 1}, {"good2", "sk-good", 2}})
	res, err = svc.Relay(context.Background(), &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chB.ID},
		UpstreamPath: "/v1/chat/completions", Body: body, Headers: http.Header{},
	})
	if err != nil {
		t.Fatalf("429 后同渠道接管应成功，实际错误 %v", err)
	}
	if res.Candidate.ChannelKeyID != keysB[1].ID {
		t.Fatalf("429 应由同渠道第二把凭据接管，实际 key=%d", res.Candidate.ChannelKeyID)
	}
	if len(res.Trail) != 1 || res.Trail[0].StatusCode != 429 || res.Trail[0].ChannelKeyID != keysB[0].ID {
		t.Fatalf("失败链路应记 limit 凭据 429，实际 %+v", res.Trail)
	}
	if left, in := st.InKeyCooldown(keysB[0].ID, time.Now()); !in || left < 10*time.Second {
		t.Fatalf("429 凭据应按 Retry-After=20s 冷却，in=%v left=%v", in, left)
	}
	if _, in := st.InCooldown(chB.ID, time.Now()); in {
		t.Fatal("429 只应冷却凭据，不应熔断整条渠道")
	}
	// 冷却后候选查询不再给出 limit 凭据；ClearKeyCooldown 后恢复 priority 1 优先。
	cs, err := router.Candidates(context.Background(), CandidateQuery{PublicModel: modelName, AllowedChannels: []uint{chB.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{keysB[1].ID}) {
		t.Fatalf("429 后候选应只剩 good2，实际 %v", relayITKeyIDs(cs))
	}
	st.ClearKeyCooldown(keysB[0].ID)
	cs, err = router.Candidates(context.Background(), CandidateQuery{PublicModel: modelName, AllowedChannels: []uint{chB.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{keysB[0].ID, keysB[1].ID}) {
		t.Fatalf("ClearKeyCooldown 后应恢复 limit 优先，实际 %v", relayITKeyIDs(cs))
	}
	time.Sleep(150 * time.Millisecond)
	var rowB model.Channel
	if err := env.db.First(&rowB, chB.ID).Error; err != nil {
		t.Fatal(err)
	}
	if rowB.HealthStatus == "degraded" {
		t.Fatal("429 同渠道接管成功后渠道不能被标记为 degraded")
	}

	// ---- 全部凭据失败：各自冷却，绝不能熔断整条渠道 ----
	chC, keysC := newChannelWithKeys("all-fail", []struct {
		name, plain string
		priority    int
	}{{"c1", "sk-bad", 1}, {"c2", "sk-bad", 2}, {"c3", "sk-bad", 3}})
	res, err = svc.Relay(context.Background(), &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chC.ID},
		UpstreamPath: "/v1/chat/completions", Body: body, Headers: http.Header{},
	})
	if err == nil {
		t.Fatal("全部凭据 401 时请求应失败")
	}
	if len(res.Trail) != 3 {
		t.Fatalf("应尝试三把凭据并记 3 条失败链路，实际 %d", len(res.Trail))
	}
	seenKeys := map[uint]bool{}
	for _, tr := range res.Trail {
		seenKeys[tr.ChannelKeyID] = true
		if tr.ChannelKeyName == "" {
			t.Error("失败链路必须带 channel_key_name")
		}
	}
	for _, k := range keysC {
		if !seenKeys[k.ID] {
			t.Errorf("失败链路缺少凭据 %d", k.ID)
		}
		if _, in := st.InKeyCooldown(k.ID, time.Now()); !in {
			t.Errorf("凭据 %d 失败后应自身冷却", k.ID)
		}
	}
	if _, in := st.InCooldown(chC.ID, time.Now()); in {
		t.Fatal("全部凭据失败也不应熔断整条渠道")
	}
	// 失败记账在 defer 的后台 goroutine 里执行，等它落完再读连击与库行。
	time.Sleep(150 * time.Millisecond)
	st.mu.Lock()
	chStreakC := st.failStreak[chC.ID]
	for _, k := range keysC {
		if st.keyFailStreak[k.ID] != 1 {
			t.Errorf("凭据 %d 连击应为 1，实际 %d", k.ID, st.keyFailStreak[k.ID])
		}
	}
	st.mu.Unlock()
	if chStreakC != 0 {
		t.Fatalf("全部凭据失败后渠道连击应保持 0，实际 %d", chStreakC)
	}
	var rowC model.Channel
	if err := env.db.First(&rowC, chC.ID).Error; err != nil {
		t.Fatal(err)
	}
	if rowC.HealthStatus == "degraded" {
		t.Fatal("凭据级失败不能把渠道标成 degraded")
	}
}

// 同渠道多协议候选与端点协议过滤的真实 PG 验收：
//   - 凭据协议空串跟随渠道协议；非空时覆盖渠道协议；
//   - RequireProtocols 按**凭据实际出站协议**粗筛（不是只按 channels.protocol）；
//   - 诊断（channelIDsForModel / coveringKeysForModel / coolingCount / availableModelsHint）
//     与路由用同一套协议过滤。
func TestRouterCandidatesKeyProtocolFilterPG(t *testing.T) {
	env := openRelayPGEnv(t)
	const modelName = "relay-mk-proto-model"
	dummyURL := "http://127.0.0.1:1"

	// 渠道 A 自身协议是 anthropic：同渠道内四把凭据分别「跟随」与覆盖成三种协议。
	chA := makeRelayITChannelProtocol(t, env, "proto-a", model.ProtocolAnthropic, dummyURL, true)
	makeRelayITBinding(t, env, chA.ID, modelName, "up-proto")
	kFollow := makeRelayITKeyWithProtocol(t, env, chA.ID, "p-ant-explicit", "sk-p-ant", 1, model.StringList{modelName}, true, model.ProtocolAnthropic)
	kOpen := makeRelayITKeyWithProtocol(t, env, chA.ID, "p-open", "sk-p-open", 2, model.StringList{modelName}, true, model.ProtocolOpenAIChat)
	kResp := makeRelayITKeyWithProtocol(t, env, chA.ID, "p-resp", "sk-p-resp", 3, model.StringList{modelName}, true, model.ProtocolOpenAIResponses)
	kGmin := makeRelayITKeyWithProtocol(t, env, chA.ID, "p-gmin", "sk-p-gmin", 4, model.StringList{}, true, model.ProtocolGemini)

	// 渠道 B 自身协议 openai-chat：一把跟随渠道、一把覆盖成 anthropic。
	chB := makeRelayITChannelProtocol(t, env, "proto-b", model.ProtocolOpenAIChat, dummyURL, true)
	makeRelayITBinding(t, env, chB.ID, modelName, "up-proto")
	bFollow := makeRelayITKeyWithProtocol(t, env, chB.ID, "b-chat-explicit", "sk-b-chat", 1, model.StringList{modelName}, true, model.ProtocolOpenAIChat)
	bAnt := makeRelayITKeyWithProtocol(t, env, chB.ID, "b-ant", "sk-b-ant", 2, model.StringList{modelName}, true, model.ProtocolAnthropic)

	router := NewRouter(env.db, env.cipher)
	st := NewChannelState()
	router.SetChannelState(st)
	svc := NewService(env.db, router, Options{}, nil)
	svc.SetChannelState(st)
	ctx := context.Background()

	// 1) 不限定协议：四种协议各成一份候选，保持渠道内 priority 升序，实际协议逐条正确。
	cs, err := router.Candidates(ctx, CandidateQuery{PublicModel: modelName, AllowedChannels: []uint{chA.ID}})
	if err != nil {
		t.Fatalf("查询候选失败: %v", err)
	}
	wantKeys := []uint{kFollow.ID, kOpen.ID, kResp.ID, kGmin.ID}
	if !relayITEqualIDs(relayITKeyIDs(cs), wantKeys) {
		t.Fatalf("候选顺序应为 %v，实际 %v", wantKeys, relayITKeyIDs(cs))
	}
	wantProto := map[uint]string{
		kFollow.ID: model.ProtocolAnthropic, // 空串跟随渠道
		kOpen.ID:   model.ProtocolOpenAIChat,
		kResp.ID:   model.ProtocolOpenAIResponses,
		kGmin.ID:   model.ProtocolGemini,
	}
	for _, c := range cs {
		if got := c.UpstreamProtocol(); got != wantProto[c.ChannelKeyID] {
			t.Errorf("凭据 %d 实际出站协议 = %q，期望 %q", c.ChannelKeyID, got, wantProto[c.ChannelKeyID])
		}
	}

	// 2) RequireProtocols 按凭据实际协议过滤：
	//    渠道 A 自身是 anthropic，但限定 openai-chat 时只有覆盖成 openai-chat 的凭据入选。
	cs, err = router.Candidates(ctx, CandidateQuery{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolOpenAIChat},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{kOpen.ID}) {
		t.Fatalf("限定 openai-chat 应只有 p-open，实际 %v", relayITKeyIDs(cs))
	}
	// 限定 anthropic-messages：只有跟随渠道协议的 p-follow。
	cs, err = router.Candidates(ctx, CandidateQuery{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolAnthropic},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{kFollow.ID}) {
		t.Fatalf("限定 anthropic-messages 应只有跟随渠道的 p-follow，实际 %v", relayITKeyIDs(cs))
	}
	// 限定多个协议：命中多把时保持优先级顺序。
	cs, err = router.Candidates(ctx, CandidateQuery{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolOpenAIChat, model.ProtocolOpenAIResponses},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{kOpen.ID, kResp.ID}) {
		t.Fatalf("限定多协议应命中 p-open、p-resp，实际 %v", relayITKeyIDs(cs))
	}

	// 3) 渠道 B（自身 openai-chat）：跟随渠道的凭据只在 openai-chat 下命中，
	//    覆盖成 anthropic 的凭据只在 anthropic-messages 下命中 —— 覆盖双向生效。
	cs, err = router.Candidates(ctx, CandidateQuery{
		PublicModel: modelName, AllowedChannels: []uint{chB.ID},
		RequireProtocols: []string{model.ProtocolOpenAIChat},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{bFollow.ID}) {
		t.Fatalf("渠道 B 限定 openai-chat 应只有 b-follow，实际 %v", relayITKeyIDs(cs))
	}
	cs, err = router.Candidates(ctx, CandidateQuery{
		PublicModel: modelName, AllowedChannels: []uint{chB.ID},
		RequireProtocols: []string{model.ProtocolAnthropic},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(cs), []uint{bAnt.ID}) {
		t.Fatalf("渠道 B 限定 anthropic-messages 应只有 b-ant，实际 %v", relayITKeyIDs(cs))
	}

	// 4) 诊断过滤：channelIDsForModel 只列有对应协议凭据的渠道。
	idReq := func(protocol string) []uint {
		t.Helper()
		return svc.channelIDsForModel(&RelayRequest{
			PublicModel:      modelName,
			AllowedChannels:  []uint{chA.ID, chB.ID},
			RequireProtocols: []string{protocol},
		})
	}
	if got := idReq(model.ProtocolGemini); !relayITEqualIDs(got, []uint{chA.ID}) {
		t.Errorf("限定 gemini 应只有渠道 A，实际 %v", got)
	}
	if got := idReq(model.ProtocolOpenAIResponses); !relayITEqualIDs(got, []uint{chA.ID}) {
		t.Errorf("限定 openai-responses 应只有渠道 A，实际 %v", got)
	}
	if got := idReq(model.ProtocolOpenAIChat); !relayITEqualIDs(got, []uint{chA.ID, chB.ID}) {
		t.Errorf("限定 openai-chat 应含渠道 A、B，实际 %v", got)
	}
	if got := idReq(model.ProtocolAnthropic); !relayITEqualIDs(got, []uint{chA.ID, chB.ID}) {
		t.Errorf("限定 anthropic-messages 应含渠道 A、B，实际 %v", got)
	}
	// 没有任何凭据提供 openai-embeddings：诊断渠道集为空。
	if got := idReq(model.ProtocolEmbeddings); len(got) != 0 {
		t.Errorf("限定 openai-embeddings 应无渠道，实际 %v", got)
	}

	// coveringKeysForModel 也必须按协议过滤：限定 openai-chat 只返回 p-open / b-follow。
	pairs := svc.coveringKeysForModel(&RelayRequest{
		PublicModel:      modelName,
		AllowedChannels:  []uint{chA.ID, chB.ID},
		RequireProtocols: []string{model.ProtocolOpenAIChat},
	})
	wantPairs := []modelKeyPair{{ChannelID: chA.ID, KeyID: kOpen.ID}, {ChannelID: chB.ID, KeyID: bFollow.ID}}
	if len(pairs) != len(wantPairs) {
		t.Fatalf("限定 openai-chat 的覆盖凭据应为 %+v，实际 %+v", wantPairs, pairs)
	}
	for i, want := range wantPairs {
		if pairs[i] != want {
			t.Errorf("第 %d 个覆盖凭据应为 %+v，实际 %+v", i, want, pairs[i])
		}
	}

	// 5) 冷却诊断按协议数：p-gmin 冷却只影响 gemini 限定下的渠道 A；
	//    不限协议时渠道 A 还有其它凭据可接该模型，不计冷却。
	st.CooldownKey(kGmin.ID, 30*time.Second)
	total, _ := svc.coolingCount(&RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolGemini},
	})
	if total != 1 {
		t.Fatalf("限定 gemini 且其唯一凭据冷却时渠道 A 应计 1，实际 %d", total)
	}
	total, _ = svc.coolingCount(&RelayRequest{PublicModel: modelName, AllowedChannels: []uint{chA.ID}})
	if total != 0 {
		t.Fatalf("不限协议时渠道 A 仍有其它协议凭据，不应计冷却，实际 %d", total)
	}
	st.ClearKeyCooldown(kGmin.ID)

	// 6) 可用模型提示也按协议过滤：有匹配凭据的协议列出模型，无匹配协议不列。
	hint := svc.availableModelsHint(ctx, &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolGemini},
	})
	if !strings.Contains(hint, modelName) {
		t.Errorf("限定 gemini（有 pH-gmin）应列出模型，实际提示 %q", hint)
	}

	// 6.5) 渠道旧 protocol 列不再参与任何过滤：即使把 chA 的 protocol 直接改成
	// openai-embeddings，各凭据候选与 RequireProtocols 结果也完全不变。
	if err := env.db.Exec(`UPDATE channels SET protocol = ? WHERE id = ?`, model.ProtocolEmbeddings, chA.ID).Error; err != nil {
		t.Fatal(err)
	}
	csAfter, err := router.Candidates(ctx, CandidateQuery{PublicModel: modelName, AllowedChannels: []uint{chA.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if !relayITEqualIDs(relayITKeyIDs(csAfter), wantKeys) {
		t.Fatalf("改渠道 protocol 不应改变候选集合，实际 %v", relayITKeyIDs(csAfter))
	}
	for _, c := range csAfter {
		if got := c.UpstreamProtocol(); got != wantProto[c.ChannelKeyID] {
			t.Errorf("改渠道 protocol 后凭据 %d 出站协议变为 %q，期望仍 %q", c.ChannelKeyID, got, wantProto[c.ChannelKeyID])
		}
	}
	hint = svc.availableModelsHint(ctx, &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolEmbeddings},
	})
	if strings.Contains(hint, modelName) {
		t.Errorf("限定 openai-embeddings（无凭据提供）不应列出模型，实际提示 %q", hint)
	}

	// 7) 端点过滤：Relay 由 RequireProtocols 在路由层直接报无可用渠道，不触碰上游。
	res, rerr := svc.Relay(ctx, &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		RequireProtocols: []string{model.ProtocolEmbeddings},
		UpstreamPath:     "/v1/chat/completions", Body: []byte(`{}`), Headers: http.Header{},
	})
	if rerr == nil {
		t.Fatal("限定无匹配协议时应在路由层报无可用渠道")
	}
	if res == nil {
		t.Fatal("Relay 失败路径也必须返回非 nild 结果")
	}
	if !strings.Contains(rerr.Error(), "没有可用的渠道") {
		t.Errorf("错误文案应指明无可用渠道，实际 %q", rerr.Error())
	}
}

// 同渠道多协议的真实转发 / 故障切换验收：
//   - 渠道 A 自身协议 anthropic：priority 1 凭据跟随渠道（anthropic，401）失败后，
//     priority 2 凭据覆盖成 openai-chat 在同一渠道内接管成功；
//   - 实际出站请求分别按各凭据的实际协议（路径、鉴权头）发出，不是只按渠道协议；
//   - 渠道 B 自身 openai-chat、唯一凭据覆盖成 anthropic：请求改写到 /v1/messages、
//     响应译回 OpenAI Chat、用量按译文提取，日志 UpstreamProto 记实际协议。
func TestRelaySameChannelMixedProtocolFailoverPG(t *testing.T) {
	env := openRelayPGEnv(t)
	const modelName = "relay-mk-proto-failover"
	const upModel = "relay-mk-proto-up"

	type observedCall struct {
		path, auth, xAPIKey string
	}
	var mu sync.Mutex
	var calls []observedCall
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		xkey := r.Header.Get("x-api-key")
		mu.Lock()
		calls = append(calls, observedCall{path: r.URL.Path, auth: auth, xAPIKey: xkey})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case xkey == "sk-ant-bad":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
		case xkey == "sk-ant-good":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"` + upModel + `","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`))
		case auth == "Bearer sk-open-good":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"` + upModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unexpected auth"}}`))
		}
	}))
	defer upstream.Close()
	body := []byte(`{"model":"` + modelName + `","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	router := NewRouter(env.db, env.cipher)
	st := NewChannelState()
	router.SetChannelState(st)
	svc := NewService(env.db, router, Options{MaxRetries: 4, FirstByteTimeout: 5 * time.Second}, nil)
	svc.SetChannelState(st)

	getCalls := func() []observedCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]observedCall(nil), calls...)
	}
	resetCalls := func() {
		mu.Lock()
		calls = nil
		mu.Unlock()
	}

	// ---- 渠道 A：anthropic 渠道内，跟随渠道的凭据 401 → 覆盖成 openai-chat 的凭据接管 ----
	chA := makeRelayITChannelProtocol(t, env, "mix-a", model.ProtocolAnthropic, upstream.URL, true)
	makeRelayITBinding(t, env, chA.ID, modelName, upModel)
	kA1 := makeRelayITKeyWithProtocol(t, env, chA.ID, "a-ant-explicit", "sk-ant-bad", 1, model.StringList{modelName}, true, model.ProtocolAnthropic)
	kA2 := makeRelayITKeyWithProtocol(t, env, chA.ID, "a-open", "sk-open-good", 2, model.StringList{modelName}, true, model.ProtocolOpenAIChat)

	resetCalls()
	res, err := svc.Relay(context.Background(), &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chA.ID},
		UpstreamPath: "/v1/chat/completions", Body: body, Headers: http.Header{},
	})
	if err != nil {
		t.Fatalf("同渠道多协议接管应成功，实际错误 %v", err)
	}
	if res.Candidate.ChannelKeyID != kA2.ID {
		t.Fatalf("应由覆盖成 openai-chat 的凭据接管，实际 key=%d", res.Candidate.ChannelKeyID)
	}
	if got := res.Candidate.UpstreamProtocol(); got != model.ProtocolOpenAIChat {
		t.Errorf("成功候选实际出站协议 = %q，期望 openai-chat", got)
	}
	if len(res.Trail) != 1 || res.Trail[0].ChannelKeyID != kA1.ID || res.Trail[0].StatusCode != 401 {
		t.Fatalf("失败链路应记 a-follow 凭据 401，实际 %+v", res.Trail)
	}
	gotCalls := getCalls()
	if len(gotCalls) != 2 {
		t.Fatalf("应恰有 2 次出站调用，实际 %d: %+v", len(gotCalls), gotCalls)
	}
	if gotCalls[0].path != "/v1/messages" || gotCalls[0].xAPIKey != "sk-ant-bad" || gotCalls[0].auth != "" {
		t.Errorf("第一次出站应按渠道 anthropic 协议（/v1/messages + x-api-key），实际 %+v", gotCalls[0])
	}
	if gotCalls[1].path != "/v1/chat/completions" || gotCalls[1].auth != "Bearer sk-open-good" || gotCalls[1].xAPIKey != "" {
		t.Errorf("第二次出站应按凭据覆盖的 openai-chat 协议（Bearer），实际 %+v", gotCalls[1])
	}
	if _, in := st.InKeyCooldown(kA1.ID, time.Now()); !in {
		t.Fatal("401 的 a-follow 凭据应自身冷却")
	}
	if _, in := st.InKeyCooldown(kA2.ID, time.Now()); in {
		t.Fatal("接管成功的 a-open 凭据不应被冷却")
	}
	if _, in := st.InCooldown(chA.ID, time.Now()); in {
		t.Fatal("同渠道接管成功后不应熔断整条渠道")
	}
	entry := BuildLog(&RelayRequest{TraceID: "mix-a", PublicModel: modelName}, res, Usage{}, 200, "", Timing{})
	if entry.UpstreamProto != model.ProtocolOpenAIChat {
		t.Errorf("日志 UpstreamProto 应记凭据实际协议 openai-chat，实际 %q", entry.UpstreamProto)
	}

	// ---- 渠道 B：openai-chat 渠道内，唯一凭据覆盖成 anthropic-messages ----
	chB := makeRelayITChannelProtocol(t, env, "mix-b", model.ProtocolOpenAIChat, upstream.URL, true)
	makeRelayITBinding(t, env, chB.ID, modelName, upModel)
	kB1 := makeRelayITKeyWithProtocol(t, env, chB.ID, "b-ant", "sk-ant-good", 1, model.StringList{modelName}, true, model.ProtocolAnthropic)

	resetCalls()
	res, err = svc.Relay(context.Background(), &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chB.ID},
		UpstreamPath: "/v1/chat/completions", Body: body, Headers: http.Header{},
	})
	if err != nil {
		t.Fatalf("覆盖成 anthropic 的凭据转发应成功，实际错误 %v", err)
	}
	if res.Candidate.ChannelKeyID != kB1.ID {
		t.Fatalf("应由覆盖成 anthropic 的凭据承接，实际 key=%d", res.Candidate.ChannelKeyID)
	}
	gotCalls = getCalls()
	if len(gotCalls) != 1 {
		t.Fatalf("渠道 B 只应有 1 次出站调用，实际 %d: %+v", len(gotCalls), gotCalls)
	}
	if gotCalls[0].path != "/v1/messages" || gotCalls[0].xAPIKey != "sk-ant-good" || gotCalls[0].auth != "" {
		t.Errorf("出站应按凭据覆盖的 anthropic 协议（/v1/messages + x-api-key），实际 %+v", gotCalls[0])
	}
	if !strings.Contains(string(res.Attempt.Body), `"choices"`) || !strings.Contains(string(res.Attempt.Body), `"content":"ok"`) {
		t.Errorf("anthropic 响应应译回 OpenAI Chat 形状，实际 %s", string(res.Attempt.Body))
	}
	if !res.Attempt.HasUsage || res.Attempt.Usage.PromptTokens != 2 || res.Attempt.Usage.CompletionTokens != 3 {
		t.Errorf("响应译回后的用量应正确提取，实际 %+v hasUsage=%v", res.Attempt.Usage, res.Attempt.HasUsage)
	}
	entry = BuildLog(&RelayRequest{TraceID: "mix-b", PublicModel: modelName}, res, res.Attempt.Usage, 200, "", Timing{})
	if entry.UpstreamProto != model.ProtocolAnthropic {
		t.Errorf("日志 UpstreamProto 应记凭据实际协议 anthropic-messages，实际 %q", entry.UpstreamProto)
	}

	// ---- 端点协议过滤：渠道 B 只有 anthropic 凭据，限定 openai-chat 时无候选 ----
	if _, in := st.InCooldown(chB.ID, time.Now()); in {
		t.Fatal("渠道 B 成功调用后不应在冷却中")
	}
	resetCalls()
	res, err = svc.Relay(context.Background(), &RelayRequest{
		PublicModel: modelName, AllowedChannels: []uint{chB.ID},
		RequireProtocols: []string{model.ProtocolOpenAIChat},
		UpstreamPath:     "/v1/chat/completions", Body: body, Headers: http.Header{},
	})
	if err == nil {
		t.Fatal("渠道 B 只有 anthropic 凭据时，限定 openai-chat 应无可用渠道")
	}
	if len(getCalls()) != 0 {
		t.Fatalf("协议过滤不匹配时不应发出任何出站请求，实际 %+v", getCalls())
	}
	if !strings.Contains(err.Error(), "没有可用的渠道") {
		t.Errorf("错误应指明无可用渠道，实际 %q", err.Error())
	}
}
