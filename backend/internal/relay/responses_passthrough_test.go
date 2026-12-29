package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-relay/internal/model"
)

// Responses→Responses 原生直通：请求只允许改顶层 model，
// previous_response_id / encrypted_content reasoning / store / 内置工具 /
// text.verbosity / reasoning.summary / input_file 等全部原样保留，
// 绝不注入 Chat 专用的 stream_options.include_usage。
func TestForwarderNativeResponsesPassthrough(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	upstreamSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1700000000,\"status\":\"in_progress\",\"model\":\"up-model\"}}\n\n" +
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"think\",\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":0}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\",\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"up-model\",\"output\":[{\"type\":\"reasoning\",\"summary\":[]},{\"type\":\"web_search_call\",\"id\":\"ws_1\",\"status\":\"completed\"}],\"usage\":{\"input_tokens\":20,\"output_tokens\":7,\"total_tokens\":27,\"input_tokens_details\":{\"cached_tokens\":5},\"output_tokens_details\":{\"reasoning_tokens\":3}}}}\n\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		if strings.Contains(gotBody, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(upstreamSSE))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1700000000,"status":"completed","model":"up-model","output":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ENC_BLOB"},{"type":"web_search_call","id":"ws_1","status":"completed"},{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[{"type":"url_citation","url":"https://example.com"}]}]}],"output_text":"hello","usage":{"input_tokens":20,"output_tokens":7,"total_tokens":27,"input_tokens_details":{"cached_tokens":5},"output_tokens_details":{"reasoning_tokens":3}}}`))
	}))
	defer srv.Close()

	fwd := NewForwarder(5*time.Second, 5*time.Second)
	// 渠道默认是 openai-chat，凭据覆盖成 openai-responses：必须按凭据协议直通（混配渠道的关键场景）。
	cand := Candidate{
		Channel:            model.Channel{Protocol: model.ProtocolOpenAIChat, BaseURL: srv.URL + "/v1"},
		ChannelKeyProtocol: model.ProtocolOpenAIResponses,
		Binding:            model.ChannelModel{PublicName: "public-m", UpstreamName: "up-model"},
		APIKeyPlain:        "sk-resp",
	}
	rawReq := `{"model":"public-m","previous_response_id":"resp_prev_123","store":false,"stream":true,` +
		`"text":{"format":{"type":"text"},"verbosity":"high"},"reasoning":{"effort":"high","summary":"detailed"},` +
		`"tools":[{"type":"web_search","search_context_size":"low"}],"include":["reasoning.encrypted_content"],` +
		`"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,AAAA"}]},` +
		`{"type":"reasoning","id":"rs_prev","summary":[],"encrypted_content":"PREV_ENC"}]}`

	// 1) 流式原生直通（injectUsage=true 也不许注入 stream_options）
	att, err := fwd.Do(context.Background(), cand, "/v1/chat/completions", []byte(rawReq), http.Header{}, true, false, true)
	if err != nil {
		t.Fatalf("原生直通失败: %v", err)
	}
	if gotPath != "/v1/responses" {
		t.Errorf("Responses 原生直通路径应为 /v1/responses（base 已带 /v1 不重复拼），实际 %s", gotPath)
	}
	if gotAuth != "Bearer sk-resp" {
		t.Errorf("应按凭据 Bearer 鉴权，实际 %q", gotAuth)
	}
	if !att.Passthrough {
		t.Fatal("Responses→Responses 应标记 Attempt.Passthrough=true")
	}
	if strings.Contains(gotBody, "stream_options") || strings.Contains(gotBody, `"messages"`) || strings.Contains(gotBody, "max_tokens") {
		t.Errorf("直通报文不应注入 Chat 字段或 stream_options，实际 %s", gotBody)
	}
	for _, want := range []string{
		`"model":"up-model"`, `"previous_response_id":"resp_prev_123"`, `"store":false`,
		`"verbosity":"high"`, `"summary":"detailed"`, `"type":"web_search"`, `"type":"input_file"`,
		`"encrypted_content":"PREV_ENC"`, `"include":["reasoning.encrypted_content"]`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Errorf("原生直通请求丢失了字段 %s，实际 body=%s", want, gotBody)
		}
	}
	streamRaw, err := io.ReadAll(att.Stream)
	_ = att.Stream.Close()
	if err != nil {
		t.Fatalf("读取直通流失败: %v", err)
	}
	if string(streamRaw) != upstreamSSE {
		t.Errorf("直通 SSE 必须与上游字节一致（不得转成 Chat 再转回 Responses）\n期望: %s\n实际: %s", upstreamSSE, string(streamRaw))
	}

	// 2) 非流式原生直通
	rawNonStream := strings.Replace(rawReq, `"stream":true`, `"stream":false`, 1)
	att2, err := fwd.Do(context.Background(), cand, "/v1/chat/completions", []byte(rawNonStream), http.Header{}, false, false, true)
	if err != nil {
		t.Fatalf("非流式原生直通失败: %v", err)
	}
	if att2.Stream != nil {
		t.Fatal("非流式不应返回 Stream")
	}
	if !strings.Contains(string(att2.Body), `"encrypted_content":"ENC_BLOB"`) ||
		!strings.Contains(string(att2.Body), `"type":"web_search_call"`) ||
		!strings.Contains(string(att2.Body), `"url_citation"`) {
		t.Errorf("非流式直通响应必须保留原生 output 项与 annotations，实际 %s", string(att2.Body))
	}
	if !att2.HasUsage || att2.Usage.PromptTokens != 15 || att2.Usage.CachedTokens != 5 || att2.Usage.CompletionTokens != 7 || att2.Usage.ReasoningTokens != 3 {
		t.Errorf("直通响应 usage 提取错误（缓存命中 5 应从输入 20 中拆出为未命中 15），实际 %+v hasUsage=%v", att2.Usage, att2.HasUsage)
	}

	// 3) 候选协议不是 Responses 时，即使误传 nativePassthrough=true 也绝不走 Responses 直通分支
	candChat := cand
	candChat.ChannelKeyProtocol = model.ProtocolOpenAIChat
	att3, err := fwd.Do(context.Background(), candChat, "/v1/chat/completions", []byte(`{"model":"public-m","messages":[{"role":"user","content":"hi"}],"stream":false}`), http.Header{}, false, false, true)
	if err != nil {
		t.Fatalf("回退候选请求失败: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("非 Responses 候选应走 /v1/chat/completions，实际 %s", gotPath)
	}
	if att3.Passthrough {
		t.Error("非 Responses 候选不应被 Forwarder 标成 Passthrough")
	}
}

func TestIsProtocolPassthroughMatrix(t *testing.T) {
	cases := []struct {
		name     string
		inbound  string
		path     string
		upstream string
		direct   bool
		nativePT bool
		want     bool
	}{
		{"Responses 原生直通", model.ProtocolOpenAIResponses, "/v1/chat/completions", model.ProtocolOpenAIResponses, false, true, true},
		{"Responses 落到 Chat 候选不算直通", model.ProtocolOpenAIResponses, "/v1/chat/completions", model.ProtocolOpenAIChat, false, false, false},
		{"Chat 入站到 Chat 上游是直通", model.ProtocolOpenAIChat, "/v1/chat/completions", model.ProtocolOpenAIChat, false, false, true},
		{"Chat 入站到 custom 上游是直通", model.ProtocolOpenAIChat, "/v1/chat/completions", model.ProtocolCustom, false, false, true},
		{"Chat 入站到 Responses 上游要转译", model.ProtocolOpenAIChat, "/v1/chat/completions", model.ProtocolOpenAIResponses, false, false, false},
		{"Anthropic 入站到 Anthropic 仍经私有字段往返不算原生直通", model.ProtocolAnthropic, "/v1/chat/completions", model.ProtocolAnthropic, false, false, false},
		{"图像直通端点不改协议转换语义", model.ProtocolOpenAIChat, "/v1/images/generations", model.ProtocolOpenAIChat, true, false, false},
		{"向量端点不标对话直通", model.ProtocolEmbeddings, "/v1/embeddings", model.ProtocolOpenAIChat, false, false, false},
	}
	for _, c := range cases {
		req := &RelayRequest{InboundProto: c.inbound, UpstreamPath: c.path, Direct: c.direct}
		cand := Candidate{Channel: model.Channel{Protocol: "ignored-channel-proto"}, ChannelKeyProtocol: c.upstream}
		if got := isProtocolPassthrough(req, cand, c.nativePT); got != c.want {
			t.Errorf("%s：got=%v want=%v", c.name, got, c.want)
		}
	}
}

func TestUsageTeeNativeResponsesAndStreamFailure(t *testing.T) {
	tee := NewUsageTee(nil)
	// 分片跨帧喂入，验证 LineSplitter 与嵌套 response.usage 解析
	full := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"error 只是普通单词\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":100,\"output_tokens\":40,\"total_tokens\":140,\"input_tokens_details\":{\"cached_tokens\":30},\"output_tokens_details\":{\"reasoning_tokens\":12}}}}\n\n"
	for i := 0; i < len(full); i += 7 {
		end := i + 7
		if end > len(full) {
			end = len(full)
		}
		_, _ = tee.Write([]byte(full[i:end]))
	}
	tee.Flush()
	if tee.StreamError() != "" {
		t.Errorf("正常流不应报 StreamError，实际 %q", tee.StreamError())
	}
	u, ok := tee.Usage()
	if !ok || u.PromptTokens != 70 || u.CachedTokens != 30 || u.CompletionTokens != 40 || u.ReasoningTokens != 12 {
		t.Fatalf("Responses 原生 usage 提取错误: %+v ok=%v", u, ok)
	}

	// response.failed 事件必须被旁路观测到
	tee2 := NewUsageTee(nil)
	_, _ = tee2.Write([]byte("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"upstream exploded\"}}}\n\n"))
	tee2.Flush()
	if !strings.Contains(tee2.StreamError(), "upstream exploded") {
		t.Errorf("response.failed 未被识别: %q", tee2.StreamError())
	}

	// type=error 事件必须被旁路观测到
	tee3 := NewUsageTee(nil)
	_, _ = tee3.Write([]byte("data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"slow down\"}\n\n"))
	tee3.Flush()
	if !strings.Contains(tee3.StreamError(), "slow down") {
		t.Errorf("type=error 事件未被识别: %q", tee3.StreamError())
	}
}

func TestBuildLogRecordsUpstreamKeyPassthroughAndTrailProtocol(t *testing.T) {
	cand := Candidate{
		Channel:            model.Channel{ID: 9, Name: "mix-ch", Protocol: model.ProtocolOpenAIChat},
		ChannelKeyID:       42,
		ChannelKeyName:     "resp-key",
		ChannelKeyProtocol: model.ProtocolOpenAIResponses,
		Binding:            model.ChannelModel{PublicName: "m", UpstreamName: "up-m"},
	}
	res := &RelayResult{
		Candidate: cand, Attempt: &Attempt{StatusCode: 200, Passthrough: true}, Passthrough: true,
		Trail: []AttemptTrail{{
			ChannelID: 9, ChannelName: "mix-ch", ChannelKeyID: 41, ChannelKeyName: "chat-key",
			UpstreamProtocol: model.ProtocolOpenAIChat, StatusCode: 401, Error: "bad key",
		}},
	}
	entry := BuildLog(&RelayRequest{TraceID: "t1", InboundProto: model.ProtocolOpenAIResponses, PublicModel: "m"}, res, Usage{}, 200, "", Timing{})
	if entry.ChannelKeyID != 42 || entry.ChannelKeyName != "resp-key" {
		t.Errorf("日志应记录最终承接的上游凭据，实际 %+v", entry)
	}
	if !entry.ProtocolPassthrough || entry.UpstreamProto != model.ProtocolOpenAIResponses {
		t.Errorf("日志直通与出站协议字段错误: %+v", entry)
	}
	trailRaw, err := json.Marshal(entry.RetryTrail)
	if err != nil || !bytes.Contains(trailRaw, []byte(`"upstream_protocol":"openai-chat"`)) {
		t.Errorf("失败链路应记录每一跳的出站协议，实际 %s (err=%v)", string(trailRaw), err)
	}
}

func TestUseNativeResponsesPassthroughPerCandidate(t *testing.T) {
	req := &RelayRequest{InboundProto: model.ProtocolOpenAIResponses, UpstreamPath: "/v1/chat/completions"}
	respCand := Candidate{Channel: model.Channel{Protocol: model.ProtocolOpenAIChat}, ChannelKeyProtocol: model.ProtocolOpenAIResponses}
	chatCand := Candidate{Channel: model.Channel{Protocol: model.ProtocolOpenAIChat}}
	if !useNativeResponsesPassthrough(req, respCand) {
		t.Error("凭据覆盖为 Responses 时应走原生直通")
	}
	if useNativeResponsesPassthrough(req, chatCand) {
		t.Error("凭据为 Chat 时不能走原生直通（须退回通用语 Chat 报文）")
	}
}
