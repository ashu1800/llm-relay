package relay

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// 「没有可用渠道」时的补充说明。
//
// 这段文案的每一句都对应一种具体的配置失误，写错了等于把人往错的方向引。
// 最要紧的是「半残的默认模型映射」那一句 —— 开关开着但没填模型名（或填的
// 名字不在自己白名单里）时，请求失败的样子与「完全没配」一模一样，
// 用户对着渠道列表看半天也找不出差在哪。保存接口会拦这种配置，
// 但直接改库、导入旧备份都可能留下它。
func TestModelsHintText(t *testing.T) {
	cases := []struct {
		name            string
		names           []string
		brokenFallback  int
		cooling         int
		fallbackCooling int
		wantContains    []string
		wantAbsent      []string
	}{
		{
			name:  "有可用模型",
			names: []string{"deepseek-chat", "deepseek-reasoner"},
			wantContains: []string{
				"当前范围内可用的模型有 deepseek-chat、deepseek-reasoner",
			},
			wantAbsent: []string{"默认模型映射", "冷却"},
		},
		{
			name:         "一条白名单都没有",
			names:        nil,
			wantContains: []string{"没有任何渠道配置模型白名单"},
			wantAbsent:   []string{"默认模型映射", "冷却"},
		},
		{
			name:           "有半残的兜底配置要点名",
			names:          []string{"deepseek-chat"},
			brokenFallback: 2,
			wantContains: []string{
				"当前范围内可用的模型有 deepseek-chat",
				"另有 2 条渠道开了「默认模型映射」但不会生效",
			},
		},
		{
			// 半残配置与正常渠道可能同时存在：只报其中一种会让用户
			// 以为另一种也没问题
			name:           "一条白名单都没有但仍有半残兜底",
			names:          nil,
			brokenFallback: 1,
			wantContains: []string{
				"没有任何渠道配置模型白名单",
				"另有 1 条渠道开了「默认模型映射」但不会生效",
			},
		},
		{
			name:           "半残数为 0 时不该出现那句话",
			names:          []string{"deepseek-chat"},
			brokenFallback: 0,
			wantContains:   []string{"当前范围内可用的模型有"},
			wantAbsent:     []string{"但不会生效"},
		},
		{
			// 2026-09-20 实测踩到：提示说「没有可用渠道」，紧接着又列出
			// 「可用的模型有 deepseek-v4.1-flash」—— 请求的就是那个模型。
			// 两者都没说谎，但读者只会更困惑。真相是那条渠道正在冷却
			// （连续失败 6 次、退避 30 秒），而冷却状态在内存里，
			// 下面这条 SQL 查不到它。必须由调用方把冷却数传进来点名。
			name:    "渠道都在冷却时必须说明白",
			names:   []string{"deepseek-v4.1-flash", "glm-5.3-flash"},
			cooling: 2,
			wantContains: []string{
				"当前范围内可用的模型有 deepseek-v4.1-flash、glm-5.3-flash",
				"2 条渠道能接这个模型",
				"冷却",
			},
		},
		{
			name:         "冷却数为 0 时不该出现冷却那句",
			names:        []string{"deepseek-chat"},
			cooling:      0,
			wantContains: []string{"当前范围内可用的模型有"},
			wantAbsent:   []string{"冷却"},
		},
		{
			name:           "冷却与半残同时存在，两句都要有",
			names:          []string{"deepseek-chat"},
			cooling:        1,
			brokenFallback: 1,
			wantContains: []string{
				"1 条渠道能接这个模型",
				"另有 1 条渠道开了「默认模型映射」但不会生效",
			},
		},
		{
			// 2026-09-20 实测：用户配了兜底，仍报「没有可用渠道」，而提示
			// 只说「1 条渠道能接这个模型」—— 那句数的是**精确命中**的渠道，
			// 完全没提兜底那条也因为冷却没能顶上。用户据此无法判断
			// 「是兜底没生效，还是兜底也被挡住了」。
			// 开兜底的渠道一起冷却时必须单独说一句。
			name:            "兜底渠道也冷却时要单独说明",
			names:           []string{"claude-sonnet-4-6"},
			cooling:         2,
			fallbackCooling: 1,
			wantContains: []string{
				"2 条渠道能接这个模型",
				"其中 1 条是开了「默认模型映射」的兜底渠道",
			},
		},
		{
			name:            "没有兜底冷却时不提那句",
			names:           []string{"claude-sonnet-4-6"},
			cooling:         1,
			fallbackCooling: 0,
			wantContains:    []string{"1 条渠道能接这个模型"},
			wantAbsent:      []string{"兜底渠道"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := modelsHintText(c.names, c.brokenFallback, c.cooling, c.fallbackCooling)
			for _, want := range c.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("提示里应包含 %q，实际 %q", want, got)
				}
			}
			for _, absent := range c.wantAbsent {
				if strings.Contains(got, absent) {
					t.Errorf("提示里不该出现 %q，实际 %q", absent, got)
				}
			}
		})
	}
}

// 同渠道接管成功（key1 失败、同渠道 key2 成功）后，先前那次失败绝不能
// 在 defer 的异步记账里把渠道重新标成失败 / 推进渠道连击。
func TestRecordFailuresSkipsSucceededChannel(t *testing.T) {
	svc := NewService(newBrokenDB(t), nil, Options{}, nil)
	st := NewChannelState()
	svc.SetChannelState(st)
	svc.recordFailuresFor([]failRecord{
		{channelID: 1, keyID: 11, keyName: "bad-key", status: 401, msg: "上游返回 401"},
		{channelID: 1, keyID: 12, keyName: "ok-key", status: 0, msg: "网络失败"},
		{channelID: 2, keyID: 21, keyName: "other", status: 401, msg: "上游返回 401"},
	}, 1)
	st.mu.Lock()
	chStreak := st.failStreak[1]
	keyStreak := st.keyFailStreak[11]
	otherKeys := st.keyFailStreak[21]
	st.mu.Unlock()
	if chStreak != 0 {
		t.Fatalf("成功渠道 1 不应被记失败，渠道连击应为 0，实际 %d", chStreak)
	}
	if keyStreak != 0 {
		t.Fatalf("成功渠道里的失败凭据不应再记账，凭据连击应为 0，实际 %d", keyStreak)
	}
	if _, cooling := st.InCooldown(1, time.Now()); cooling {
		t.Fatal("成功渠道不应进冷却")
	}
	// 其它渠道的失败照常记账（同一 key 级失败只记凭据连击，不动渠道 2）。
	if otherKeys != 1 {
		t.Fatalf("渠道 2 的凭据失败应记 1 次连击，实际 %d", otherKeys)
	}
}

// 全部凭据都失败仍不能熔断整条渠道：401/429/500 都是凭据级状态码，
// 每条只推进各自 keyFailStreak，渠道 failStreak 保持 0。
func TestRecordFailuresAllKeysFailKeepsChannelHealthy(t *testing.T) {
	svc := NewService(newBrokenDB(t), nil, Options{}, nil)
	st := NewChannelState()
	svc.SetChannelState(st)
	svc.recordFailures([]failRecord{
		{channelID: 7, keyID: 71, keyName: "a", status: 401, msg: "401"},
		{channelID: 7, keyID: 72, keyName: "b", status: 429, msg: "429"},
		{channelID: 7, keyID: 73, keyName: "c", status: 500, msg: "500"},
	})
	st.mu.Lock()
	chStreak := st.failStreak[7]
	k1 := st.keyFailStreak[71]
	k2 := st.keyFailStreak[72]
	k3 := st.keyFailStreak[73]
	st.mu.Unlock()
	if chStreak != 0 {
		t.Fatalf("全部凭据失败也不应推进渠道连击，实际 %d", chStreak)
	}
	if _, cooling := st.InCooldown(7, time.Now()); cooling {
		t.Fatal("全部凭据失败不应熔断整条渠道")
	}
	if k1 != 1 || k2 != 1 || k3 != 1 {
		t.Fatalf("三把凭据应各记 1 次连击，实际 %d/%d/%d", k1, k2, k3)
	}
}

// 渠道级（网络层）失败在同一请求里试遍同渠道多把凭据时，只算这条渠道
// 的 1 次失败，不能因一把凭据一次就把渠道连击推到熔断阈值。
func TestRecordFailuresDedupesChannelFailures(t *testing.T) {
	svc := NewService(newBrokenDB(t), nil, Options{}, nil)
	st := NewChannelState()
	svc.SetChannelState(st)
	svc.recordFailures([]failRecord{
		{channelID: 7, keyID: 71, status: 0, msg: "net"},
		{channelID: 7, keyID: 72, status: 0, msg: "net"},
		{channelID: 7, keyID: 73, status: 0, msg: "net"},
	})
	st.mu.Lock()
	chStreak := st.failStreak[7]
	st.mu.Unlock()
	if chStreak != 1 {
		t.Fatalf("同渠道多把凭据的网络失败应去重为 1 次，实际 %d", chStreak)
	}
	if _, cooling := st.InCooldown(7, time.Now()); cooling {
		t.Fatal("单次请求不应因试遍多把凭据就触发渠道自动冷却")
	}
}

// 请求形状类失败只有**不同渠道**同样报同一状态码才豁免记账；同渠道
// 多把凭据都报 400 不算共识，只记渠道一次。
func TestRecordFailuresSameChannelShapeNotConsensus(t *testing.T) {
	svc := NewService(newBrokenDB(t), nil, Options{}, nil)
	st := NewChannelState()
	svc.SetChannelState(st)
	svc.recordFailures([]failRecord{
		{channelID: 7, keyID: 71, status: 400, shape: true, msg: "400"},
		{channelID: 7, keyID: 72, status: 400, shape: true, msg: "400"},
	})
	st.mu.Lock()
	chStreak := st.failStreak[7]
	st.mu.Unlock()
	if chStreak != 1 {
		t.Fatalf("同渠道两把凭据的 400 不应豁免、也不应重复记账，实际连击 %d", chStreak)
	}

	st2 := NewChannelState()
	svc.SetChannelState(st2)
	svc.recordFailures([]failRecord{
		{channelID: 7, keyID: 71, status: 400, shape: true, msg: "400"},
		{channelID: 8, keyID: 81, status: 400, shape: true, msg: "400"},
	})
	st2.mu.Lock()
	a := st2.failStreak[7]
	b := st2.failStreak[8]
	st2.mu.Unlock()
	if a != 0 || b != 0 {
		t.Fatalf("两个不同渠道的 400 应被共识豁免，实际连击 %d/%d", a, b)
	}
}

// 失败链路 JSON 必须带 channel_key_id / channel_key_name，排障时才能分辨
// 同渠道里是哪把凭据失败了。
func TestTrailToJSONMapIncludesChannelKey(t *testing.T) {
	got := trailToJSONMap([]AttemptTrail{{
		ChannelID: 7, ChannelName: "ch", ChannelKeyID: 3, ChannelKeyName: "primary",
		StatusCode: 429, Error: "limit",
	}})
	steps, ok := got["steps"].([]map[string]any)
	if !ok || len(steps) != 1 {
		t.Fatalf("steps 形状不符: %+v", got)
	}
	if gotID, _ := steps[0]["channel_key_id"].(uint); gotID != 3 {
		t.Errorf("channel_key_id = %v，期望 3", steps[0]["channel_key_id"])
	}
	if gotName, _ := steps[0]["channel_key_name"].(string); gotName != "primary" {
		t.Errorf("channel_key_name = %v，期望 primary", steps[0]["channel_key_name"])
	}
}

// 凭据级冷却只作用于该凭据，且不广播渠道级 cooldown 事件；渠道级冷却
// 仍照旧广播事件。5xx（含 500）也纳入冷却，避免 500 永远不冷却。
func TestApplyCooldownForKeyScopesToKey(t *testing.T) {
	svc := NewService(newBrokenDB(t), nil, Options{}, nil)
	record, snapshot := collectEvents()
	svc.OnChannelEvent = record
	st := NewChannelState()
	svc.SetChannelState(st)

	h := make(http.Header)
	h.Set("Retry-After", "20")
	svc.applyCooldownForKey(5, 55, &Attempt{StatusCode: http.StatusTooManyRequests, Headers: h})
	if left, in := st.InKeyCooldown(55, time.Now()); !in || left < 10*time.Second {
		t.Fatalf("凭据 55 应按 Retry-After 冷却，in=%v left=%v", in, left)
	}
	if _, in := st.InCooldown(5, time.Now()); in {
		t.Fatal("凭据级冷却不应把渠道 5 也冷却")
	}
	if events := snapshot(); len(events) != 0 {
		t.Fatalf("凭据级冷却不应广播渠道 cooldown 事件，实际 %d 条", len(events))
	}

	svc.applyCooldownForKey(5, 56, &Attempt{StatusCode: http.StatusInternalServerError, Headers: make(http.Header)})
	if _, in := st.InKeyCooldown(56, time.Now()); !in {
		t.Fatal("500 也应冷却具体凭据")
	}

	svc.applyCooldown(6, &Attempt{StatusCode: http.StatusTooManyRequests, Headers: make(http.Header)})
	if _, in := st.InCooldown(6, time.Now()); !in {
		t.Fatal("渠道级冷却仍应生效")
	}
	if events := snapshot(); len(events) != 1 || events[0].ChannelID != 6 {
		t.Fatalf("渠道级冷却应广播 1 条渠道 6 事件，实际 %+v", events)
	}
}
