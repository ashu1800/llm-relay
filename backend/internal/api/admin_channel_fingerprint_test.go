package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-relay/internal/model"
	"llm-relay/internal/relay"
	"llm-relay/internal/store"
)

func TestFingerprintSampleUsesChannelProtocol(t *testing.T) {
	const prompt = "fixture-numeric-prompt"
	const upstreamModel = "mapped-model"
	answer := strings.Repeat("17,43,186,229,", 60) + "72"
	cases := []struct {
		protocol, path, contentType, response string
	}{
		{model.ProtocolOpenAIChat, "/v1/chat/completions", "text/event-stream",
			`data: {"choices":[{"index":0,"delta":{"reasoning_content":"99 98"}},{"index":1,"delta":{"content":"97 96"}}]}` + "\r\n\r\n" +
				`data: {"choices":[{"index":0,"delta":{"content":"` + answer[:200] + `"}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"content":"` + answer[200:] + `"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"},
		{model.ProtocolAnthropic, "/v1/messages", "application/json",
			`{"id":"msg","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"99 98"},{"type":"text","text":"` + answer + `"}],"stop_reason":"end_turn"}`},
		{model.ProtocolOpenAIResponses, "/v1/responses", "application/json",
			`{"id":"resp","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + answer + `"}]}]}`},
		{model.ProtocolGemini, "/v1beta/models/mapped-model:streamGenerateContent", "application/json",
			`{"candidates":[{"content":{"parts":[{"thought":true,"text":"99 98"},{"text":"` + answer + `"}]},"finishReason":"STOP"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.protocol, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if r.URL.Path != tc.path || !bytes.Contains(raw, []byte(prompt)) {
					t.Errorf("采样未使用所选凭据的请求格式：%s %s", r.URL.Path, raw)
				}
				if !strings.Contains(r.URL.Path, upstreamModel) && !bytes.Contains(raw, []byte(upstreamModel)) {
					t.Error("未使用模型的上游映射")
				}
				if r.Header.Get("X-Probe-Fixture") != "channel-header" {
					t.Error("未使用渠道配置的请求头")
				}
				w.Header().Set("Content-Type", tc.contentType)
				fmt.Fprint(w, tc.response)
			}))
			defer upstream.Close()
			s := &Server{deps: &Deps{Service: relay.NewService(nil, nil, relay.Options{}, nil)}}
			cand := relay.Candidate{
				Channel: model.Channel{BaseURL: upstream.URL, ExtraConfig: model.JSONMap{
					"headers": map[string]any{"X-Probe-Fixture": "channel-header"},
				}},
				Binding:            model.ChannelModel{PublicName: "alias", UpstreamName: upstreamModel},
				ChannelKeyProtocol: tc.protocol,
			}
			got, err := s.fingerprintSample(context.Background(), cand, prompt)
			if err != nil || got != answer {
				t.Fatalf("期望完整正文（%d 字节），实际 %d 字节，err=%v", len(answer), len(got), err)
			}
		})
	}
}

func TestFingerprintReplyUsesVisibleText(t *testing.T) {
	for _, tc := range []struct {
		name string
		att  *relay.Attempt
		want string
	}{
		{"文本块", &relay.Attempt{Body: []byte(`{"choices":[{"message":{"content":[{"type":"text","text":"12 "},{"type":"thinking","text":"99 "},{"type":"text","text":"35"}]}}]}`)}, "12 35"},
		{"只有推理", &relay.Attempt{Body: []byte(`{"choices":[{"message":{"reasoning_content":"1 2 3"}}]}`)}, ""},
		{"整块错误", &relay.Attempt{Body: []byte(`{"error":{"message":"fixture-private"}}`)}, ""},
		{"流中错误", &relay.Attempt{Stream: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"12 35\"}}]}\n\ndata: {\"error\":{\"message\":\"fixture-private\"}}\n\n"))}, ""},
		{"损坏的回复", &relay.Attempt{Body: []byte("not-json")}, ""},
		{"超长响应", &relay.Attempt{Body: make([]byte, fingerprintReplyLimit+1)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fingerprintReply(tc.att)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("回复 %q, err=%v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-private") {
				t.Fatal("错误泄露了上游回复")
			}
		})
	}
}

func TestFingerprintChannelRejectsImplicitSelection(t *testing.T) {
	r := gin.New()
	registerChannelRoutes(r.Group(""), &Server{})
	for _, body := range []string{`{}`, `{"key_id":1,"model":" "}`, `{"model":"alias"}`, `{"key_id":-1,"model":"alias"}`, `{`} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/channels/1/fingerprint", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("无效选择 %s, HTTP %d", body, w.Code)
		}
	}
}

func TestFingerprintChannelRejectsIncompatibleSelection(t *testing.T) {
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("需独立 PostgreSQL 测试库")
	}
	st, err := store.OpenByDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := st.DB()
	pool, _ := db.DB()
	defer pool.Close()
	if err := db.AutoMigrate(&model.Channel{}, &model.ChannelKey{}, &model.ChannelModel{}); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{Name: "fingerprint-scope", Enabled: true}
	if err := db.Create(&ch).Error; err != nil {
		t.Fatal(err)
	}
	defer db.Delete(&ch)
	binding := model.ChannelModel{ChannelID: ch.ID, PublicName: "alias", UpstreamName: "mapped", Enabled: true}
	if err := db.Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	defer db.Delete(&binding)
	keys := []model.ChannelKey{
		{Name: "restricted", ChannelID: ch.ID, Protocol: model.ProtocolOpenAIChat, Enabled: true, Models: model.StringList{"other"}},
		{Name: "embeddings", ChannelID: ch.ID, Protocol: model.ProtocolEmbeddings, Enabled: true, Models: model.StringList{}},
	}
	if err := db.Create(&keys).Error; err != nil {
		t.Fatal(err)
	}
	defer db.Where("channel_id = ?", ch.ID).Delete(&model.ChannelKey{})
	r := gin.New()
	registerChannelRoutes(r.Group(""), &Server{deps: &Deps{Store: st, Service: relay.NewService(db, nil, relay.Options{}, nil)}})
	for _, key := range keys {
		w := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]any{"model": binding.PublicName, "key_id": key.ID})
		r.ServeHTTP(w, httptest.NewRequest("POST", fmt.Sprintf("/channels/%d/fingerprint", ch.ID), bytes.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s 应在采样前拒绝，HTTP %d: %s", key.Name, w.Code, w.Body.String())
		}
	}
}
