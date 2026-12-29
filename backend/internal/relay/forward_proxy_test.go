package relay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-relay/internal/model"
	"llm-relay/internal/proxy"
)

// 代理不可用时必须失败，绝不能悄悄直连 ——
// 用户配代理往往就是为了不让请求从本机 IP 出去，
// 静默回退会把真实 IP 暴露给上游，而界面上一切正常。
func TestForwarderRefusesToFallBackToDirect(t *testing.T) {
	// 一个真实可达的上游：直连能通，所以「失败」只可能来自代理这一侧
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer up.Close()

	f := NewForwarder(5*time.Second, 0)
	f.SetProxyResolver(func(id uint) (proxy.Config, error) {
		// 解析不出来 = 代理不存在、被停用，或密码解不开
		return proxy.Config{}, errors.New("不存在")
	})

	cand := Candidate{
		Channel:            model.Channel{BaseURL: up.URL, ProxyID: 7},
		ChannelKeyProtocol: model.ProtocolOpenAIChat,
		Binding:            model.ChannelModel{PublicName: "m", UpstreamName: "m"},
	}
	_, err := f.Do(context.Background(), cand, "/v1/chat/completions",
		[]byte(`{"model":"m","messages":[]}`), http.Header{}, false, false, false)
	if err == nil {
		t.Fatal("代理不可用时不该成功")
	}
	// 错误里要带上**具体原因**：不存在 / 被停用 / 密码解不开，
	// 三种情况的下一步动作完全不同，只报「不可用」会让人白跑一趟
	if !strings.Contains(err.Error(), "不存在") {
		t.Errorf("错误应当带上解析失败的具体原因，实际 %v", err)
	}
}

// 模型条目不再单独指定代理，始终使用渠道级代理。
func TestCandidateEgressProxyUsesChannel(t *testing.T) {
	cases := []struct {
		name    string
		channel uint
		binding uint
		want    uint
	}{
		{"channel proxy", 3, 0, 3},
		{"legacy model proxy ignored", 3, 9, 3},
		{"direct", 0, 9, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand := Candidate{Channel: model.Channel{ProxyID: tc.channel}, Binding: model.ChannelModel{ProxyID: tc.binding}}
			if got := cand.EgressProxyID(); got != tc.want {
				t.Errorf("EgressProxyID() = %d, want %d", got, tc.want)
			}
		})
	}
}
