package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-relay/internal/model"
)

func TestParseDiscoveredModelIDs(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai", `{"data":[{"id":"gpt-4o"},{"id":"gpt-4o"},{"id":""}]}`, "[gpt-4o]"},
		{"gemini", `{"models":[{"name":"models/gemini-2.5-pro"},{"name":"gemini-2.5-flash"}]}`, "[gemini-2.5-pro gemini-2.5-flash]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDiscoveredModelIDs([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if actual := fmt.Sprint(got); actual != tc.want {
				t.Fatalf("got %s, want %s", actual, tc.want)
			}
		})
	}
	if _, err := parseDiscoveredModelIDs([]byte(`{"data":[]}`)); err == nil {
		t.Fatal("空模型列表应返回错误")
	}
}

func TestDiscoveryURL(t *testing.T) {
	for _, tc := range []struct{ base, protocol, want string }{
		{"", model.ProtocolGemini, "/v1beta/models"},
		{"/", model.ProtocolAnthropic, "/v1/models"},
		{"/v1/", model.ProtocolOpenAIChat, "/v1/models"},
		{"/api/v4", model.ProtocolOpenAIResponses, "/api/v4/models"},
		{"/custom", model.ProtocolCustom, "/custom/models"},
	} {
		const root = "https://upstream.invalid"
		if got := discoveryURL(root+tc.base, tc.protocol); got != root+tc.want {
			t.Errorf("%s: %s, want %s", tc.protocol, got, root+tc.want)
		}
	}
}

// 模型发现按单把密钥协议探测：protocol 未传或为空必须直接 400，不再回退渠道协议。
func TestDiscoverUnsavedChannelModelsRequiresExplicitProtocol(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{}
	r := gin.New()
	r.POST("/channels/models/discover", s.discoverUnsavedChannelModels)
	for _, body := range []string{
		`{"base_url":"https://example.com"}`,
		`{"base_url":"https://example.com","protocol":""}`,
		`{"base_url":"https://example.com","protocol":"   "}`,
		`{"base_url":"https://example.com","protocol":"not-a-protocol"}`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/channels/models/discover", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body=%s 应返回 400，实际 %d: %s", body, w.Code, w.Body.String())
		}
	}
}
