package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/relay"
	"llm-relay/internal/relay/convert"
)

// 连通性测试的超时。比首字节超时宽松一些：这个请求会等完整响应，
// 而不是只等响应头。
const channelTestTimeout = 25 * time.Second

// 测试用的提示词。一句 "hi" 就够：要验证的是链路（鉴权、协议、出口、模型名），
// 不是模型的回答质量。
const channelTestPrompt = "hi"

// 1024 而不是 64：推理型模型（GLM thinking、deepseek-reasoner 这类）会先把
// 输出预算花在思考上，64 个 token 连思维链都装不下，正文必然为空 ——
// 测试明明通了，界面上却显示「没有任何内容」，看起来像失败。
// 输入只有一句 "hi"，1024 的输出费用依然可以忽略。
const channelTestMaxTokens = 1024

type channelTestPayload struct {
	// Model 是**对外模型名**，留空时用该渠道白名单里的第一条
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	KeyID  uint   `json:"key_id"`
}

// testChannel 往渠道发一句 "hi"，回答「这条渠道现在能不能用」。
//
// 与真实的转发走同一套代码（relay.Forwarder）：协议转换、鉴权头、
// 出站代理、响应转换全都一致。自己拼一个 http 请求去测的话，
// 测通的是「我拼的请求」，不是「中继实际发出去的请求」。
func (s *Server) testChannel(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var p channelTestPayload
	if err := c.ShouldBindJSON(&p); err != nil && !errors.Is(err, io.EOF) {
		writeChannelError(c, channelInputError("测试参数格式无效"))
		return
	}

	db := s.deps.Store.DB()
	var ch model.Channel
	if err := db.First(&ch, id).Error; err != nil {
		writeUpstreamError(c, http.StatusNotFound, "渠道不存在", "not_found_error")
		return
	}
	if s.deps.Service == nil {
		writeUpstreamError(c, http.StatusInternalServerError, "转发内核未就绪", "internal_error")
		return
	}

	// 可手动测试已停用渠道或显式选中的停用凭据，但始终遵守模型范围。
	binding, keys, err := pickTestBinding(db, id, p.KeyID, strings.TrimSpace(p.Model))
	if err != nil {
		writeChannelError(c, err)
		return
	}
	prompt := strings.TrimSpace(p.Prompt)
	if prompt == "" {
		prompt = channelTestPrompt
	}
	body, _ := json.Marshal(map[string]any{
		"model":      binding.UpstreamName,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
		"max_tokens": channelTestMaxTokens,
		"stream":     false,
	})

	ctx, cancel := context.WithTimeout(c.Request.Context(), channelTestTimeout)
	defer cancel()

	start := time.Now()
	var attempted []uint
	for i, ck := range keys {
		cand, err := s.channelProbeCandidate(ch, binding, ck)
		if err != nil {
			writeUpstreamError(c, 500, "渠道密钥解密失败，请重新填写 API Key", "internal_error")
			return
		}
		plain := cand.APIKeyPlain
		attempted = append(attempted, ck.ID)
		att, err := s.deps.Service.Probe(ctx, cand, body)
		// 只在上游明确表示该凭据没有此模型时换下一把，不掩盖鉴权、限流等错误。
		// 所有尝试共用一个超时；手动指定时 keys 只有一项。
		if err == nil && i+1 < len(keys) && ctx.Err() == nil && probeModelNotFound(att) {
			continue
		}
		latency := int(time.Since(start).Milliseconds())

		result := gin.H{
			"latency_ms": latency, "model": binding.PublicName, "upstream_model": binding.UpstreamName,
			"key_id": ck.ID, "protocol": cand.UpstreamProtocol(), "attempted_key_ids": attempted,
		}
		if att != nil && att.Stream != nil {
			defer att.Stream.Close()
		}
		ok := err == nil && !att.Retryable()
		result["ok"] = ok
		if err == nil {
			result["status_code"] = att.StatusCode
		}
		var msg string
		switch {
		case err != nil:
			msg = redactChannelSecret(err.Error(), plain)
		case !ok:
			msg = redactChannelSecret(summarizeUpstreamError(att.Body), plain)
		default:
			reply, finish := probeReply(att, cand.UpstreamProtocol())
			result["reply"] = redactChannelSecret(reply, plain)
			result["finish_reason"] = redactChannelSecret(finish, plain)
		}
		if !ok {
			result["error"] = msg
		}
		s.recordChannelTest(db, ck, ok, msg)
		c.JSON(http.StatusOK, result)
		return
	}
}

func (s *Server) channelProbeCandidate(ch model.Channel, binding model.ChannelModel, key model.ChannelKey) (relay.Candidate, error) {
	plain, err := s.deps.Cipher.Decrypt(key.APIKeyEnc)
	if err != nil {
		return relay.Candidate{}, err
	}
	return relay.Candidate{
		Channel: ch, Binding: binding, ChannelKeyID: key.ID, ChannelKeyName: key.Name,
		ChannelKeyProtocol: key.Protocol, APIKeyPlain: plain, Available: true,
	}, nil
}

func probeModelNotFound(att *relay.Attempt) bool {
	if att.StatusCode < 400 || att.StatusCode == http.StatusUnauthorized || att.StatusCode == http.StatusForbidden || att.StatusCode == http.StatusTooManyRequests {
		return false
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	return json.Unmarshal(att.Body, &payload) == nil &&
		(payload.Error.Code == "model_not_found" || payload.Error.Type == "model_not_found")
}

func probeReply(att *relay.Attempt, protocol string) (string, string) {
	// 即使请求声明 stream:false，上游也可能返回 SSE。
	if att.Stream != nil {
		return readReplyFromStream(att.Stream)
	}
	if protocol == model.ProtocolEmbeddings {
		var result struct {
			Data []struct {
				Embedding []float64 `json:"embedding"`
			} `json:"data"`
		}
		if json.Unmarshal(att.Body, &result) == nil && len(result.Data) > 0 && len(result.Data[0].Embedding) > 0 {
			return fmt.Sprintf("返回 %d 维向量", len(result.Data[0].Embedding)), ""
		}
		return "", ""
	}
	return extractReply(att.Body)
}

// readReplyFromStream 从「上游以流式传输回的响应体」里拼出正文。
//
// 实测上游有两种做法（D1 中转两种都会出现，同一渠道不同时刻还不一样）：
//   - 标准 SSE：一行一个 "data: {chunk}"，chunk 用 choices[].delta；
//   - 更不讲理的：直接把完整的 chat.completion JSON（choices[].message）
//     按 chunked 传输——没有 "data:" 前缀，整行就是一个大 JSON。
//
// 所以这里对每一行：有 "data:" 前缀就剥掉；然后只要是 "{"
// 开头就尝试解析，delta（流式块）与 message（整块响应）两种形状都认，
// 正文优先、思维链兜底。读完即弃。8KB 截到足够界面展示。
func readReplyFromStream(r io.Reader) (string, string) {
	var content, reasoning, extra strings.Builder
	finish := ""
	type segShape struct {
		Content          string `json:"content"`
		ReasoningContent string `json:"reasoning_content"`
		Reasoning        string `json:"reasoning"`
	}
	// 行切分交给 convert.LineSplitter：它同时是探针与 relay.UsageTee 的切分器。
	// 原先这里自带 bufio.Scanner，于是包外多了一份切分实现，而且 Scanner 的
	// 缓冲上限（512KiB）比 convert.MaxSSELine（1MiB）更早触顶 —— 上游发一个
	// 大帧就会静默停止喂行，探针显示「上游没有返回内容」而不是报错。
	//
	// 一次读全是安全的：探针读的是自己的响应体，且正文只留前 8KB。
	onLine := func(line []byte) {
		// 有 data: 前缀就剥掉；没有的（整块 JSON 直接按 chunked 传输）
		// 就看这一行本身是不是 JSON 对象。
		payload := convert.DataPayload(line)
		if payload == nil {
			payload = bytes.TrimSpace(line)
		}
		if len(payload) == 0 || payload[0] != '{' {
			return
		}
		var chunk struct {
			Choices []struct {
				Delta   segShape `json:"delta"`
				Message segShape `json:"message"`
				// 整块响应的正文也可能直接放在 choice 顶层（个别中转的怪形状）
				Text         string `json:"text"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &chunk) != nil {
			return
		}
		for _, c := range chunk.Choices {
			seg := c.Delta
			if seg.Content == "" && seg.ReasoningContent == "" && seg.Reasoning == "" {
				seg = c.Message
			}
			if content.Len() < 8192 {
				content.WriteString(seg.Content)
			}
			if reasoning.Len() < 8192 {
				reasoning.WriteString(seg.ReasoningContent)
				extra.WriteString(seg.Reasoning)
			}
			if content.Len() < 8192 && c.Text != "" {
				content.WriteString(c.Text)
			}
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
		}
	}
	raw, _ := io.ReadAll(r)
	splitter := &convert.LineSplitter{}
	splitter.Feed(raw, onLine)
	// 必须 Flush：上游「整块 JSON 直接按 chunked 传输、末尾不带换行」时，
	// 那一行会留在缓冲里永不回调（bufio.Scanner 在 EOF 时会吐出尾段，
	// LineSplitter 不会）。漏掉这一步，探针会把这类上游误报成「没有返回内容」。
	splitter.Flush(onLine)
	text := strings.TrimSpace(content.String())
	if text == "" {
		text = strings.TrimSpace(reasoning.String())
	}
	if text == "" {
		text = strings.TrimSpace(extra.String())
	}
	return truncate(text, 200), finish
}

func redactChannelSecret(msg, key string) string {
	if key == "" {
		return msg
	}
	return strings.ReplaceAll(msg, key, "****")
}

// 自动测试按优先级选择覆盖指定模型的启用密钥；没有指定模型则从该密钥范围内选。
func pickTestBinding(db *gorm.DB, channelID, keyID uint, name string) (model.ChannelModel, []model.ChannelKey, error) {
	var b model.ChannelModel
	var keys []model.ChannelKey
	q := db.Where("channel_id = ? AND jsonb_typeof(models) = 'array'", channelID)
	if keyID != 0 {
		q = q.Where("id = ?", keyID)
	} else {
		q = q.Where("enabled = true")
	}
	if err := q.Order("priority,id").Find(&keys).Error; err != nil {
		return b, nil, err
	}
	if len(keys) == 0 && keyID != 0 {
		return b, nil, gorm.ErrRecordNotFound
	}
	var bindings []model.ChannelModel
	q = db.Where("channel_id = ? AND enabled = true", channelID)
	if name != "" {
		q = q.Where("public_name = ?", name)
	}
	if err := q.Order("id").Find(&bindings).Error; err != nil {
		return b, nil, err
	}
	// 未指定模型时，按首把可用凭据确定模型，后续只换凭据，不换模型。
	var matched []model.ChannelKey
	for _, k := range keys {
		if len(matched) == 0 {
			for _, row := range bindings {
				if modelAllowed(k.Models, row.PublicName) {
					b = row
					matched = append(matched, k)
					break
				}
			}
		} else if modelAllowed(k.Models, b.PublicName) {
			matched = append(matched, k)
		}
	}
	if len(matched) > 0 {
		return b, matched, nil
	}
	return b, nil, channelInputError("所选密钥没有匹配的启用模型，请检查渠道模型列表和密钥范围")
}

// recordChannelTest 把结果写回渠道的健康状态，列表里的「状态」列随之更新。
func (s *Server) recordChannelTest(db *gorm.DB, key model.ChannelKey, ok bool, msg string) {
	// 手动测试允许选停用的凭据，结果不代表在线渠道。存在其他启用凭据时，
	// 单把失败也不能把整条渠道标为异常。
	if !key.Enabled {
		return
	}
	id := key.ChannelID
	if !ok {
		var others int64
		if err := db.Model(&model.ChannelKey{}).Where("channel_id = ? AND enabled AND id <> ?", id, key.ID).Count(&others).Error; err != nil || others > 0 {
			return
		}
	}
	status := "healthy"
	if !ok {
		status = "degraded"
	}
	now := time.Now()
	// 写失败只影响列表上那个标签，不该让测试本身返回错误
	_ = db.Model(&model.Channel{}).Where("id = ?", id).Updates(map[string]any{
		"health_status": status, "last_error": truncate(msg, 1000), "last_checked_at": &now,
	}).Error
}

// summarizeUpstreamError 从上游错误体里取出人话。
//
// OpenAI 风格是 {"error":{"message":"..."}}，但各家的形状并不统一
// （有的直接给字符串，有的给 {"message":...}），取不到就退回原文。
func summarizeUpstreamError(body []byte) string {
	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return "上游返回了空响应体"
	}
	// 这里刻意不复用 convert.UpstreamErrorMessage：那是给**真实转发**回客户端的
	// 原话（"type: message" 形态，不做截断），而这是给探测面板一行的摘要 ——
	// 形态是 "message (type)"、末尾必须截到 600 字、空响应体还要有一句专属文案。
	// 两者的“认帧”字段集相同（error.message / error.type / 顶层 message），
	// 但输出契约不同，硬合并会把 type 丢掉或把摘要撑爆。
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.Error.Message != "" {
			if parsed.Error.Type != "" {
				return truncate(parsed.Error.Message+" ("+parsed.Error.Type+")", 600)
			}
			return truncate(parsed.Error.Message, 600)
		}
		if parsed.Message != "" {
			return truncate(parsed.Message, 600)
		}
	}
	return truncate(raw, 600)
}

// extractReply 取出助手回复的文本与结束原因，用于在界面上给一个
// 「确实通了」的证据。
//
// 探测与真实转发不同：真实转发的响应会经出站适配器归一，而探测拿到的是
// **上游原生形状**。渠道协议不止一种，正文/结束原因的字段名各说各话，
// 这里按形状逐一认领：
//
//	OpenAI Chat      choices[0].message.{content,reasoning_content,reasoning} + finish_reason
//	Anthropic        content[].text（type=text）+ stop_reason
//	OpenAI Responses output[].content[].text（type=output_text）+ status
//	Gemini           candidates[0].content.parts[].text + finishReason
//
// 正文仍为空时 finish_reason 能说明是为什么（length = 输出预算耗尽）。
// 站内统一格式的 reasoning 字段也在认领范围内（部分上游把思维链放这里）。
func extractReply(body []byte) (string, string) {
	// OpenAI Chat 形状
	var chat struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &chat); err == nil && len(chat.Choices) > 0 {
		c := chat.Choices[0]
		msg := strings.TrimSpace(c.Message.Content)
		if msg == "" {
			msg = strings.TrimSpace(c.Message.ReasoningContent)
		}
		if msg == "" {
			msg = strings.TrimSpace(c.Message.Reasoning)
		}
		return msg, c.FinishReason
	}

	// Anthropic Messages 形状：content 是块数组，只拼 type=text 的正文
	var anthropic struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(body, &anthropic); err == nil && len(anthropic.Content) > 0 {
		var b strings.Builder
		for _, blk := range anthropic.Content {
			if blk.Type == "text" {
				b.WriteString(blk.Text)
			}
		}
		return strings.TrimSpace(b.String()), anthropic.StopReason
	}

	// OpenAI Responses 形状：output[].content[].text（type=output_text）
	var responses struct {
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &responses); err == nil && len(responses.Output) > 0 {
		var b strings.Builder
		for _, item := range responses.Output {
			if item.Type != "message" {
				continue
			}
			for _, seg := range item.Content {
				if seg.Type == "output_text" {
					b.WriteString(seg.Text)
				}
			}
		}
		return strings.TrimSpace(b.String()), responses.Status
	}

	// Gemini generateContent 形状：candidates[0].content.parts[].text
	var gemini struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &gemini); err == nil && len(gemini.Candidates) > 0 {
		var b strings.Builder
		for _, p := range gemini.Candidates[0].Content.Parts {
			b.WriteString(p.Text)
		}
		return strings.TrimSpace(b.String()), gemini.Candidates[0].FinishReason
	}

	return "", ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// 按字节截断可能切坏多字节字符，退回上一个完整字符边界
	cut := s[:n]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}
