package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/relay"
	"llm-relay/internal/secure"
	"llm-relay/internal/store"
)

func fixtureUpstreamKey(t *testing.T, db *gorm.DB, channelID uint) {
	t.Helper()
	var ch model.Channel
	proto := model.ProtocolOpenAIChat
	if err := db.Select("protocol").First(&ch, channelID).Error; err == nil && ch.Protocol != "" {
		proto = ch.Protocol
	}
	k := model.ChannelKey{ChannelID: channelID, Name: "默认密钥", Protocol: proto, Enabled: true}
	if err := db.Create(&k).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&k) })
}

func TestChannelKeyScope(t *testing.T) {
	s := &Server{deps: &Deps{}}
	old := model.ChannelKey{ID: 1, Name: "k", Protocol: model.ProtocolOpenAIChat, Enabled: true, Models: model.StringList{"a", "b"}}
	allowed := map[string]bool{"a": true}
	if _, err := s.buildChannelKey(model.ChannelKey{ID: 2, Name: "bad", Protocol: model.ProtocolOpenAIChat}, channelKeyPayload{}, allowed); err == nil {
		t.Fatal("不能把缺失的范围保存为全部模型")
	}
	k, err := s.buildChannelKey(old, channelKeyPayload{}, allowed)
	if err != nil || len(k.Models) != 1 || k.Models[0] != "a" {
		t.Fatalf("应只收窄范围: %v %v", k.Models, err)
	}
	if _, err := s.buildChannelKey(old, channelKeyPayload{}, nil); err == nil {
		t.Fatal("不能静默变为全部模型")
	}
	k, err = s.buildChannelKey(old, channelKeyPayload{Models: model.StringList{}}, allowed)
	if err != nil || len(k.Models) != 0 {
		t.Fatal("显式空数组应覆盖全部")
	}
}

func TestChannelKeysAdminRoundTrip(t *testing.T) {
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
	if err := db.AutoMigrate(&model.Channel{}, &model.ChannelKey{}, &model.ChannelModel{}, &model.RequestLog{}); err != nil {
		t.Fatal(err)
	}
	cipher, err := secure.NewCipher(strings.Repeat("z", 32))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{deps: &Deps{Store: st, Cipher: cipher, State: relay.NewChannelState()}}
	r := gin.New()
	registerChannelRoutes(r.Group(""), s)
	call := func(method, path, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "api_key_enc") || strings.Contains(w.Body.String(), "test-secret") {
			t.Fatal("响应不应含密钥")
		}
		return w.Body.String()
	}
	raw := call("POST", "/channels", `{"name":"multi-it","base_url":"https://example.invalid","models":[{"public_name":"alpha"},{"public_name":"beta"},{"public_name":"gamma"}],"keys":[{"name":"a","protocol":"anthropic-messages","api_key":"test-secret-a","models":["alpha"],"priority":2},{"name":"b","protocol":"openai-chat","api_key":"test-secret-b","models":["beta"],"priority":1}]}`, 200)
	var ch model.Channel
	if err = json.Unmarshal([]byte(raw), &ch); err != nil || ch.ID == 0 {
		t.Fatal("渠道创建失败")
	}
	defer db.Delete(&ch)
	defer db.Where("channel_id = ?", ch.ID).Delete(&model.ChannelModel{})
	defer db.Where("channel_id = ?", ch.ID).Delete(&model.ChannelKey{})
	base := fmt.Sprintf("/channels/%d", ch.ID)
	call("POST", "/channels", `{"name":"no-proto-it","base_url":"https://example.invalid","keys":[{"name":"x","no_auth":true,"models":[]}]}`, 400)
	call("POST", "/channels", `{"name":"empty-proto-it","base_url":"https://example.invalid","keys":[{"name":"x","protocol":"","no_auth":true,"models":[]}]}`, 400)
	// 渠道级「默认上游协议」已取消：纯 protocol 更新等同无字段更新（400），
	// 与其它字段一起提交时也绝不改写 channels.protocol 或已有密钥协议。
	call("PUT", base, `{"protocol":"gemini-generateContent"}`, 400)
	call("PUT", base, `{"name":"multi-it","protocol":"gemini-generateContent"}`, 200)
	var afterChProto model.Channel
	if err := db.First(&afterChProto, ch.ID).Error; err != nil || afterChProto.Protocol != model.ProtocolOpenAIChat {
		t.Fatalf("updateChannel 不应改写 channels.protocol（应仍是初始 openai-chat）: got=%q err=%v", afterChProto.Protocol, err)
	}
	call("GET", base+"/models", "", 200)
	var items struct {
		Items []model.ChannelKey `json:"items"`
	}
	if err = json.Unmarshal([]byte(call("GET", base+"/keys", "", 200)), &items); err != nil || len(items.Items) != 2 {
		t.Fatal("密钥列表不完整")
	}
	b, a := items.Items[0], items.Items[1]
	if a.Protocol != model.ProtocolAnthropic || b.Protocol != model.ProtocolOpenAIChat {
		t.Fatal("创建后应保留每把密钥各自指定的协议")
	}
	s.recordChannelTest(db, a, false, "一把失败")
	var afterProbe model.Channel
	if err := db.First(&afterProbe, ch.ID).Error; err != nil || afterProbe.HealthStatus != ch.HealthStatus {
		t.Fatal("单把凭据探测失败不应影响整条渠道")
	}
	s.deps.State.CooldownKey(a.ID, time.Minute)
	s.deps.State.NoteKeyFailure(a.ID)
	if b.Name != "b" {
		t.Fatal("未按优先级排序")
	}
	var summary struct {
		Items []channelListItem `json:"items"`
	}
	if err = json.Unmarshal([]byte(call("GET", "/channels", "", 200)), &summary); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range summary.Items {
		if c.ID == ch.ID {
			found = c.KeyCount == 2 && strings.Join(c.Models, ",") == "alpha,beta"
		}
	}
	if !found {
		t.Fatal("模型摘要应只包含被覆盖的两个模型")
	}
	for _, item := range []struct {
		id   uint
		name string
		want uint
	}{{0, "beta", b.ID}, {a.ID, "", a.ID}, {0, "", b.ID}} {
		_, keys, err := pickTestBinding(db, ch.ID, item.id, item.name)
		if err != nil || len(keys) != 1 || keys[0].ID != item.want {
			t.Fatalf("探测选错密钥: %v", err)
		}
	}
	if _, _, err := pickTestBinding(db, ch.ID, b.ID, "alpha"); err == nil {
		t.Fatal("不应越过密钥范围")
	}
	call("GET", base+"/models/discover?key_id=invalid", "", 400)
	call("GET", base+"/models/discover?key_id=99999999", "", 404)
	call("PUT", base, `{"api_key":"test-secret-c"}`, 400)
	call("PUT", base, `{"name":"bad","models":[],"keys":[]}`, 400)
	call("PUT", base+"/models", `{"items":[{"public_name":"alpha"}]}`, 400)
	call("POST", base+"/keys", `{"name":"missing","protocol":"openai-chat"}`, 400)
	call("POST", base+"/keys", `{"name":"missing-proto","no_auth":true,"models":[]}`, 400)
	call("POST", base+"/keys", `{"name":"empty-proto","protocol":"","no_auth":true,"models":[]}`, 400)
	call("POST", base+"/keys", `{"name":"missing-scope","protocol":"openai-chat","no_auth":true}`, 400)
	call("POST", base+"/keys", `{"name":"null-scope","protocol":"openai-chat","no_auth":true,"models":null}`, 400)
	call("POST", base+"/keys", `{"name":"bad","protocol":"openai-chat","no_auth":true,"models":["unknown"]}`, 400)
	call("PUT", base, fmt.Sprintf(`{"keys":[{"id":%d,"name":"b"},{"id":%d,"name":"a"}]}`, a.ID, b.ID), 200)
	aPath := fmt.Sprintf("%s/keys/%d", base, a.ID)
	bPath := fmt.Sprintf("%s/keys/%d", base, b.ID)
	call("PUT", aPath, `{"priority":0}`, 200)
	check := func(want string) {
		t.Helper()
		var k model.ChannelKey
		if err := db.First(&k, a.ID).Error; err != nil {
			t.Fatal(err)
		}
		plain, err := cipher.Decrypt(k.APIKeyEnc)
		if err != nil || plain != want || k.Protocol != model.ProtocolAnthropic || k.Name != "b" || k.Priority != 0 || strings.Join(k.Models, ",") != "alpha" {
			t.Fatal("更新后密钥 ID、密文、名称、优先级或范围错误")
		}
	}
	check("test-secret-a")
	if _, cooling := s.deps.State.InKeyCooldown(a.ID, time.Now()); !cooling {
		t.Fatal("改名和调优先级不能清掉凭据冷却")
	}
	call("PUT", bPath, `{"protocol":"unsupported"}`, 400)
	call("PUT", bPath, `{"protocol":"openai-responses"}`, 200)
	var updated model.ChannelKey
	if err := db.First(&updated, b.ID).Error; err != nil || updated.Protocol != model.ProtocolOpenAIResponses {
		t.Fatal("单独更新密钥协议失败")
	}
	call("PUT", bPath, `{"protocol":""}`, 400)
	if err := db.First(&updated, b.ID).Error; err != nil || updated.Protocol != model.ProtocolOpenAIResponses {
		t.Fatal("空协议必须被拒绝且保留原协议，不能恢复跟随渠道")
	}
	call("DELETE", bPath, "", 200)
	call("DELETE", aPath, "", 400)
	call("PUT", aPath, `{"enabled":false}`, 400)
	call("PUT", base, `{"api_key":"test-secret-c"}`, 200)
	check("test-secret-c")
	if _, cooling := s.deps.State.InKeyCooldown(a.ID, time.Now()); cooling || s.deps.State.NoteKeyFailure(a.ID) != 1 {
		t.Fatal("新密钥不应继承旧凭据的冷却和连续失败次数")
	}
	var current model.Channel
	if err := db.First(&current, ch.ID).Error; err != nil || current.APIKeyEnc != "" || current.Name != "multi-it" {
		t.Fatal("旧密文残留或事务未回滚")
	}
}
