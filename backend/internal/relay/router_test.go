package relay

import (
	"log/slog"
	"testing"
	"time"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

// cands 按给定顺序造候选（id 即渠道 ID），用来验证「顺序由密钥路由决定」
// 而不是由 id 决定。
func cands(ids ...uint) []Candidate {
	out := make([]Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, Candidate{
			Channel:   model.Channel{ID: id},
			Available: true,
		})
	}
	return out
}

func ids(cs []Candidate) []uint {
	out := make([]uint, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Channel.ID)
	}
	return out
}

func equalIDs(a, b []uint) bool {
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

// sortOrderOf 是密钥顺序的取值函数：列表内取下标，列表外垫底。
func TestSortOrderOf(t *testing.T) {
	order := []uint{90, 50, 10}
	for id, want := range map[uint]int{90: 0, 50: 1, 10: 2, 99: 3, 7: 3} {
		if got := sortOrderOf(order, id); got != want {
			t.Errorf("sortOrderOf(%d) = %d，期望 %d", id, got, want)
		}
	}
	// 空列表：所有渠道都垫底，值一致（顺序退化为稳定排序的原序）
	if sortOrderOf(nil, 10) != 0 || sortOrderOf(nil, 99) != 0 {
		t.Error("空列表应统一返回 0")
	}
}

// 路由顺序完全由密钥的 model_channels 列表决定，与渠道 id 无关。
func TestSortCandidatesFollowsKeyOrder(t *testing.T) {
	// 故意让 id 顺序与密钥顺序相反：按 id 排会把链路倒过来
	cs := cands(10, 50, 90)
	sortCandidates(cs, []uint{90, 50, 10})
	if got := ids(cs); !equalIDs(got, []uint{90, 50, 10}) {
		t.Fatalf("应按密钥顺序 [90 50 10]，实际 %v", got)
	}

	// 密钥没列出的渠道垫底（理论上不该出现，SQL 已按 IN 过滤；
	// 这里钉的是 sortOrderOf 的兜底行为）
	cs2 := cands(10, 99)
	sortCandidates(cs2, []uint{10})
	if got := ids(cs2); !equalIDs(got, []uint{10, 99}) {
		t.Fatalf("列表外的渠道应垫底，实际 %v", got)
	}
}

// 不可用（不在时段内 / 已饱和）的渠道要排到后面，但不能因为密钥顺序靠前就压过
// 「当前不可用」这个事实 —— 否则请求会先撞一条明知道用不了的渠道。
//
// 顺序与可用性冲突时可用性赢：到点才可用的渠道被提前，是既有语义
// （原先它与 weight 的关系也是这样）。
func TestSortCandidatesPutsUnavailableLast(t *testing.T) {
	cs := []Candidate{
		{Channel: model.Channel{ID: 10}, Available: false},
		{Channel: model.Channel{ID: 20}, Available: true},
		{Channel: model.Channel{ID: 30}, Available: true, Saturated: true},
	}
	// 密钥顺序是 10 → 20 → 30
	sortCandidates(cs, []uint{10, 20, 30})
	if got := ids(cs); !equalIDs(got, []uint{20, 30, 10}) {
		t.Fatalf("可用的应排前面（饱和的次之，不可用的最后），实际 %v", got)
	}
}

// 同一可用档内才按密钥顺序：可用性优先分区，顺序在区内生效。
func TestSortCandidatesKeyOrderWithinAvailabilityTier(t *testing.T) {
	cs := []Candidate{
		{Channel: model.Channel{ID: 10}, Available: true},
		{Channel: model.Channel{ID: 20}, Available: false},
		{Channel: model.Channel{ID: 30}, Available: true},
	}
	sortCandidates(cs, []uint{30, 20, 10})
	if got := ids(cs); !equalIDs(got, []uint{30, 10, 20}) {
		t.Fatalf("可用档内按密钥顺序 [30 10]，不可用的 20 垫底，实际 %v", got)
	}
}

func TestSortCandidatesKeepsKeyPriorityWithinChannel(t *testing.T) {
	cs := cands(1, 1, 2, 2)
	for i, id := range []uint{9, 1, 8, 2} {
		cs[i].ChannelKeyID = id
	}
	sortCandidates(cs, []uint{2, 1})
	for i, want := range []uint{8, 2, 9, 1} {
		if cs[i].ChannelKeyID != want {
			t.Fatalf("第 %d 个凭据应为 %d，实际 %d", i, want, cs[i].ChannelKeyID)
		}
	}
}

// 兜底请求的日志：请求名记客户端的原名，兜底标记为真，上游名是默认模型名。
//
// 这三个字段的口径必须一起成立，缺一个就没法排查：
//   - 只记上游名（默认模型名）→ 看不出客户端原本要的是什么，也不知道
//     这条是兜底接的（所有兜底请求都会显示成同一个模型名，与真实调用混在一起）；
//   - 不记兜底标记 → 「我明明请求的是 claude，怎么日志里全是 deepseek」无从解释，
//     更无法回答「有多少请求是被兜底接走的」，而写错模型名从此不再报错，
//     这个标记是唯一的发现途径。
func TestBuildLogMarksFallback(t *testing.T) {
	req := &RelayRequest{TraceID: "t1", PublicModel: "claude-opus-4-7"}
	res := &RelayResult{
		TraceID: "t1",
		Candidate: Candidate{
			Channel:  model.Channel{ID: 7, Name: "DeepSeek"},
			Binding:  model.ChannelModel{PublicName: "deepseek-chat", UpstreamName: "deepseek-chat"},
			Fallback: true,
		},
		Attempt: &Attempt{StatusCode: 200},
	}
	entry := BuildLog(req, res, Usage{}, 200, "", Timing{FirstByteMs: 1, TotalMs: 2})

	if entry.ModelRequested != "claude-opus-4-7" {
		t.Errorf("请求模型应记客户端原名，实际 %q", entry.ModelRequested)
	}
	if entry.ModelUpstream != "deepseek-chat" {
		t.Errorf("上游模型应是默认模型名，实际 %q", entry.ModelUpstream)
	}
	if !entry.FallbackMapped {
		t.Error("兜底接下的请求必须标记 FallbackMapped，否则日志里与真实调用分不开")
	}
}

// 精确命中的请求不能被标成兜底。
//
// 反过来的错误同样致命：把精确命中标成兜底，用户会以为自己的白名单配置没生效。
func TestBuildLogDoesNotMarkExactMatchAsFallback(t *testing.T) {
	req := &RelayRequest{TraceID: "t2", PublicModel: "deepseek-chat"}
	res := &RelayResult{
		TraceID: "t2",
		Candidate: Candidate{
			Channel: model.Channel{ID: 7, Name: "DeepSeek"},
			Binding: model.ChannelModel{PublicName: "deepseek-chat", UpstreamName: "deepseek-chat"},
			// Fallback: false —— 精确命中
		},
		Attempt: &Attempt{StatusCode: 200},
	}
	entry := BuildLog(req, res, Usage{}, 200, "", Timing{FirstByteMs: 1, TotalMs: 2})

	if entry.FallbackMapped {
		t.Error("精确命中的请求不该标成兜底")
	}
}

func TestBuildCandidatesExactMatchNotMisjudgedAsFallback(t *testing.T) {
	r := mustRouter(t)
	rows := []candidateRow{{
		Channel: model.Channel{
			ID: 7, Name: "DeepSeek",
			ExtraConfig: model.JSONMap{"default_model_enabled": true, "default_model": "deepseek-chat"},
		},
		PublicName:   "deepseek-chat",
		UpstreamName: "deepseek-chat",
		BindingID:    11,
		KeyProtocol:  model.ProtocolOpenAIChat,
	}}

	got := r.buildCandidates(rows, CandidateQuery{PublicModel: "deepseek-chat"}, time.Now())

	if len(got) != 1 {
		t.Fatalf("应有 1 条候选，实际 %d", len(got))
	}
	if got[0].Fallback {
		t.Error("请求名与默认模型名相同时，精确命中被误判成了兜底")
	}
}

// mustRouter 造一个够用的路由器（只有解密能力被用到）。
func mustRouter(t *testing.T) *Router {
	t.Helper()
	c, err := secure.NewCipher("test-secret")
	if err != nil {
		t.Fatalf("构造测试用 cipher 失败: %v", err)
	}
	return &Router{cipher: c, state: NewChannelState(), logger: slog.Default()}
}

// 价格是「渠道 × 模型」维度的（见 pricing.Engine），所以计费必须用
// 真正走的那条白名单行的对外名：
//   - 精确命中时它恰好等于请求名（候选查询的条件就是 public_name = 请求名），
//     改用它是一次**行为无变化的等价替换**；
//   - 兜底时它是渠道配置的默认模型名 —— 客户端的 claude-opus-4-7 在渠道里
//     根本没配价，按请求名查只会得到「没配价、记 0 元」，而按默认模型名查
//     才能拿到那条真实存在的单价。
//
// 两种情况用同一个表达式覆盖，不需要判断分支，也不额外加列。
func TestBillingModelPrefersCandidateBinding(t *testing.T) {
	cases := []struct {
		name string
		req  *RelayRequest
		res  *RelayResult
		want string
	}{
		{
			name: "精确命中：等于请求名（等价替换）",
			req:  &RelayRequest{PublicModel: "deepseek-chat"},
			res: &RelayResult{Candidate: Candidate{
				Binding: model.ChannelModel{PublicName: "deepseek-chat"},
			}},
			want: "deepseek-chat",
		},
		{
			name: "精确命中且配了上游名：仍按对外名计费",
			req:  &RelayRequest{PublicModel: "gpt-4o"},
			res: &RelayResult{Candidate: Candidate{
				Binding: model.ChannelModel{PublicName: "gpt-4o", UpstreamName: "openai/gpt-4o"},
			}},
			want: "gpt-4o",
		},
		{
			name: "兜底：按默认模型名计费，不是客户端请求的名字",
			req:  &RelayRequest{PublicModel: "claude-opus-4-7"},
			res: &RelayResult{Candidate: Candidate{
				Binding:  model.ChannelModel{PublicName: "deepseek-chat", UpstreamName: "deepseek-chat"},
				Fallback: true,
			}},
			want: "deepseek-chat",
		},
		{
			name: "没有候选（失败路径）：回落到请求名",
			req:  &RelayRequest{PublicModel: "claude-opus-4-7"},
			res:  &RelayResult{},
			want: "claude-opus-4-7",
		},
		{
			name: "res 为 nil：回落到请求名",
			req:  &RelayRequest{PublicModel: "claude-opus-4-7"},
			res:  nil,
			want: "claude-opus-4-7",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := BillingModel(c.req, c.res); got != c.want {
				t.Errorf("BillingModel = %q，期望 %q", got, c.want)
			}
		})
	}
}

// filterTried 的「二次冷却过滤」必须同时看凭据冷却与渠道冷却：
// 候选是在重试循环外查的，循环内并发请求或上一轮失败刚把某把凭据/渠道
// 打进冷却时，这里要立刻跳过它；同渠道其它未冷却凭据仍须继续参与。
func TestFilterTriedHonorsKeyAndChannelCooldown(t *testing.T) {
	r := mustRouter(t)
	r.state.CooldownKey(2, 30*time.Second)
	cs := []Candidate{
		{Channel: model.Channel{ID: 10}, ChannelKeyID: 1},
		{Channel: model.Channel{ID: 10}, ChannelKeyID: 2}, // 并发请求刚冷却的凭据
		{Channel: model.Channel{ID: 10}, ChannelKeyID: 3},
		{Channel: model.Channel{ID: 20}, ChannelKeyID: 4},
	}
	got := r.filterTried(cs, []uint{1}) // 凭据 1 本次已试过
	if len(got) != 2 {
		t.Fatalf("应剩凭据 3、4，实际 %+v", got)
	}
	if got[0].ChannelKeyID != 3 || got[1].ChannelKeyID != 4 {
		t.Fatalf("同渠道未冷却凭据不应被误剔，实际 key ids %d/%d", got[0].ChannelKeyID, got[1].ChannelKeyID)
	}

	// 渠道级冷却要剔除该渠道全部凭据，其它渠道不受牵连。
	r.state.Cooldown(10, 30*time.Second)
	got = r.filterTried(cs, nil)
	if len(got) != 1 || got[0].ChannelKeyID != 4 {
		t.Fatalf("渠道冷却后应只剩渠道 20 的凭据，实际 %+v", got)
	}
}

// 候选凭据解密：用每行的 key_api_key_enc 解出明文、保留输入（优先级）顺序，
// 一把坏密文只剔除该凭据、不能中断同渠道后续凭据。
func TestBuildCandidatesDecryptsKeepsKeyOrder(t *testing.T) {
	cipher, err := secure.NewCipher("test-secret")
	if err != nil {
		t.Fatal(err)
	}
	encFirst, err := cipher.Encrypt("sk-first")
	if err != nil {
		t.Fatal(err)
	}
	encBad, _ := secure.NewCipher("other-secret")
	badCipherText, _ := encBad.Encrypt("sk-bad")
	encSecond, err := cipher.Encrypt("sk-second")
	if err != nil {
		t.Fatal(err)
	}
	// logger 置空同时钉住解密失败路径不依赖日志器存在。
	r := &Router{cipher: cipher, state: NewChannelState()}
	rows := []candidateRow{
		{Channel: model.Channel{ID: 5, Name: "ch"}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 11, KeyName: "first", KeyAPIKeyEnc: encFirst, KeyProtocol: model.ProtocolOpenAIChat},
		{Channel: model.Channel{ID: 5, Name: "ch"}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 12, KeyName: "bad", KeyAPIKeyEnc: badCipherText, KeyProtocol: model.ProtocolOpenAIChat},
		{Channel: model.Channel{ID: 5, Name: "ch"}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 13, KeyName: "second", KeyAPIKeyEnc: encSecond, KeyProtocol: model.ProtocolOpenAIChat},
		{Channel: model.Channel{ID: 5, Name: "ch"}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 14, KeyName: "noauth", KeyProtocol: model.ProtocolOpenAIChat},
	}
	got := r.buildCandidates(rows, CandidateQuery{PublicModel: "m"}, time.Now())
	if len(got) != 3 {
		t.Fatalf("坏密文凭据应被剔除，期望 3 条，实际 %d: %+v", len(got), got)
	}
	wantKeys := []uint{11, 13, 14}
	wantPlain := []string{"sk-first", "sk-second", ""}
	for i, c := range got {
		if c.ChannelKeyID != wantKeys[i] || c.ChannelKeyName == "" {
			t.Errorf("第 %d 条候选凭据不符: key_id=%d key_name=%q", i, c.ChannelKeyID, c.ChannelKeyName)
		}
		if c.APIKeyPlain != wantPlain[i] {
			t.Errorf("第 %d 条明文 = %q，期望 %q", i, c.APIKeyPlain, wantPlain[i])
		}
	}
	if got[0].ChannelKeyName != "first" || got[1].ChannelKeyName != "second" || got[2].ChannelKeyName != "noauth" {
		t.Errorf("凭据顺序应按输入优先级保持，实际 %q/%q/%q", got[0].ChannelKeyName, got[1].ChannelKeyName, got[2].ChannelKeyName)
	}
}

// 401/403/429/5xx 归因到具体凭据（见 recordFailuresFor）；其余状态码属于渠道/请求级。
func TestKeyFailureStatus(t *testing.T) {
	want := map[int]bool{
		401: true, 403: true, 429: true, 500: true, 502: true, 503: true, 504: true, 599: true,
		400: false, 404: false, 408: false, 409: false, 422: false, 200: false, 0: false,
	}
	for status, w := range want {
		if got := keyFailureStatus(status); got != w {
			t.Errorf("keyFailureStatus(%d) = %v，期望 %v", status, got, w)
		}
	}
}
