package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/relay"
)

const discoverModelsMaxBytes = 2 << 20

// discoverChannelModels 从已保存渠道的标准模型端点读取模型 ID。
// 兼容 OpenAI/LiteLLM 风格的 {data:[{id}]} 与 Gemini 风格的 {models:[{name}]}。
func (s *Server) discoverChannelModels(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var ch model.Channel
	if err := s.deps.Store.DB().First(&ch, id).Error; err != nil {
		writeUpstreamError(c, http.StatusNotFound, "渠道不存在", "not_found_error")
		return
	}
	q := s.deps.Store.DB().Where("channel_id = ?", id)
	if raw, has := c.GetQuery("key_id"); has {
		kid, err := strconv.ParseUint(raw, 10, 63)
		if err != nil || kid == 0 {
			writeChannelError(c, channelInputError("密钥 ID 无效"))
			return
		}
		q = q.Where("id = ?", kid)
	} else {
		q = q.Where("enabled = true")
	}
	var ck model.ChannelKey
	if err := q.Order("priority,id").First(&ck).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeUpstreamError(c, 404, "渠道密钥不存在或没有启用的凭据", "not_found_error")
		} else {
			writeInternalError(c, err)
		}
		return
	}
	key, err := s.deps.Cipher.Decrypt(ck.APIKeyEnc)
	if err != nil {
		writeUpstreamError(c, 500, "渠道密钥解密失败，请重新填写 API Key", "internal_error")
		return
	}
	if !model.ValidChannelKeyProtocol(ck.Protocol) {
		writeUpstreamError(c, http.StatusBadRequest, "该密钥未设置有效的上游协议，请先选择协议", "invalid_request_error")
		return
	}
	s.fetchDiscoveredChannelModels(c, ch.BaseURL, ck.Protocol, key, ch.ProxyID)
}

// discoverUnsavedChannelModels 从新建渠道表单探测模型列表，不落库。
// 探测的是某把指定密钥的连接：协议必须随这把密钥显式传入，不再接受渠道默认协议。
// 代理只能引用已经存在的代理配置；渠道本身仍然不会被创建。
func (s *Server) discoverUnsavedChannelModels(c *gin.Context) {
	var p struct {
		BaseURL  string `json:"base_url"`
		Protocol string `json:"protocol"`
		APIKey   string `json:"api_key"`
		ProxyID  uint   `json:"proxy_id"`
	}
	if err := c.ShouldBindJSON(&p); err != nil {
		writeUpstreamError(c, http.StatusBadRequest, "请求体解析失败: "+err.Error(), "invalid_request_error")
		return
	}
	if strings.TrimSpace(p.BaseURL) == "" {
		writeUpstreamError(c, http.StatusBadRequest, "渠道上游地址为空", "invalid_request_error")
		return
	}
	p.Protocol = strings.TrimSpace(p.Protocol)
	if !model.ValidChannelKeyProtocol(p.Protocol) {
		writeUpstreamError(c, http.StatusBadRequest, "请指定用于模型发现的密钥上游协议", "invalid_request_error")
		return
	}
	s.fetchDiscoveredChannelModels(c, p.BaseURL, p.Protocol, p.APIKey, p.ProxyID)
}

func discoveryURL(baseURL, protocol string) string {
	path := "/v1/models"
	switch protocol {
	case model.ProtocolGemini:
		path = "/v1beta/models"
	case model.ProtocolCustom:
		path = "/models"
	}
	return relay.BuildUpstreamURL(baseURL, path)
}

func (s *Server) fetchDiscoveredChannelModels(c *gin.Context, baseURL, protocol, key string, proxyID uint) {
	fetcher, cleanup, err := s.newIconFetcher(c.Request.Context(), proxyID)
	if err != nil {
		writeUpstreamError(c, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	defer cleanup()
	u, err := fetcher.validateURL(discoveryURL(baseURL, protocol))
	if err != nil {
		writeUpstreamError(c, http.StatusBadRequest, "上游地址不可用："+err.Error(), "invalid_request_error")
		return
	}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		writeInternalError(c, err)
		return
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		switch protocol {
		case model.ProtocolGemini:
			req.Header.Set("x-goog-api-key", key)
		case model.ProtocolAnthropic:
			req.Header.Set("x-api-key", key)
		default:
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	if protocol == model.ProtocolAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	// 发现请求携带所选凭据，禁止自动跟随重定向。
	client := *fetcher.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		writeUpstreamError(c, 502, "获取上游模型列表失败，请检查地址、代理与网络", "upstream_error")
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, discoverModelsMaxBytes+1))
	if err != nil {
		writeUpstreamError(c, http.StatusBadGateway, "读取上游模型列表失败："+err.Error(), "upstream_error")
		return
	}
	if len(body) > discoverModelsMaxBytes {
		writeUpstreamError(c, http.StatusBadGateway, "上游模型列表响应过大", "upstream_error")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeUpstreamError(c, http.StatusBadGateway, fmt.Sprintf("上游返回 HTTP %d：%s", resp.StatusCode, redactChannelSecret(summarizeUpstreamError(body), key)), "upstream_error")
		return
	}
	items, err := parseDiscoveredModelIDs(body)
	if err != nil {
		writeUpstreamError(c, http.StatusBadGateway, "上游模型列表格式无法识别："+err.Error(), "upstream_error")
		return
	}
	c.JSON(http.StatusOK, gin.H{"models": items, "fetched_at": time.Now().UTC()})
}

func parseDiscoveredModelIDs(body []byte) ([]string, error) {
	var raw struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw.Data)+len(raw.Models))
	add := func(name string) {
		name = strings.TrimSpace(name)
		name = strings.TrimPrefix(name, "models/")
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, item := range raw.Data {
		add(item.ID)
	}
	for _, item := range raw.Models {
		if item.Name != "" {
			add(item.Name)
		} else {
			add(item.ID)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("响应中没有模型 ID")
	}
	return out, nil
}
