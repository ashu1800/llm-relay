package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
	"llm-relay/internal/store"
)

// 复制渠道的命名必须保证不重名。
//
// 为什么值得单独测：channels.name **没有唯一索引**，重名不会报错，只会
// 让界面上出现两条一模一样的渠道 —— 用户分不清哪条是哪条，删除时更容易
// 删错。而连点两次「复制」是很常见的操作（没看到反馈就会再点一次）。
func TestUniqueChannelName(t *testing.T) {
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 LLMRELAY_TEST_DSN，跳过 PG 集成测试")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("连测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&model.Channel{}); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	t.Cleanup(func() {
		db.Exec(`DELETE FROM channels WHERE name LIKE 'dupname-%'`)
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	s := &Server{}

	t.Run("库里没有同名时用「原名（副本）」", func(t *testing.T) {
		if got := s.uniqueChannelName(db, "", "dupname-src"); got != "dupname-src（副本）" {
			t.Errorf("实际 %q", got)
		}
	})

	t.Run("已存在则依次加序号", func(t *testing.T) {
		for _, n := range []string{"dupname-src（副本）", "dupname-src（副本） 2"} {
			if err := db.Create(&model.Channel{Name: n, BaseURL: "http://x"}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if got := s.uniqueChannelName(db, "", "dupname-src"); got != "dupname-src（副本） 3" {
			t.Errorf("应跳到序号 3，实际 %q", got)
		}
	})

	t.Run("用户指定名字优先，但重名仍要避让", func(t *testing.T) {
		if err := db.Create(&model.Channel{Name: "dupname-custom", BaseURL: "http://x"}).Error; err != nil {
			t.Fatal(err)
		}
		if got := s.uniqueChannelName(db, "dupname-custom", "whatever"); got != "dupname-custom 2" {
			t.Errorf("指定重名时应加序号，实际 %q", got)
		}
		if got := s.uniqueChannelName(db, "dupname-fresh", "whatever"); got != "dupname-fresh" {
			t.Errorf("指定不重名时应原样使用，实际 %q", got)
		}
	})

	t.Run("超长名字必须压在列宽内（varchar(128)）", func(t *testing.T) {
		// 这里的上限不是随手写的数字，而是 channels.name 的列宽。
		// 曾经按「varchar(191)」把上限设成 150 —— 实测插入直接报
		// value too long for type character varying(128)，而当时的测试
		// 断言的是 150，所以没能拦住。
		const columnWidth = 128

		long := strings.Repeat("名", 300)
		got := s.uniqueChannelName(db, long, "x")
		if r := []rune(got); len(r) > columnWidth {
			t.Errorf("名字必须 ≤ %d 字符（列宽），实际 %d", columnWidth, len(r))
		}

		// 真正插入一次：只断言长度不够，PostgreSQL 的字符计数口径
		// （按 rune 而非字节）才是最终裁判
		if err := db.Create(&model.Channel{Name: got, BaseURL: "http://x"}).Error; err != nil {
			t.Errorf("截断后的名字应当插得进去，实际失败: %v", err)
		}

		// 加到序号之后仍要放得下
		long2 := strings.Repeat("名", 128)
		if err := db.Create(&model.Channel{Name: long2, BaseURL: "http://x"}).Error; err != nil {
			t.Fatalf("铺满列宽的名字应可插入: %v", err)
		}
		got2 := s.uniqueChannelName(db, long2, "x")
		if r := []rune(got2); len(r) > columnWidth {
			t.Errorf("带序号的名字也必须 ≤ %d 字符，实际 %d", columnWidth, len(r))
		}
	})
}

// 复制渠道把渠道、模型白名单与渠道凭据作为一个事务整体复制：
// 新渠道默认停用、旧密钥列不镜像，白名单倍率与全部渠道凭据（密文原样）都在。
func TestDuplicateChannelCopiesKeysAndWitelist(t *testing.T) {
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 LLMRELAY_TEST_DSN，跳过 PG 集成测试")
	}
	st, err := store.OpenByDSN(dsn)
	if err != nil {
		t.Fatalf("连测试库失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := st.DB().DB(); err == nil && sqlDB != nil {
			_ = sqlDB.Close()
		}
	})
	if err := st.Migrate(); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	db := st.DB()
	const prefix = "dup-it-"
	cleanup := func() {
		db.Exec(`DELETE FROM channel_keys WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE ?)`, prefix+"%")
		db.Exec(`DELETE FROM channel_models WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE ?)`, prefix+"%")
		db.Exec(`DELETE FROM channels WHERE name LIKE ?`, prefix+"%")
	}
	cleanup()
	t.Cleanup(cleanup)

	cipher, err := secure.NewCipher(strings.Repeat("q", 32))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{deps: &Deps{Store: st, Cipher: cipher}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerChannelRoutes(r.Group(""), s)

	src := model.Channel{
		Name: prefix + "src", Protocol: model.ProtocolOpenAIChat,
		BaseURL: "http://127.0.0.1:1/v1", Currency: model.CurrencyCNY, Enabled: true,
		MonitorType: "none", HealthStatus: "healthy", LastError: "old", APIKeyHint: "sk-legacy...hint",
	}
	if err := db.Create(&src).Error; err != nil {
		t.Fatalf("建源渠道失败: %v", err)
	}
	db.Exec("UPDATE channels SET api_key_enc = ?, api_key_hint = ? WHERE id = ?", "LEGACY-BLOB", "sk-legacy...hint", src.ID)
	rows := []model.ChannelModel{
		{ChannelID: src.ID, PublicName: prefix + "m1", UpstreamName: "up-1", Enabled: true, Multiplier: 1.5},
		{ChannelID: src.ID, PublicName: prefix + "m2", UpstreamName: "up-2", Enabled: true, Multiplier: 2},
	}
	for _, row := range rows {
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	enc1, _ := cipher.Encrypt("sk-dup-key-one-123")
	enc2, _ := cipher.Encrypt("sk-dup-key-two-123")
	keys := []model.ChannelKey{
		{ChannelID: src.ID, Name: "k1", Protocol: model.ProtocolGemini, APIKeyEnc: enc1, APIKeyHint: "sk-dup...one", Enabled: true, Priority: 2, Models: model.StringList{prefix + "m1"}},
		{ChannelID: src.ID, Name: "k2", Protocol: model.ProtocolOpenAIChat, APIKeyEnc: enc2, APIKeyHint: "sk-dup...two", Enabled: true, Priority: 1, Models: model.StringList{}},
	}
	for _, k := range keys {
		if err := db.Create(&k).Error; err != nil {
			t.Fatal(err)
		}
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/channels/%d/duplicate", src.ID), strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("复制失败: HTTP %d %s", w.Code, w.Body.String())
	}
	var got model.Channel
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("复制响应解析失败: %v", err)
	}
	if got.ID == 0 || got.ID == src.ID {
		t.Fatalf("副本渠道 ID 不对: %d", got.ID)
	}
	if got.Name != prefix+"src（副本）" {
		t.Errorf("副本名字不对: %q", got.Name)
	}
	var newCh model.Channel
	if err := db.First(&newCh, got.ID).Error; err != nil {
		t.Fatal(err)
	}
	if newCh.Enabled || newCh.HealthStatus != "unknown" || newCh.LastError != "" ||
		newCh.Currency != model.CurrencyUSD || newCh.APIKeyEnc != "" || newCh.APIKeyHint != "" {
		t.Errorf("副本运行态/币种/旧密钥列未清干净: %+v", newCh)
	}
	var newModels []model.ChannelModel
	if err := db.Where("channel_id = ?", newCh.ID).Order("id").Find(&newModels).Error; err != nil {
		t.Fatal(err)
	}
	if len(newModels) != 2 || newModels[0].PublicName != prefix+"m1" ||
		newModels[0].UpstreamName != "up-1" || newModels[0].Multiplier != 1.5 ||
		newModels[1].PublicName != prefix+"m2" || newModels[1].Multiplier != 2 {
		t.Errorf("副本模型白名单不完整: %+v", newModels)
	}
	var newKeys []model.ChannelKey
	if err := db.Where("channel_id = ?", newCh.ID).Order("priority, id").Find(&newKeys).Error; err != nil {
		t.Fatal(err)
	}
	if len(newKeys) != 2 {
		t.Fatalf("副本渠道凭据应为 2 把，实际 %d", len(newKeys))
	}
	if newKeys[0].Name != "k2" || len(newKeys[0].Models) != 0 || newKeys[0].APIKeyEnc != enc2 {
		t.Errorf("副本凭据 k2 不对: %+v", newKeys[0])
	}
	if newKeys[1].Name != "k1" || newKeys[1].Protocol != model.ProtocolGemini || len(newKeys[1].Models) != 1 || newKeys[1].Models[0] != prefix+"m1" || newKeys[1].APIKeyEnc != enc1 {
		t.Errorf("副本凭据 k1 不对: %+v", newKeys[1])
	}
	// 源渠道的旧密钥列与凭据保持原样
	var oldCh model.Channel
	if err := db.First(&oldCh, src.ID).Error; err != nil {
		t.Fatal(err)
	}
	if oldCh.APIKeyEnc != "LEGACY-BLOB" || oldCh.APIKeyHint != "sk-legacy...hint" {
		t.Error("复制不应改动源渠道")
	}

	// 不存在的源渠道返回 404
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/channels/99999999/duplicate", strings.NewReader("{}"))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Errorf("不存在的渠道应回 404，实际 %d %s", w2.Code, w2.Body.String())
	}
}
