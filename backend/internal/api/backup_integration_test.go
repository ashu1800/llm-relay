package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"llm-relay/internal/config"
	"llm-relay/internal/model"
	"llm-relay/internal/secure"
	"llm-relay/internal/store"
)

const backupTestPrefix = "bkup-it-"

type backupTestEnv struct {
	db     *gorm.DB
	st     *store.Store
	cfg    *config.Config
	cipher *secure.Cipher
	srv    *Server
	r      *gin.Engine
}

func newBackupTestEnv(t *testing.T) *backupTestEnv {
	t.Helper()
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 LLMRELAY_TEST_DSN，跳过 PG 集成测试")
	}
	st, err := store.OpenByDSN(dsn)
	if err != nil {
		t.Fatalf("连测试库失败: %v", err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := st.DB().DB(); err == nil && sqlDB != nil {
			_ = sqlDB.Close()
		}
	})
	cfg := config.Default()
	cfg.Security.Secret = "bkup-it-secret-2026-keep-away"
	cipher, err := secure.NewCipher(cfg.Security.Secret)
	if err != nil {
		t.Fatalf("建 cipher 失败: %v", err)
	}
	srv := &Server{deps: &Deps{Config: cfg, Store: st, Cipher: cipher}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/backup/export", srv.exportConfig)
	r.POST("/backup/import", srv.importConfig)
	return &backupTestEnv{db: st.DB(), st: st, cfg: cfg, cipher: cipher, srv: srv, r: r}
}

func (e *backupTestEnv) do(t *testing.T, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func cleanBackupTestData(db *gorm.DB) {
	db.Exec(`DELETE FROM client_aliases WHERE "key" LIKE ?`, backupTestPrefix+"%")
	db.Exec(`DELETE FROM channel_keys WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE ?)`, backupTestPrefix+"%")
	db.Exec(`DELETE FROM channel_models WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE ?)`, backupTestPrefix+"%")
	db.Exec(`DELETE FROM channels WHERE name LIKE ?`, backupTestPrefix+"%")
	db.Exec(`DELETE FROM api_keys WHERE name LIKE ?`, backupTestPrefix+"%")
	db.Exec(`DELETE FROM proxies WHERE name LIKE ?`, backupTestPrefix+"%")
}

func backupExport(t *testing.T, env *backupTestEnv) []byte {
	t.Helper()
	w := env.do(t, "GET", "/backup/export", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("导出失败: HTTP %d %s", w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

func backupImport(t *testing.T, env *backupTestEnv, body []byte) struct {
	Created  map[string]int `json:"created"`
	Skipped  map[string]int `json:"skipped"`
	Warnings []string       `json:"warnings"`
} {
	t.Helper()
	w := env.do(t, http.MethodPost, "/backup/import", body)
	if w.Code != http.StatusOK {
		t.Fatalf("导入失败: HTTP %d %s", w.Code, w.Body.String())
	}
	var rep struct {
		Created  map[string]int `json:"created"`
		Skipped  map[string]int `json:"skipped"`
		Warnings []string       `json:"warnings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatalf("导入响应解析失败: %v（%s）", err, w.Body.String())
	}
	return rep
}

func fixtureBackupChannel(t *testing.T, db *gorm.DB, name string) model.Channel {
	t.Helper()
	ch := model.Channel{
		Name: name, Protocol: model.ProtocolOpenAIChat,
		BaseURL: "http://127.0.0.1:1/v1", Currency: model.CurrencyUSD, Enabled: true,
	}
	if err := db.Create(&ch).Error; err != nil {
		t.Fatalf("建渠道失败: %v", err)
	}
	return ch
}

func fixtureBackupKey(t *testing.T, env *backupTestEnv, ch model.Channel, name, plain string, priority int, models model.StringList) model.ChannelKey {
	t.Helper()
	enc, err := env.cipher.Encrypt(plain)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	k := model.ChannelKey{Protocol: model.ProtocolOpenAIChat,
		ChannelID: ch.ID, Name: name, APIKeyEnc: enc, APIKeyHint: secure.MaskKey(plain),
		Enabled: true, Priority: priority, Models: models,
	}
	if err := env.db.Create(&k).Error; err != nil {
		t.Fatalf("建渠道凭据失败: %v", err)
	}
	return k
}

// v2 备份必须完整带上渠道、模型白名单（含倍率/时段规则）、渠道凭据
// （含模型范围与密文）、代理、API 密钥与客户端映射；导入后能原样恢复，
// 且渠道旧密钥列既不导出也不落库。
func TestBackupV2RoundTrip(t *testing.T) {
	env := newBackupTestEnv(t)
	cleanBackupTestData(env.db)
	t.Cleanup(func() { cleanBackupTestData(env.db) })

	ch := fixtureBackupChannel(t, env.db, backupTestPrefix+"ch-a")
	// 故意在渠道旧列塞残留密文：导出不得镜像它，导入后也不得出现在渠道行上
	env.db.Exec("UPDATE channels SET api_key_enc = ?, api_key_hint = ? WHERE id = ?",
		"LEGACY-BLOB-SECRET", "sk-legacy...hint", ch.ID)

	var rules model.JSONList
	if err := json.Unmarshal([]byte(`[{"days":[1],"start":"09:00","end":"12:00","multiplier":2}]`), &rules); err != nil {
		t.Fatal(err)
	}
	m1 := model.ChannelModel{
		ChannelID: ch.ID, PublicName: backupTestPrefix + "m1",
		UpstreamName: "up-m1", Enabled: true, Multiplier: 1.5, PeakRules: rules,
	}
	m2 := model.ChannelModel{
		ChannelID: ch.ID, PublicName: backupTestPrefix + "m2",
		UpstreamName: "up-m2", Enabled: true, Multiplier: 2,
	}
	for _, row := range []model.ChannelModel{m1, m2} {
		if err := env.db.Create(&row).Error; err != nil {
			t.Fatalf("建白名单失败: %v", err)
		}
	}
	kAll := fixtureBackupKey(t, env, ch, "全部模型", "sk-up-k-all-123456789", 2, model.StringList{})
	kOne := fixtureBackupKey(t, env, ch, "单模型", "sk-up-k-one-123456789", 1, model.StringList{backupTestPrefix + "m1"})
	if err := env.db.Model(&kOne).Update("protocol", model.ProtocolAnthropic).Error; err != nil {
		t.Fatal(err)
	}

	proxyPW := "proxie-pass-12345"
	proxyEnc, _ := env.cipher.Encrypt(proxyPW)
	proxy := model.Proxy{
		Name: backupTestPrefix + "proxie", Protocol: model.ProxyProtocolSOCKS5,
		Host: "127.0.0.1", Port: 1080, PasswordEnc: proxyEnc, Enabled: true,
	}
	if err := env.db.Create(&proxy).Error; err != nil {
		t.Fatalf("建代理失败: %v", err)
	}

	apiPlain := "sk-down-plain-123456789"
	apiHash := secure.HashKey(apiPlain)
	apiEnc, _ := env.cipher.Encrypt(apiPlain)
	apiKey := model.APIKey{
		Name: backupTestPrefix + "key", KeyHash: apiHash, KeyEnc: apiEnc,
		KeyPrefix: apiPlain[:11], Enabled: true,
		AllowedModels: model.StringList{backupTestPrefix + "m1"},
		ModelRoutes:   model.JSONMap{backupTestPrefix + "m1": []any{float64(ch.ID)}},
	}
	if err := env.db.Create(&apiKey).Error; err != nil {
		t.Fatalf("建密钥失败: %v", err)
	}
	alias := model.ClientAlias{Key: backupTestPrefix + "cliant", Name: "备份客户端", Icon: "ab"}
	if err := env.db.Create(&alias).Error; err != nil {
		t.Fatalf("建客户端映射失败: %v", err)
	}

	raw := backupExport(t, env)
	var exported backupBundle
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatalf("导出文件解析失败: %v", err)
	}
	if exported.Version != 2 {
		t.Errorf("导出应为 v2，实际 %d", exported.Version)
	}
	// v2 不能漏导出模型列表
	foundModels := map[string]bool{}
	for _, bd := range exported.Bindings {
		foundModels[bd.PublicName] = true
	}
	if !foundModels[backupTestPrefix+"m1"] || !foundModels[backupTestPrefix+"m2"] {
		t.Errorf("导出缺少模型白名单: %v", foundModels)
	}
	foundKeys := map[string]channelKeyExport{}
	for _, ke := range exported.ChannelKeys {
		foundKeys[ke.Name] = ke
	}
	if foundKeys["全部模型"].APIKeyEnc != kAll.APIKeyEnc {
		t.Errorf("导出的渠道凭据密文不对或不完整")
	}
	if len(foundKeys["全部模型"].Models) != 0 {
		t.Errorf("models: [] 的渠道凭据导出后应仍为空数组: %v", foundKeys["全部模型"].Models)
	}
	if len(foundKeys["单模型"].Models) != 1 || foundKeys["单模型"].Models[0] != backupTestPrefix+"m1" {
		t.Errorf("渠道凭据模型范围导出丢失: %v", foundKeys["单模型"].Models)
	}
	if strings.Contains(string(raw), "LEGACY-BLOB-SECRET") || strings.Contains(string(raw), "sk-legacy...hint") {
		t.Error("导出的渠道上不应镜像旧密钥列")
	}
	if strings.Contains(string(raw), "sk-up-k-all-123456789") || strings.Contains(string(raw), apiPlain) {
		t.Error("备份不应包含上游密钥或 API 密钥明文")
	}

	// 清掉本地 fixture 后从备份恢复
	cleanBackupTestData(env.db)
	rep := backupImport(t, env, raw)
	if rep.Created["渠道"] != 1 || rep.Created["模型白名单"] != 2 ||
		rep.Created["渠道凭据"] != 2 || rep.Created["密钥"] != 1 ||
		rep.Created["代理"] != 1 || rep.Created["客户端显示映射"] != 1 {
		t.Fatalf("导入计数不符: created=%v skipped=%v warnings=%v",
			rep.Created, rep.Skipped, rep.Warnings)
	}

	var newCh model.Channel
	if err := env.db.Where("name = ?", backupTestPrefix+"ch-a").First(&newCh).Error; err != nil {
		t.Fatalf("恢复渠道失败: %v", err)
	}
	if newCh.ID == ch.ID {
		t.Error("恢复渠道应重新分配主键")
	}
	if newCh.Currency != model.CurrencyUSD || !newCh.Enabled {
		t.Errorf("恢复渠道币种/启用状态不对: %q %v", newCh.Currency, newCh.Enabled)
	}
	if newCh.APIKeyEnc != "" || newCh.APIKeyHint != "" {
		t.Errorf("渠道旧密钥列应清空，实际 enc=%q hint=%q", newCh.APIKeyEnc, newCh.APIKeyHint)
	}

	var restoredModels []model.ChannelModel
	if err := env.db.Where("channel_id = ?", newCh.ID).Order("id").Find(&restoredModels).Error; err != nil {
		t.Fatalf("读恢复白名单失败: %v", err)
	}
	if len(restoredModels) != 2 {
		t.Fatalf("恢复白名单条数 %d，期望 2", len(restoredModels))
	}
	byName := map[string]model.ChannelModel{}
	for _, row := range restoredModels {
		byName[row.PublicName] = row
	}
	if byName[backupTestPrefix+"m1"].UpstreamName != "up-m1" ||
		byName[backupTestPrefix+"m1"].Multiplier != 1.5 ||
		len(byName[backupTestPrefix+"m1"].PeakRules) != 1 {
		t.Errorf("恢复的模型白名单丢失映射/倍率/时段规则: %+v", byName[backupTestPrefix+"m1"])
	}

	var restoredKeys []model.ChannelKey
	if err := env.db.Where("channel_id = ?", newCh.ID).Find(&restoredKeys).Error; err != nil {
		t.Fatalf("读恢复渠道凭据失败: %v", err)
	}
	if len(restoredKeys) != 2 {
		t.Fatalf("恢复渠道凭据条数 %d，期望 2: %+v", len(restoredKeys), restoredKeys)
	}
	rk := map[string]model.ChannelKey{}
	for _, row := range restoredKeys {
		rk[row.Name] = row
	}
	if rk["全部模型"].APIKeyEnc != kAll.APIKeyEnc || len(rk["全部模型"].Models) != 0 ||
		rk["全部模型"].Priority != 2 || rk["全部模型"].APIKeyHint != kAll.APIKeyHint {
		t.Errorf("恢复的「全部模型」凭据不一致: %+v", rk["全部模型"])
	}
	if rk["单模型"].Protocol != model.ProtocolAnthropic || rk["单模型"].APIKeyEnc != kOne.APIKeyEnc || len(rk["单模型"].Models) != 1 ||
		rk["单模型"].Models[0] != backupTestPrefix+"m1" || rk["单模型"].Priority != 1 {
		t.Errorf("恢复的「单模型」凭据不一致: %+v", rk["单模型"])
	}
	if plain, err := env.cipher.Decrypt(rk["全部模型"].APIKeyEnc); err != nil || plain != "sk-up-k-all-123456789" {
		t.Errorf("恢复的渠道凭据密文解不回原明文: %q %v", plain, err)
	}

	var restoredAPIKey model.APIKey
	if err := env.db.Where("key_hash = ?", apiHash).First(&restoredAPIKey).Error; err != nil {
		t.Fatalf("恢复 API 密钥失败: %v", err)
	}
	if len(restoredAPIKey.AllowedModels) != 1 || restoredAPIKey.AllowedModels[0] != backupTestPrefix+"m1" {
		t.Errorf("恢复的 API 密钥模型范围不对: %v", restoredAPIKey.AllowedModels)
	}
	routes := KeyRoutesOf(&restoredAPIKey)
	if got := routes[backupTestPrefix+"m1"]; len(got) != 1 || got[0] != newCh.ID {
		t.Errorf("恢复的 API 密钥路由应重映射到新渠道 #%d，实际 %v", newCh.ID, routes)
	}
	if plain, err := env.cipher.Decrypt(restoredAPIKey.KeyEnc); err != nil || plain != apiPlain {
		t.Errorf("恢复的 API 密钥密文解不回原明文: %q %v", plain, err)
	}

	var restoredProxy model.Proxy
	if err := env.db.Where("name = ?", backupTestPrefix+"proxie").First(&restoredProxy).Error; err != nil {
		t.Fatalf("恢复代理失败: %v", err)
	}
	if plain, err := env.cipher.Decrypt(restoredProxy.PasswordEnc); err != nil || plain != proxyPW {
		t.Errorf("恢复的代理密码密文不对: %q %v", plain, err)
	}
	if restoredProxy.LastStatus != "unknown" {
		t.Errorf("导入代理应标未测试，实际 %q", restoredProxy.LastStatus)
	}

	var restoredAlias model.ClientAlias
	if err := env.db.Where("\"key\" = ?", backupTestPrefix+"cliant").First(&restoredAlias).Error; err != nil {
		t.Fatalf("恢复客户端映射失败: %v", err)
	}
	if restoredAlias.Name != "备份客户端" || restoredAlias.Icon != "ab" {
		t.Errorf("恢复客户端映射不对: %+v", restoredAlias)
	}
}

// v1 备份没有 channel_keys：渠道上的单密钥应转换为默认渠道凭据，
// 且语义是「覆盖全部模型」（models: []），不是当时的白名单子集。
func TestBackupV1MigrationCompat(t *testing.T) {
	env := newBackupTestEnv(t)
	cleanBackupTestData(env.db)
	t.Cleanup(func() { cleanBackupTestData(env.db) })

	const v1Plain = "sk-v1-upstream-key-12345"
	v1Enc, _ := env.cipher.Encrypt(v1Plain)
	v1Hint := secure.MaskKey(v1Plain)
	v1DownPlain := "sk-v1-down-key-123456789"
	v1DownHash := secure.HashKey(v1DownPlain)
	modelName := backupTestPrefix + "v1-model"

	b := backupBundle{
		Version:           1,
		App:               "llm-relay",
		SecretFingerprint: secretFingerprint(env.cfg.Security.Secret),
		Channels: []channelExport{{
			Channel: model.Channel{
				ID: 42, Name: backupTestPrefix + "v1-ch", Protocol: model.ProtocolOpenAIChat,
				BaseURL: "http://127.0.0.1:1/v1", Currency: model.CurrencyCNY,
				Enabled: true, APIKeyHint: v1Hint,
			},
			APIKeyEnc: v1Enc,
		}},
		Bindings: []model.ChannelModel{{
			ID: 9, ChannelID: 42, PublicName: modelName,
			UpstreamName: "up-v1", Enabled: true, Multiplier: 1.25,
		}},
		APIKeys: []apiKeyExport{{
			APIKey: model.APIKey{
				ID: 7, Name: backupTestPrefix + "v1-key", Enabled: true,
				AllowedModels: model.StringList{modelName},
			},
			KeyHash: v1DownHash,
		}},
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("构造 v1 备份失败: %v", err)
	}
	rep := backupImport(t, env, raw)
	if rep.Created["渠道"] != 1 || rep.Created["渠道凭据"] != 1 ||
		rep.Created["模型白名单"] != 1 || rep.Created["密钥"] != 1 {
		t.Fatalf("v1 导入计数不符: created=%v skipped=%v warnings=%v",
			rep.Created, rep.Skipped, rep.Warnings)
	}

	var ch model.Channel
	if err := env.db.Where("name = ?", backupTestPrefix+"v1-ch").First(&ch).Error; err != nil {
		t.Fatalf("v1 渠道未恢复: %v", err)
	}
	if ch.Currency != model.CurrencyUSD || ch.APIKeyEnc != "" || ch.APIKeyHint != "" {
		t.Errorf("v1 导入渠道币种/旧列不对: %q %q %q", ch.Currency, ch.APIKeyEnc, ch.APIKeyHint)
	}
	var keys []model.ChannelKey
	if err := env.db.Where("channel_id = ?", ch.ID).Find(&keys).Error; err != nil {
		t.Fatalf("读 v1 默认凭据失败: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("v1 应生成恰好一条默认凭据，实际 %d", len(keys))
	}
	k := keys[0]
	if k.Name != "默认密钥" || !k.Enabled || k.Priority != 0 {
		t.Errorf("v1 默认凭据字段不对: %+v", k)
	}
	if len(k.Models) != 0 {
		t.Errorf("旧单密钥为渠道全部模型，Models 应为 []，实际 %v", k.Models)
	}
	if k.APIKeyEnc != v1Enc || k.APIKeyHint != v1Hint {
		t.Errorf("v1 默认凭据未继承原密文/掩码")
	}
	if plain, err := env.cipher.Decrypt(k.APIKeyEnc); err != nil || plain != v1Plain {
		t.Errorf("v1 默认凭据密文解不开: %q %v", plain, err)
	}

	var key model.APIKey
	if err := env.db.Where("key_hash = ?", v1DownHash).First(&key).Error; err != nil {
		t.Fatalf("v1 API 密钥未恢复: %v", err)
	}
	if len(key.AllowedModels) != 1 || key.AllowedModels[0] != modelName {
		t.Errorf("v1 API 密钥模型范围不对: %v", key.AllowedModels)
	}
	routes := KeyRoutesOf(&key)
	if got := routes[modelName]; len(got) != 1 || got[0] != ch.ID {
		t.Errorf("v1 密钥路由应按现有渠道重建为 [%d]，实际 %v", ch.ID, routes)
	}

	// 再导入一遍：渠道/凭据/密钥都应按自然键幂等跳过，不产生重复
	rep2 := backupImport(t, env, raw)
	var chCount, keyCount, apiCount int64
	env.db.Model(&model.Channel{}).Where("name = ?", backupTestPrefix+"v1-ch").Count(&chCount)
	env.db.Model(&model.ChannelKey{}).Where("channel_id = ?", ch.ID).Count(&keyCount)
	env.db.Model(&model.APIKey{}).Where("key_hash = ?", v1DownHash).Count(&apiCount)
	if chCount != 1 || keyCount != 1 || apiCount != 1 {
		t.Errorf("重复导入不应产生重复数据: channel=%d key=%d api=%d (created=%v)",
			chCount, keyCount, apiCount, rep2.Created)
	}
}

// 同名渠道导入不得改写本机渠道的白名单或渠道凭据：
// 追加模型会让本机 models: [] 的凭据静默获得更大模型范围，追加凭据本身
// 也是把备份的权限塞进本机配置。
func TestBackupSameNameChannelDoesNotWidenLocalKeys(t *testing.T) {
	env := newBackupTestEnv(t)
	cleanBackupTestData(env.db)
	t.Cleanup(func() { cleanBackupTestData(env.db) })

	local := fixtureBackupChannel(t, env.db, backupTestPrefix+"shared")
	localModel := model.ChannelModel{
		ChannelID: local.ID, PublicName: backupTestPrefix + "m1",
		UpstreamName: "up-local", Enabled: true,
	}
	if err := env.db.Create(&localModel).Error; err != nil {
		t.Fatal(err)
	}
	localKey := fixtureBackupKey(t, env, local, "local-key", "sk-local-upstream-123", 0, model.StringList{})

	importedEnc, _ := env.cipher.Encrypt("sk-imported-upstream-123")
	importedHint := secure.MaskKey("sk-imported-upstream-123")
	b := backupBundle{
		Version:           2,
		App:               "llm-relay",
		SecretFingerprint: secretFingerprint(env.cfg.Security.Secret),
		Channels: []channelExport{{
			Channel: model.Channel{
				ID: 555, Name: backupTestPrefix + "shared",
				Protocol: model.ProtocolOpenAIChat, BaseURL: "http://127.0.0.1:9/v1",
				Currency: model.CurrencyUSD, Enabled: true,
			},
		}},
		Bindings: []model.ChannelModel{
			{ID: 1, ChannelID: 555, PublicName: backupTestPrefix + "m1", UpstreamName: "up-x", Enabled: true},
			{ID: 2, ChannelID: 555, PublicName: backupTestPrefix + "m2", UpstreamName: "up-y", Enabled: true},
		},
		ChannelKeys: []channelKeyExport{{
			ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat,
				ID: 3, ChannelID: 555, Name: "imported-key", APIKeyHint: importedHint,
				Enabled: true, Priority: 1, Models: model.StringList{},
			},
			APIKeyEnc: importedEnc,
		}},
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	rep := backupImport(t, env, raw)
	if rep.Skipped["渠道"] != 1 {
		t.Errorf("同名渠道应被跳过，实际 skipped=%v", rep.Skipped)
	}

	var models []model.ChannelModel
	if err := env.db.Where("channel_id = ?", local.ID).Find(&models).Error; err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].PublicName != backupTestPrefix+"m1" {
		t.Errorf("同名渠道的白名单被导入改写了: %+v", models)
	}
	var keys []model.ChannelKey
	if err := env.db.Where("channel_id = ?", local.ID).Find(&keys).Error; err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].ID != localKey.ID || keys[0].Name != "local-key" ||
		len(keys[0].Models) != 0 || keys[0].APIKeyEnc != localKey.APIKeyEnc {
		t.Errorf("同名渠道的本地凭据被导入改写了: %+v", keys)
	}
	var chCount int64
	env.db.Model(&model.Channel{}).Where("name = ?", backupTestPrefix+"shared").Count(&chCount)
	if chCount != 1 {
		t.Errorf("同名渠道不应再建第二条，实际 %d", chCount)
	}
}

// 渠道凭据导入校验：模型范围、名称、优先级、密文；不合法的整条跳过并点名。
func TestBackupChannelKeyValidation(t *testing.T) {
	env := newBackupTestEnv(t)
	cleanBackupTestData(env.db)
	t.Cleanup(func() { cleanBackupTestData(env.db) })

	goodPlain1 := "sk-good-one-123456789"
	goodPlain2 := "sk-good-two-123456789"
	goodEnc1, _ := env.cipher.Encrypt(goodPlain1)
	goodEnc2, _ := env.cipher.Encrypt(goodPlain2)
	channelName := backupTestPrefix + "valid-ch"
	modelName := backupTestPrefix + "m1"
	longName := strings.Repeat("k", 65)
	hint := secure.MaskKey(goodPlain1)

	b := backupBundle{
		Version:           2,
		App:               "llm-relay",
		SecretFingerprint: secretFingerprint(env.cfg.Security.Secret),
		Channels: []channelExport{{
			Channel: model.Channel{
				ID: 77, Name: channelName, Protocol: model.ProtocolAnthropic,
				BaseURL: "http://127.0.0.1:1/v1", Currency: model.CurrencyUSD, Enabled: true,
			},
		}},
		Bindings: []model.ChannelModel{
			{ID: 1, ChannelID: 77, PublicName: modelName, UpstreamName: "up", Enabled: true},
		},
		ChannelKeys: []channelKeyExport{
			{ // 合法：指定模型范围（模拟旧备份空协议：导入时应按备份渠道协议固化）
				ChannelKey: model.ChannelKey{Protocol: "", ChannelID: 77, Name: "good", Priority: 1, Enabled: true, Models: model.StringList{modelName}, APIKeyHint: hint},
				APIKeyEnc:  goodEnc1,
			},
			{ // 未知模型
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "bad-model", Enabled: true, Models: model.StringList{"ghost"}},
				APIKeyEnc:  goodEnc1,
			},
			{ // 优先级越界
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "bad-prio", Priority: 10000, Enabled: true},
				APIKeyEnc:  goodEnc1,
			},
			{ // 名称超长
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: longName, Enabled: true},
				APIKeyEnc:  goodEnc1,
			},
			{ // 重名第一条合法，第二条应跳过
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "dup", Enabled: true, Models: model.StringList{}},
				APIKeyEnc:  goodEnc1,
			},
			{
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "dup", Enabled: true, Models: model.StringList{}},
				APIKeyEnc:  goodEnc2,
			},
			{ // 密文不是本机密钥产出的密文（明文/损坏）
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "bad-enc", Enabled: true},
				APIKeyEnc:  "PLAINTEXT-NOT-A-CIPHER",
			},
			{ // 没有密文却带掩码
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "bad-hint", Enabled: true, APIKeyHint: "sk-x...yz"},
			},
			{ // 合法：models: [] 表示全部
				ChannelKey: model.ChannelKey{Protocol: model.ProtocolOpenAIChat, ChannelID: 77, Name: "all", Priority: 9999, Enabled: true, Models: model.StringList{}},
				APIKeyEnc:  goodEnc2,
			},
		},
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	rep := backupImport(t, env, raw)
	if rep.Created["渠道凭据"] != 3 {
		t.Fatalf("应只导入 3 把合法凭据，实际 %v warnings=%v", rep.Created, rep.Warnings)
	}

	var ch model.Channel
	if err := env.db.Where("name = ?", channelName).First(&ch).Error; err != nil {
		t.Fatal(err)
	}
	var keys []model.ChannelKey
	if err := env.db.Where("channel_id = ?", ch.ID).Order("id").Find(&keys).Error; err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 {
		t.Fatalf("库中合法凭据应为 3 把，实际 %d: %+v", len(keys), keys)
	}
	got := map[string]model.ChannelKey{}
	for _, k := range keys {
		got[k.Name] = k
	}
	if len(got["all"].Models) != 0 || got["all"].Priority != 9999 {
		t.Errorf("models:[] 的凭据保存不对: %+v", got["all"])
	}
	var rawModels string
	env.db.Raw("SELECT models FROM channel_keys WHERE channel_id = ? AND name = ?", ch.ID, "all").Scan(&rawModels)
	if strings.TrimSpace(rawModels) != "[]" {
		t.Errorf("models: [] 必须在库里存为 jsonb 数组 []，实际 %q", rawModels)
	}
	if len(got["good"].Models) != 1 || got["good"].Models[0] != modelName {
		t.Errorf("模型范围保存不对: %+v", got["good"])
	}
	if got["good"].Protocol != model.ProtocolAnthropic {
		t.Errorf("旧备份空协议应按备份渠道协议物化为 anthropic-messages，实际 %q", got["good"].Protocol)
	}
	if _, ok := got["dup"]; !ok {
		t.Error("重名凭据应保留第一条")
	}
	if got["dup"].APIKeyEnc != goodEnc1 {
		t.Error("重名凭据应保留第一条（先出现）的密文")
	}

	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"ghost", "优先级", "名称", "重复", "密文", "掩码"} {
		if !strings.Contains(joined, want) {
			t.Errorf("警告应点名被跳过原因 %s，实际 %v", want, rep.Warnings)
		}
	}
}
