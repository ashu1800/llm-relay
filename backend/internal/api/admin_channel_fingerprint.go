package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"llm-relay/internal/fingerprint"
	"llm-relay/internal/model"
	"llm-relay/internal/relay"
	"llm-relay/internal/relay/convert"
)

func (s *Server) fingerprintChannel(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var input struct {
		Model string `json:"model"`
		KeyID uint   `json:"key_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || input.KeyID == 0 || strings.TrimSpace(input.Model) == "" {
		writeChannelError(c, channelInputError("请选择已保存的凭据和对外模型"))
		return
	}
	if s.deps.Service == nil {
		writeUpstreamError(c, http.StatusServiceUnavailable, "转发内核未就绪", "service_unavailable")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 4*time.Minute)
	defer cancel()
	db := s.deps.Store.DB().WithContext(ctx)
	var ch model.Channel
	if err := db.First(&ch, id).Error; err != nil {
		writeChannelError(c, err)
		return
	}
	binding, keys, err := pickTestBinding(db, id, input.KeyID, strings.TrimSpace(input.Model))
	if err != nil {
		writeChannelError(c, err)
		return
	}
	key := keys[0] // pickTestBinding 已按渠道、显式凭据 ID 和模型范围过滤。
	if !slices.Contains(chatChannelProtocols, key.Protocol) {
		writeChannelError(c, channelInputError("指纹检测需要支持文本对话的凭据"))
		return
	}
	if binding.UpstreamName == "" {
		binding.UpstreamName = binding.PublicName
	}
	cand, err := s.channelProbeCandidate(ch, binding, key)
	if err != nil {
		writeUpstreamError(c, http.StatusInternalServerError, "渠道密钥解密失败，请重新填写 API Key", "internal_error")
		return
	}

	result, err := s.fingerprints.Run(ctx, func(ctx context.Context, prompt string) (string, error) {
		return s.fingerprintSample(ctx, cand, prompt)
	})
	switch {
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, fingerprint.ErrBusy):
		writeUpstreamError(c, http.StatusConflict, "已有指纹检测正在运行，请稍后再试", "conflict_error")
	case errors.Is(err, fingerprint.ErrReferenceUnavailable):
		writeUpstreamError(c, http.StatusServiceUnavailable, "无法加载指纹参考库，请检查服务器网络后重试", "reference_unavailable")
	case errors.Is(err, context.DeadlineExceeded):
		writeUpstreamError(c, http.StatusGatewayTimeout, "本轮指纹检测超时", "timeout_error")
	case err != nil:
		writeInternalError(c, err)
	default:
		c.JSON(http.StatusOK, struct {
			*fingerprint.Result
			ChannelID     uint   `json:"channel_id"`
			KeyID         uint   `json:"key_id"`
			Protocol      string `json:"protocol"`
			Model         string `json:"model"`
			UpstreamModel string `json:"upstream_model"`
		}{result, id, key.ID, key.Protocol, binding.PublicName, binding.UpstreamName})
	}
}

func (s *Server) fingerprintSample(ctx context.Context, cand relay.Candidate, prompt string) (string, error) {
	payload := map[string]any{
		"model":    cand.Binding.UpstreamName,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
		"stream":   true,
	}
	// Dubias 仅对必须指定输出预算的 Messages 设置此参数。
	if cand.UpstreamProtocol() == model.ProtocolAnthropic {
		payload["max_tokens"] = 8192
	}
	body, _ := json.Marshal(payload)
	att, err := s.deps.Service.Probe(ctx, cand, body)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("无法读取上游回复，请检查渠道连接和代理")
	}
	if att.Stream != nil {
		defer att.Stream.Close()
	}
	if att.StatusCode < 200 || att.StatusCode >= 300 {
		// 错误体可能回显鉴权信息或自定义请求头。状态码足以定位这次失败。
		return "", fmt.Errorf("上游返回 HTTP %d", att.StatusCode)
	}
	return fingerprintReply(att)
}

// 三百余个整数的正文通常仅数 KB。限额还要容纳逐 token SSE 信封及用量、推理分片。
const fingerprintReplyLimit = 4 << 20

func fingerprintReply(att *relay.Attempt) (string, error) {
	var answer strings.Builder
	if att.Stream == nil {
		if len(att.Body) > fingerprintReplyLimit {
			return "", errors.New("上游采样回复过大")
		}
		if err := appendFingerprintText(&answer, att.Body); err != nil {
			return "", err
		}
	} else {
		limited := &io.LimitedReader{R: att.Stream, N: fingerprintReplyLimit + 1}
		scanner := bufio.NewScanner(limited)
		scanner.Buffer(make([]byte, 8192), convert.MaxSSELine)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if bytes.Equal(line, []byte("data: [DONE]")) {
				break
			}
			payload := convert.DataPayload(line)
			if payload == nil {
				if !bytes.HasPrefix(line, []byte("{")) {
					continue
				}
				payload = line // 部分兼容端点用事件流的 Content-Type 返回整块 Chat JSON。
			}
			if err := appendFingerprintText(&answer, payload); err != nil {
				return "", err
			}
		}
		if limited.N == 0 {
			return "", errors.New("上游采样回复过大")
		}
		if scanner.Err() != nil {
			return "", errors.New("上游采样流读取失败")
		}
	}
	text := strings.TrimSpace(answer.String())
	if text == "" {
		return "", errors.New("上游未返回助手正文")
	}
	return text, nil
}

// Probe 已将各协议归一到 Chat。只取首个候选的可见正文，以免推理中的数字进入评分。
func appendFingerprintText(answer *strings.Builder, payload []byte) error {
	var frame struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content json.RawMessage `json:"content"`
			} `json:"delta"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(payload, &frame) != nil {
		return errors.New("上游返回了无效的采样报文")
	}
	if len(frame.Error) > 0 && string(frame.Error) != "null" {
		return errors.New("上游在采样回复中报告错误")
	}
	for _, choice := range frame.Choices {
		if choice.Index != 0 {
			continue
		}
		content := choice.Delta.Content
		if len(content) == 0 {
			content = choice.Message.Content
		}
		if len(content) == 0 {
			continue
		}
		if content[0] == '[' {
			var parts []struct{ Type, Text string }
			if err := json.Unmarshal(content, &parts); err != nil {
				return errors.New("上游返回了无效的正文片段")
			}
			for _, part := range parts {
				if part.Type == "text" {
					answer.WriteString(part.Text)
				}
			}
		} else {
			var text string
			if err := json.Unmarshal(content, &text); err != nil {
				return errors.New("上游返回了无效的正文")
			}
			answer.WriteString(text)
		}
	}
	return nil
}
