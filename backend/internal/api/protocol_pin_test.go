package api

import (
	"encoding/json"
	"testing"

	"llm-relay/internal/model"
)

// 限定上游协议是「按下游调用密钥限制上游出站协议」，不是「把入站协议强行绑死」：
// 比如限定 openai-responses 的密钥既可以从 /v1/responses 进来（原生直通），
// 也可以从 /v1/chat/completions 进来（Chat→Responses 转换），
// 但候选凭据在 SQL 层就只剩实际出站为 openai-responses 的那些 —— 首跳/重试/冷却接管都不例外。
func TestRequiredProtocolsFor(t *testing.T) {
	keyPin := func(pin string) *model.APIKey { return &model.APIKey{UpstreamProtocol: pin} }

	cases := []struct {
		name       string
		profile    *inboundProfile
		key        *model.APIKey
		wantProtos []string
		wantOK     bool
	}{
		{"不限定：Responses 入站允许所有对话协议", profileOpenAIResponses, keyPin(""), chatChannelProtocols, true},
		{"不限定：nil 密钥允许所有对话协议", profileOpenAIResponses, nil, chatChannelProtocols, true},
		{"限定 Responses：Responses 入站只放行 Responses 上游", profileOpenAIResponses, keyPin(" openai-responses "), []string{model.ProtocolOpenAIResponses}, true},
		{"限定 Responses：Chat 入站仍可用 Responses 上游（协议不越界）", profileOpenAIChat, keyPin(model.ProtocolOpenAIResponses), []string{model.ProtocolOpenAIResponses}, true},
		{"限定 Responses：Anthropic 入站也只走 Responses 上游", profileAnthropic, keyPin(model.ProtocolOpenAIResponses), []string{model.ProtocolOpenAIResponses}, true},
		{"限定 Chat：Responses 入站只走 Chat 上游", profileOpenAIResponses, keyPin(model.ProtocolOpenAIChat), []string{model.ProtocolOpenAIChat}, true},
		{"限定 Anthropic：图像直通端点不兼容，明确报错", profileImageGenerations, keyPin(model.ProtocolAnthropic), nil, false},
		{"限定 Anthropic：向量端点不兼容，明确报错", profileEmbeddings, keyPin(model.ProtocolAnthropic), nil, false},
		{"限定 Chat：向量端点允许（在 directChannelProtocols 内）", profileEmbeddings, keyPin(model.ProtocolOpenAIChat), []string{model.ProtocolOpenAIChat}, true},
	}
	for _, c := range cases {
		got, ok := requiredProtocolsFor(c.profile, c.key)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v want=%v", c.name, ok, c.wantOK)
			continue
		}
		if len(got) != len(c.wantProtos) {
			t.Errorf("%s: protocols=%v want=%v", c.name, got, c.wantProtos)
			continue
		}
		for i := range got {
			if got[i] != c.wantProtos[i] {
				t.Errorf("%s: protocols=%v want=%v", c.name, got, c.wantProtos)
				break
			}
		}
	}
	// 未限定时返回副本，防止调用方修改污染包级共享切片 chatChannelProtocols
	got, _ := requiredProtocolsFor(profileOpenAIChat, nil)
	got[0] = "mutated"
	if chatChannelProtocols[0] != model.ProtocolOpenAIChat {
		t.Fatal("requiredProtocolsFor 必须返回切片副本，不能污染全局 chatChannelProtocols")
	}
}

func TestAPIKeyUpstreamProtocolValidation(t *testing.T) {
	valid := []string{"", "  ", model.ProtocolOpenAIChat, model.ProtocolOpenAIResponses, model.ProtocolAnthropic, model.ProtocolGemini, model.ProtocolCustom}
	for _, v := range valid {
		var p keyPayload
		if err := json.Unmarshal([]byte(`{"upstream_protocol":`+jsonString(v)+`}`), &p); err != nil || p.UpstreamProtocol == nil {
			t.Fatalf("解析 %q 失败: %v", v, err)
		}
		pin := trimForTest(*p.UpstreamProtocol)
		if !model.ValidAPIKeyUpstreamProtocol(pin) {
			t.Errorf("合法值 %q 被拒绝", pin)
		}
	}
	for _, v := range []string{model.ProtocolEmbeddings, "unknown", "responses"} {
		if model.ValidAPIKeyUpstreamProtocol(v) {
			t.Errorf("非法/非对话上游协议 %q 不应被允许作为限定值", v)
		}
	}
	// nil（未传）与指针指向空串（显式恢复不限制）必须可区分
	var omitted keyPayload
	if err := json.Unmarshal([]byte(`{"name":"x"}`), &omitted); err != nil || omitted.UpstreamProtocol != nil {
		t.Fatal("未传 upstream_protocol 时指针必须为 nil，表示不修改")
	}
	var cleared keyPayload
	if err := json.Unmarshal([]byte(`{"upstream_protocol":""}`), &cleared); err != nil || cleared.UpstreamProtocol == nil || *cleared.UpstreamProtocol != "" {
		t.Fatal("显式传空串必须被识别为清除限定")
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func trimForTest(s string) string {
	var out []byte
	start, end := 0, len(s)
	for start < end && s[start] == ' ' {
		start++
	}
	for end > start && s[end-1] == ' ' {
		end--
	}
	out = append(out, s[start:end]...)
	return string(out)
}
