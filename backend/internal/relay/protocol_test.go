package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-relay/internal/model"
)

// Candidate.UpstreamProtocol 的判据：只返回凭据自己的 ChannelKeyProtocol，
// 永不回退 Channel.Protocol（渠道默认上游协议功能已取消）。
func TestCandidateUpstreamProtocol(t *testing.T) {
	cases := []struct {
		name    string
		channel string
		key     string
		want    string
	}{
		{"空凭据协议即使渠道有协议也返回空串（不回退）", model.ProtocolAnthropic, "", ""},
		{"空凭据协议且渠道 openai-chat 也返回空串", model.ProtocolOpenAIChat, "", ""},
		{"渠道 anthropic 但凭据 openai-chat", model.ProtocolAnthropic, model.ProtocolOpenAIChat, model.ProtocolOpenAIChat},
		{"渠道 openai 但凭据 anthropic", model.ProtocolOpenAIChat, model.ProtocolAnthropic, model.ProtocolAnthropic},
		{"凭据 gemini 与渠道无关", model.ProtocolOpenAIChat, model.ProtocolGemini, model.ProtocolGemini},
		{"凭据 responses 与渠道无关", model.ProtocolAnthropic, model.ProtocolOpenAIResponses, model.ProtocolOpenAIResponses},
	}
	for _, c := range cases {
		cand := Candidate{Channel: model.Channel{Protocol: c.channel}, ChannelKeyProtocol: c.key}
		if got := cand.UpstreamProtocol(); got != c.want {
			t.Errorf("%s：UpstreamProtocol() = %q，期望 %q", c.name, got, c.want)
		}
	}
}

// buildCandidates 要把凭据协议带进候选；空协议或非法协议（手工改库、损坏数据、迁移前旧行）
// 必须像坏密文一样剔出去并留日志，绝不回退渠道协议或静默按 OpenAI 形状发往上游。
func TestBuildCandidatesKeepsAndValidatesKeyProtocol(t *testing.T) {
	// logger 置空同时钉住告警路径不依赖日志器存在。
	r := &Router{state: NewChannelState()}
	rows := []candidateRow{
		{Channel: model.Channel{ID: 5, Name: "ch", Protocol: model.ProtocolAnthropic}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 11, KeyName: "empty", KeyProtocol: ""},
		{Channel: model.Channel{ID: 5, Name: "ch", Protocol: model.ProtocolAnthropic}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 12, KeyName: "explicit", KeyProtocol: model.ProtocolAnthropic},
		{Channel: model.Channel{ID: 5, Name: "ch", Protocol: model.ProtocolAnthropic}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 13, KeyName: "override", KeyProtocol: model.ProtocolOpenAIChat},
		{Channel: model.Channel{ID: 5, Name: "ch", Protocol: model.ProtocolOpenAIChat}, PublicName: "m", UpstreamName: "up", BindingID: 50, KeyID: 14, KeyName: "bogus", KeyProtocol: "not-a-protocol"},
	}
	got := r.buildCandidates(rows, CandidateQuery{PublicModel: "m"}, time.Now())
	if len(got) != 2 {
		t.Fatalf("空协议或非法协议凭据都应被剔除，期望 2 条候选，实际 %d: %+v", len(got), got)
	}
	if got[0].ChannelKeyID != 12 || got[0].UpstreamProtocol() != model.ProtocolAnthropic {
		t.Errorf("第一条有效凭据应是显式 anthropic，实际 id=%d protocol=%q", got[0].ChannelKeyID, got[0].UpstreamProtocol())
	}
	if got[1].ChannelKeyID != 13 || got[1].ChannelKeyProtocol != model.ProtocolOpenAIChat || got[1].UpstreamProtocol() != model.ProtocolOpenAIChat {
		t.Errorf("第二条有效凭据应是指定 openai-chat，实际 %+v", got[1])
	}
}

// 混合协议转发：请求转换、鉴权头、响应转换全部按凭据实际协议走，
// 而不是只看渠道协议。
func TestForwarderUsesKeyProtocolForChat(t *testing.T) {
	var gotPath string
	var gotHeader http.Header
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		if gotPath == "/v1/messages" {
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"up-m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"up-m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`))
	}))
	defer srv.Close()

	fwd := NewForwarder(5*time.Second, 0)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	// 1) 渠道是 anthropic，凭据覆盖成 openai-chat：应走 OpenAI 路径与 Bearer 鉴权，
	//    响应不再按 anthropic 解析。
	cand := Candidate{
		Channel:            model.Channel{Protocol: model.ProtocolAnthropic, BaseURL: srv.URL},
		ChannelKeyProtocol: model.ProtocolOpenAIChat,
		Binding:            model.ChannelModel{PublicName: "m", UpstreamName: "up-m"},
		APIKeyPlain:        "sk-override",
	}
	att, err := fwd.Do(context.Background(), cand, "/v1/chat/completions", body, http.Header{}, false, false, false)
	if err != nil {
		t.Fatalf("覆盖成 openai-chat 的凭据转发失败: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("openai-chat 凭据应请求 /v1/chat/completions，实际 %s", gotPath)
	}
	if v := gotHeader.Get("Authorization"); v != "Bearer sk-override" {
		t.Errorf("openai-chat 凭据应用 Bearer 鉴权，实际 Authorization=%q", v)
	}
	if v := gotHeader.Get("x-api-key"); v != "" {
		t.Errorf("openai-chat 凭据不应带 anthropic 的 x-api-key，实际 %q", v)
	}
	if strings.Contains(gotBody, "max_tokens") {
		t.Errorf("openai-chat 凭据不应把请求体转成 anthropic 形状，实际 %s", gotBody)
	}
	if att.StatusCode != 200 || !att.HasUsage {
		t.Errorf("openai-chat 响应应原样拿到用量，实际 status=%d hasUsage=%v", att.StatusCode, att.HasUsage)
	}

	// 2) 渠道是 openai-chat，凭据覆盖成 anthropic-messages：应改写到 /v1/messages、
	//    用 x-api-key 鉴权，响应译回 OpenAI Chat（用量随之提取）。
	cand2 := Candidate{
		Channel:            model.Channel{Protocol: model.ProtocolOpenAIChat, BaseURL: srv.URL},
		ChannelKeyProtocol: model.ProtocolAnthropic,
		Binding:            model.ChannelModel{PublicName: "m", UpstreamName: "up-m"},
		APIKeyPlain:        "sk-ant",
	}
	att2, err := fwd.Do(context.Background(), cand2, "/v1/chat/completions", body, http.Header{}, false, false, false)
	if err != nil {
		t.Fatalf("覆盖成 anthropic-messages 的凭据转发失败: %v", err)
	}
	if gotPath != "/v1/messages" {
		t.Errorf("anthropic-messages 凭据应请求 /v1/messages，实际 %s", gotPath)
	}
	if v := gotHeader.Get("x-api-key"); v != "sk-ant" {
		t.Errorf("anthropic 凭据应用 x-api-key 鉴权，实际 %q", v)
	}
	if v := gotHeader.Get("Authorization"); v != "" {
		t.Errorf("anthropic 凭据不应带 Bearer 头，实际 %q", v)
	}
	if !strings.Contains(gotBody, `"max_tokens"`) {
		t.Errorf("anthropic 请求体应被转换（含 max_tokens），实际 %s", gotBody)
	}
	if !strings.Contains(string(att2.Body), `"choices"`) || !strings.Contains(string(att2.Body), `"content":"ok"`) {
		t.Errorf("anthropic 响应应译回 OpenAI Chat 形状，实际 %s", string(att2.Body))
	}
	if !att2.HasUsage || att2.Usage.PromptTokens != 2 || att2.Usage.CompletionTokens != 3 {
		t.Errorf("译回后的用量应正确提取，实际 %+v hasUsage=%v", att2.Usage, att2.HasUsage)
	}
}

// embeddings（非对话端点）：请求与响应都不做协议转换（与 convert.UpstreamRequest
// 的对话类判据对称），只有鉴权头按实际出站协议写。
//
// 特别钉住响应：之前无条件按协议转换，OpenAI 形状的 embeddings 响应会被
// Anthropic 解析器当成消息（content 为空）解成 chat.completion，data 整段丢掉。
func TestForwarderEmbeddingsSkipsProtocolConversion(t *testing.T) {
	const resBody = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"up-m","usage":{"prompt_tokens":4,"total_tokens":4}}`
	var gotPath string
	var gotHeader http.Header
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resBody))
	}))
	defer srv.Close()

	fwd := NewForwarder(5*time.Second, 0)
	body := []byte(`{"model":"m","input":"hello"}`)

	cand := Candidate{
		Channel:            model.Channel{Protocol: model.ProtocolAnthropic, BaseURL: srv.URL},
		ChannelKeyProtocol: model.ProtocolAnthropic,
		Binding:            model.ChannelModel{PublicName: "m", UpstreamName: "up-m"},
		APIKeyPlain:        "sk-emb",
	}
	att, err := fwd.Do(context.Background(), cand, "/v1/embeddings", body, http.Header{}, false, false, false)
	if err != nil {
		t.Fatalf("embeddings 转发失败: %v", err)
	}
	if gotPath != "/v1/embeddings" {
		t.Errorf("embeddings 路径不应按协议改写成 /v1/messages，实际 %s", gotPath)
	}
	if !strings.Contains(gotBody, `"input":"hello"`) || strings.Contains(gotBody, "max_tokens") {
		t.Errorf("embeddings 请求体不应按协议转换，实际 %s", gotBody)
	}
	if v := gotHeader.Get("x-api-key"); v != "sk-emb" {
		t.Errorf("鉴权头仍按凭据实际协议写（x-api-key），实际 %q", v)
	}
	if v := gotHeader.Get("Authorization"); v != "" {
		t.Errorf("anthropic 凭据不应带 Bearer 头，实际 %q", v)
	}
	if string(att.Body) != resBody {
		t.Errorf("embeddings 响应不应被协议转换改写（data 不能丢），实际 %s", string(att.Body))
	}
	if !att.HasUsage || att.Usage.PromptTokens != 4 {
		t.Errorf("embeddings 响应的 usage 应原样提取，实际 %+v hasUsage=%v", att.Usage, att.HasUsage)
	}
}

// Probe 对 embeddings 出站协议做原生 /v1/embeddings 处理：探测入参是 Chat 形状
// （messages，见 api/admin_channel_probe），把 prompt 抽出来转成
// {"model": …, "input": …}，否则上游只会报「input is required」。
// 非 embeddings 凭据的探测仍走通用对话路径。
func TestProbeEmbeddingsUsesNativeEndpoint(t *testing.T) {
	var gotPath string
	var gotHeader http.Header
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"up-m","usage":{"prompt_tokens":3,"total_tokens":3}}`))
	}))
	defer srv.Close()

	svc := NewService(nil, nil, Options{FirstByteTimeout: 5 * time.Second}, nil)
	cand := Candidate{
		Channel:            model.Channel{Protocol: model.ProtocolOpenAIChat, BaseURL: srv.URL},
		ChannelKeyProtocol: model.ProtocolEmbeddings,
		Binding:            model.ChannelModel{PublicName: "emb-m", UpstreamName: "up-m"},
		APIKeyPlain:        "sk-emb",
	}
	// 与 api/admin_channel_probe 相同的 Chat 形状探测报文。
	body := []byte(`{"model":"emb-m","messages":[{"role":"user","content":"hi"}],"max_tokens":1024,"stream":false}`)
	att, err := svc.Probe(context.Background(), cand, body)
	if err != nil {
		t.Fatalf("embeddings 探测失败: %v", err)
	}
	if gotPath != "/v1/embeddings" {
		t.Errorf("embeddings 协议探测应原生请求 /v1/embeddings，实际 %s", gotPath)
	}
	if v := gotHeader.Get("Authorization"); v != "Bearer sk-emb" {
		t.Errorf("embeddings 凭据应按 OpenAI 兼容方式鉴权（Bearer），实际 %q", v)
	}
	if strings.Contains(gotBody, `"messages"`) {
		t.Errorf("embeddings 探测报文不应带 messages，实际 %s", gotBody)
	}
	if !strings.Contains(gotBody, `"input":"hi"`) {
		t.Errorf("应从 messages 抽 prompt 转成 input，实际 %s", gotBody)
	}
	if !strings.Contains(gotBody, `"model":"up-m"`) {
		t.Errorf("探测报文应保留模型名，实际 %s", gotBody)
	}
	if att.StatusCode != 200 || !strings.Contains(string(att.Body), `"data"`) {
		t.Errorf("embeddings 响应应原样带回，实际 status=%d body=%s", att.StatusCode, string(att.Body))
	}

	// 多段文本块 content 也抽出并拼成 input。
	multiBody := []byte(`{"model":"emb-m","messages":[{"role":"user","content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}]}`)
	if _, err := svc.Probe(context.Background(), cand, multiBody); err != nil {
		t.Fatalf("多段 content 的 embeddings 探测失败: %v", err)
	}
	if !strings.Contains(gotBody, `"input":"first\nsecond"`) {
		t.Errorf("多段文本块应拼成 input，实际 %s", gotBody)
	}

	// 渠道列写成 anthropic、凭据自身是 openai-chat：探测必须按凭据协议走通用对话路径
	//（既不做 embeddings 特例，也不受渠道旧 protocol 影响）。
	candChat := Candidate{
		Channel:            model.Channel{Protocol: model.ProtocolAnthropic, BaseURL: srv.URL},
		ChannelKeyProtocol: model.ProtocolOpenAIChat,
		Binding:            model.ChannelModel{PublicName: "chat-m", UpstreamName: "up-m"},
		APIKeyPlain:        "sk-chat",
	}
	if _, err := svc.Probe(context.Background(), candChat, body); err != nil {
		t.Fatalf("对话协议探测失败: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("非 embeddings 凭据探测应走 /v1/chat/completions，实际 %s", gotPath)
	}
	if !strings.Contains(gotBody, `"messages"`) {
		t.Errorf("对话协议探测报文应保持 Chat 形状，实际 %s", gotBody)
	}
}
