package convert

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"

	"llm-relay/internal/model"
)

// ErrUnsupportedContent 表示请求体本身含有目标上游协议表达不了的内容。
//
// 这是**客户端**的问题，不是渠道的问题 —— 换一条渠道结果一样。
// 调用方（relay 包）据此跳过重试、不记渠道失败，直接回 400。
// 若不区分，发一次音频会让每个渠道都白试一遍，并把健康渠道记成故障。
var ErrUnsupportedContent = errors.New("请求内容无法转换为上游协议")

// unsupportedContentError 带上具体原因，便于回一条能读懂的错误。
type unsupportedContentError struct {
	reason string
}

func (e *unsupportedContentError) Error() string { return e.reason }

// Unwrap 让 errors.Is(err, ErrUnsupportedContent) 成立，
// 调用方分类时不必关心具体是哪种内容块。
func (e *unsupportedContentError) Unwrap() error { return ErrUnsupportedContent }

func errUnsupportedContent(reason string) error {
	return &unsupportedContentError{reason: reason}
}

// 出站协议适配的入口。
//
// 站内以 OpenAI Chat Completions 为通用语（入站协议先在 api/protocols.go 归一化），
// 渠道上的 protocol 声明的是**上游**协议。这里把通用语转成上游协议，
// 再把上游的响应转回通用语 —— 后面的用量统计、定价快照、日志与入站改写器
// 都只认通用语，不必知道上游说的是哪种协议。

// UpstreamRequest 按上游协议改写请求路径与请求体。
//
// path 是入站协议对应的默认上游路径（见 api/protocols.go）；
// upstreamModel 是白名单里的上游模型名 —— Gemini 把它放在路径里，
// 转换时必须拿到。只有「对话」类请求才做协议转换：embeddings 没有
// Anthropic / Gemini 的对应物，遇到这类渠道时保持原样，让上游自己报错，
// 比在中转站里造一个假的成功响应好。
func UpstreamRequest(protocol, path string, body []byte, upstreamModel string) (string, []byte, error) {
	if !isChatPath(path) {
		return path, body, nil
	}
	// 工具 / 结构化输出的 JSON Schema 引用归一化（详见 schema_refs.go）：
	// OpenAI 兼容网关代转 Google 模型时只认「根级 $defs 直接子节点」的 $ref，
	// 嵌套定义与深层引用会让整条请求 400。趁还是通用语形状在这里统一整理，
	// 一处覆盖全部出站协议；没有引用问题的请求字节级原样返回。
	var normalized int
	body, normalized = normalizeSchemaRefs(body)
	if normalized > 0 {
		slog.Info("出站 schema 含不合规 $ref，已归一化",
			"protocol", protocol, "model", upstreamModel, "schemas", normalized)
	}
	switch protocol {
	case model.ProtocolAnthropic:
		out, err := OpenAIChatToAnthropicRequest(body)
		if err != nil {
			return "", nil, err
		}
		return "/v1/messages", out, nil
	case model.ProtocolOpenAIResponses:
		// Responses 是**另一套端点**（POST /v1/responses），报文也与 Chat 不同：
		// 不能只换路径，必须整体改写（instructions / input 事件数组 / 扁平 tools）。
		out, err := OpenAIChatToResponsesRequest(body)
		if err != nil {
			return "", nil, err
		}
		return "/v1/responses", stripCacheControlFromJSON(out), nil
	case model.ProtocolGemini:
		out, err := OpenAIChatToGeminiRequest(body)
		if err != nil {
			return "", nil, err
		}
		return GeminiUpstreamPath(upstreamModel, requestIsStream(body)), stripCacheControlFromJSON(out), nil
	default:
		// openai-chat / openai-responses / openai-embeddings / custom：
		// 上游本来就是 OpenAI 形状（responses 与 embeddings 也走 OpenAI 端点），
		// 不需要改写。
		//
		// 但要清掉通用语里可能残留的 cache_control 附加字段：它是为
		// 「入站 Anthropic -> 出站 Anthropic」暂存断点用的，OpenAI 兼容端点
		// 不认识它。严格校验的实现（如 Azure OpenAI）会直接 400。
		//
		// 同样要剔除跨协议归一出来的 off / auto：OpenAI 兼容上游对这两个值
		// 一律 400（见 stripUnsupportedEffort）。原生的 none / minimal / low… 不动。
		return path, stripUnsupportedEffort(stripCacheControlFromJSON(body)), nil
	}
}

// stripCacheControlFromJSON 解析 JSON、递归清掉 cache_control 等
// Anthropic 私有附加字段后再序列化。
//
// 解析失败时原样返回：这个函数只负责去除附加字段，
// 不该因为请求体不是合法 JSON 就让整次转发失败（上游会给出更准确的错误）。
func stripCacheControlFromJSON(body []byte) []byte {
	// 先做子串粗筛再解析：这些字段只可能来自 Anthropic 入站，绝大多数请求
	// 根本没有它们 —— 但下面那个 containsKey 的短路在 Unmarshal **之后**，
	// 全量解析的代价照样付了。数 MB 的长对话每个候选渠道都要再来一遍。
	if !containsPrivateFieldShard(body) {
		return body
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return body
	}
	if !containsAnyKey(v, privateFieldKeys) {
		// 子串命中但不是这两个键（比如正文里恰好写了 "cache_control"）：
		// 直接返回原文避免无谓的重新序列化
		return body
	}
	stripCacheControl(v)
	out, err := json.Marshal(v)
	if err != nil {
		return body
	}
	return out
}

// privateFieldKeys 是需要粗筛的私有字段名。
//
// cache_control 是块级断点，anthropic_params 是请求级特有参数暂存
// （thinking / top_k / metadata / service_tier / output_config /
// context_management），anthropic_blocks 是消息级私有块容器
// （thinking / document 等），anthropic_tool_result 是 tool 消息上暂存的
// 原始 tool_result 内容，defer_loading 是工具条目上的延迟加载标记
// （见 anthropic.go 各自的常量注释）。它们互不包含、都要筛。
//
// anthropic_params 曾经漏在这里：只有「恰好也带 cache_control」的请求才会
// 被子串粗筛命中、连带清掉，单独开 thinking 的请求会把
// {"anthropic_params":{...}} 原样发给 OpenAI 兼容上游（实测确认）。
// 键名与 needle 同源（needle 由本列表派生），以后加私有字段只往这里加一个名字。
var privateFieldKeys = []string{cacheControlKey, anthropicParamsKey, anthropicBlocksKey, anthropicToolResultKey, deferLoadingKey}

// privateFieldNeedles 是粗筛用的子串，由 privateFieldKeys 派生。
var privateFieldNeedles = func() [][]byte {
	out := make([][]byte, 0, len(privateFieldKeys))
	for _, k := range privateFieldKeys {
		out = append(out, []byte(k))
	}
	return out
}()

// containsPrivateFieldShard 判断 body 里是否含有任意一个私有字段的子串。
func containsPrivateFieldShard(body []byte) bool {
	for _, n := range privateFieldNeedles {
		if bytes.Contains(body, n) {
			return true
		}
	}
	return false
}

// containsAnyKey 递归判断结构里是否存在任意一个键。
func containsAnyKey(v any, keys []string) bool {
	for _, k := range keys {
		if containsKey(v, k) {
			return true
		}
	}
	return false
}

// containsKey 递归判断结构里是否存在某个键。
func containsKey(v any, key string) bool {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t[key]; ok {
			return true
		}
		for _, sub := range t {
			if containsKey(sub, key) {
				return true
			}
		}
	case []any:
		for _, sub := range t {
			if containsKey(sub, key) {
				return true
			}
		}
	}
	return false
}

// requestIsStream 读请求体里的 stream 标记。
// Gemini 的流式与否体现在方法名（:streamGenerateContent）上，路径必须与它一致。
func requestIsStream(body []byte) bool {
	// 子串粗筛：没有 "stream" 字样必然 false，免去一次全量 JSON 解析
	if !bytes.Contains(body, streamNeedle) {
		return false
	}
	var payload struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	return payload.Stream
}

var streamNeedle = []byte(`"stream"`)

// UpstreamResponseBody 把非流式响应体转回 OpenAI Chat。
// 解析失败时原样返回：宁可让客户端看到上游的原文，也不要吞掉一次成功的响应。
func UpstreamResponseBody(protocol string, body []byte, upstreamModel string) []byte {
	switch protocol {
	case model.ProtocolAnthropic:
		out, err := AnthropicResponseToOpenAIChat(body, upstreamModel)
		if err != nil {
			return body
		}
		return out
	case model.ProtocolGemini:
		out, err := GeminiResponseToOpenAIChat(body, upstreamModel)
		if err != nil {
			return body
		}
		return out
	case model.ProtocolOpenAIResponses:
		out, err := ResponsesResponseToOpenAIChat(body, upstreamModel)
		if err != nil {
			return body
		}
		return out
	default:
		return body
	}
}

// UpstreamStream 把流式响应体转回 OpenAI Chat 的 SSE 流。
func UpstreamStream(protocol string, r io.ReadCloser, upstreamModel string) io.ReadCloser {
	switch protocol {
	case model.ProtocolAnthropic:
		return NewAnthropicStreamToOpenAIChat(r, upstreamModel)
	case model.ProtocolGemini:
		return NewGeminiStreamToOpenAIChat(r, upstreamModel)
	case model.ProtocolOpenAIResponses:
		return NewResponsesStreamToOpenAIChat(r, upstreamModel)
	default:
		return r
	}
}

// UpstreamErrorMessage 从上游的错误体里抽出可读信息。
//
// 上游报错时报文结构是它自己的协议（Anthropic 是 {"type":"error","error":{...}}），
// 直接把整段 JSON 当 message 回给客户端会套好几层，排障时很难看清是哪一步拒绝了。
func UpstreamErrorMessage(protocol string, body []byte) string {
	if len(body) == 0 {
		return "上游返回了空错误体"
	}
	switch protocol {
	case model.ProtocolAnthropic:
		return AnthropicErrorMessage(body)
	case model.ProtocolGemini:
		return GeminiErrorMessage(body)
	case model.ProtocolOpenAIResponses:
		return ResponsesUpstreamErrorMessage(body)
	default:
		// OpenAI 形状的上游同样把原因放在 error.message 里，但没有种类字段
		return upstreamErrorMessage(body, "")
	}
}

// upstreamErrorMessage 从上游错误体里取出可读可回传的信息。
//
// 四种上游的错误体形状其实只有两个变量：
//   - prefixKey：错误对象里「错误种类」的字段名。Anthropic 与 Responses 用
//     type，Gemini 用 status，OpenAI 形状的上游没有这一层（传空串）。
//   - 顶层 message 兜底：有些上游不套 error 对象，直接把 message 放在顶层。
//
// 这四份实现原先各写一遍，Gemini 那份就漏掉了顶层兜底 —— 于是同一个上游
// 报错，走 Gemini 协议回给用户的是整段原始 JSON，走 Anthropic 协议却是
// 一句人话。直接返回整个 JSON 的话一层套一层很难看懂，所以能提炼就提炼。
//
// 解析不出来时原样返回 body：让上层看到原始报文，好过给一个空串。
func upstreamErrorMessage(body []byte, prefixKey string) string {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return string(body)
	}
	if e := asMap(payload["error"]); e != nil {
		if msg := asString(e["message"]); msg != "" {
			if prefixKey != "" {
				if t := asString(e[prefixKey]); t != "" {
					return t + ": " + msg
				}
			}
			return msg
		}
	}
	if msg := asString(payload["message"]); msg != "" {
		return msg
	}
	return string(body)
}

// IsChatUpstreamPath 报告这条出站路径是否属于会做协议转换的「对话」类请求。
// 转发层收响应时也要用同一判据：非对话端点（embeddings 等）请求不做协议
// 转换，响应也不该按协议改写 —— 否则 OpenAI 形状的 embeddings 响应会被
// 当成 Anthropic 消息解成残缺的 chat.completion（data 整段丢掉）。
func IsChatUpstreamPath(path string) bool {
	return isChatPath(path)
}

// isChatPath 判断这次请求是不是「对话」类。
func isChatPath(path string) bool {
	return strings.HasPrefix(path, "/v1/chat/completions")
}
