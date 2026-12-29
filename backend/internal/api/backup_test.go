package api

import (
	"encoding/json"
	"strings"
	"testing"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

// 这个测试是针对一个真实踩过的坑：
// ChannelKey.APIKeyEnc、APIKey.KeyHash / KeyEnc 都带 json:"-"（避免泄漏给管理接口），
// 直接序列化实体做备份会静默丢掉它们，恢复出来的渠道全都调不通。
// 导出必须走带显式字段的 DTO，这里守住这个行为。
func TestBackupExportKeepsSecrets(t *testing.T) {
	ck := model.ChannelKey{
		Protocol: model.ProtocolOpenAIChat,
		Name:     "主凭据", APIKeyEnc: "CIPHERTEXT-BLOB", APIKeyHint: "sk-ab...yz",
		Enabled: true, Models: model.StringList{},
	}
	k := model.APIKey{Name: "客户端", KeyPrefix: "sk-local-12", KeyHash: "HASH-BLOB", KeyEnc: "KEY-ENC-BLOB", Enabled: true, UpstreamProtocol: model.ProtocolOpenAIResponses}

	raw, err := json.Marshal(struct {
		ChannelKeys []channelKeyExport `json:"channel_keys"`
		APIKeys     []apiKeyExport     `json:"api_keys"`
	}{
		ChannelKeys: []channelKeyExport{{ChannelKey: ck, APIKeyEnc: ck.APIKeyEnc}},
		APIKeys:     []apiKeyExport{{APIKey: k, KeyHash: k.KeyHash, KeyEnc: k.KeyEnc}},
	})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	s := string(raw)

	for _, want := range []string{
		`"api_key_enc":"CIPHERTEXT-BLOB"`,
		`"api_key_hint":"sk-ab...yz"`,
		`"key_hash":"HASH-BLOB"`,
		`"key_enc":"KEY-ENC-BLOB"`,
		`"name":"主凭据"`,
		`"upstream_protocol":"openai-responses"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("备份里缺少 %s\n实际内容: %s", want, s)
		}
	}
}

// 直接序列化实体会丢字段——这正是必须用 DTO 的原因，写成断言避免有人改回去。
func TestRawEntityWouldDropSecrets(t *testing.T) {
	ch := model.Channel{Name: "x", APIKeyEnc: "CIPHERTEXT-BLOB"}
	raw, err := json.Marshal(ch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "CIPHERTEXT-BLOB") {
		t.Fatal("实体的 APIKeyEnc 不应出现在 JSON 里；若此断言失败，说明 DTO 已无必要")
	}
	ck := model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "x", APIKeyEnc: "CIPHERTEXT-BLOB"}
	raw, err = json.Marshal(ck)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "CIPHERTEXT-BLOB") {
		t.Fatal("ChannelKey.APIKeyEnc 不应出现在 JSON 里")
	}
}

// 渠道导入导出统一按 USD（旧备份里的历史币种不再生效）。
// 渠道上的旧密钥列仅供迁移，导出不镜像、导入不落库。
func TestBackupChannelsAlwaysUseUSD(t *testing.T) {
	src := model.Channel{
		Name: "old", BaseURL: "http://x", Currency: model.CurrencyCNY,
		APIKeyEnc: "blob", APIKeyHint: "sk-old...hint",
	}
	ex := channelForExport(src)
	if ex.Currency != model.CurrencyUSD {
		t.Errorf("导出渠道币种应为 USD，实际 %q", ex.Currency)
	}
	if ex.APIKeyEnc != "" || ex.Channel.APIKeyEnc != "" || ex.Channel.APIKeyHint != "" {
		t.Errorf("渠道旧密钥列不应镜像进导出，实际 enc=%q hint=%q",
			ex.APIKeyEnc, ex.Channel.APIKeyHint)
	}
	im := channelForImport(src)
	if im.Currency != model.CurrencyUSD {
		t.Errorf("导入渠道币种应为 USD，实际 %q", im.Currency)
	}
	if im.APIKeyEnc != "" || im.APIKeyHint != "" {
		t.Errorf("渠道旧密钥列不应落库，实际 enc=%q hint=%q", im.APIKeyEnc, im.APIKeyHint)
	}
}

// 老备份兼容：旧价格字段被忽略，白名单的倍率与时段规则必须保留；
// 新备份不再导出任何价格数组。
func TestLegacyBackupIgnoresPricesKeepsMultiplier(t *testing.T) {
	raw := `{
		"version":1, "app":"llm-relay",
		"channels":[{"id":3,"name":"old","base_url":"http://x","currency":"CNY","api_key_enc":"blob"}],
		"channel_models":[{
			"id":9,"channel_id":3,"public_name":"m","upstream_name":"u","enabled":true,
			"multiplier":1.5,"peak_rules":[{"days":[1],"start":"09:00","end":"12:00","multiplier":2}],
			"input_per1_m":"1","output_per1_m":"2","usd_input_per_1m":"3","rmb_input_per_1m":"4"
		}],
		"model_prices":[{"model_name":"m","usd_input_per_1m":"5"}],
		"pricings":[{"model_key":"m","currency":"USD","input_per_1m":"5"}],
		"manual_pricings":[{"model_key":"m","currency":"USD","input_per_1m":"5"}]
	}`
	var b backupBundle
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatalf("老备份应能解析: %v", err)
	}
	if len(b.Channels) != 1 || len(b.Bindings) != 1 {
		t.Fatalf("老备份解析条目数不对: channels=%d bindings=%d", len(b.Channels), len(b.Bindings))
	}
	if got := channelForImport(b.Channels[0].Channel); got.Currency != model.CurrencyUSD {
		t.Errorf("导入老备份渠道应统一 USD，实际 %q", got.Currency)
	}
	if b.Channels[0].APIKeyEnc != "blob" {
		t.Errorf("老备份的密钥密文应保留在导入 DTO 上，实际 %q", b.Channels[0].APIKeyEnc)
	}
	bd := b.Bindings[0]
	if bd.Multiplier != 1.5 || len(bd.PeakRules) != 1 {
		t.Fatalf("老备份应保留倍率与时段规则，实际 multiplier=%v rules=%d", bd.Multiplier, len(bd.PeakRules))
	}
	if err := validateImportedPricing(&bd); err != nil {
		t.Fatalf("老备份白名单校验不应失败: %v", err)
	}
	out, err := json.Marshal(backupBundle{Version: 2, App: "llm-relay"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, bad := range []string{`"model_prices"`, `"pricings"`, `"manual_pricings"`} {
		if strings.Contains(s, bad) {
			t.Errorf("新备份不应导出旧价格字段 %s: %s", bad, s)
		}
	}
	if !strings.Contains(s, `"channel_models"`) {
		t.Errorf("新备份应包含 channel_models（模型列表）: %s", s)
	}
}

// 渠道凭据的导入规整：models: [] = 全部模型；非空必须是渠道白名单里的模型，
// 名称/优先级/密文都要过校验。
func TestNormalizeImportedChannelKey(t *testing.T) {
	allowed := map[string]bool{"m1": true, "m2": true}
	okEnc := func(string) error { return nil }

	k := model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k1", Priority: 9999, Models: model.StringList{}}
	if err := normalizeImportedChannelKey(&k, allowed, okEnc); err != nil {
		t.Fatalf("空 models 应表示全部且合法: %v", err)
	}
	if len(k.Models) != 0 {
		t.Errorf("空 models 应保持为空数组，实际 %v", k.Models)
	}

	k = model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k2", Models: model.StringList{"m2", " m1 ", "m2"}}
	if err := normalizeImportedChannelKey(&k, allowed, okEnc); err != nil {
		t.Fatalf("合法模型范围不应失败: %v", err)
	}
	if len(k.Models) != 2 || k.Models[0] != "m2" || k.Models[1] != "m1" {
		t.Errorf("模型范围应去空白并保序去重，实际 %v", k.Models)
	}

	for _, tc := range []struct {
		name string
		k    model.ChannelKey
	}{
		{"缺失模型范围", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k"}},
		{"空协议", model.ChannelKey{Name: "k", Protocol: "", Models: model.StringList{}}},
		{"非法协议", model.ChannelKey{Name: "k", Protocol: "bogus", Models: model.StringList{}}},
		{"空名称", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "  "}},
		{"名称超长", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: strings.Repeat("名", 65)}},
		{"优先级越界", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k", Priority: 10000}},
		{"优先级负数", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k", Priority: -1}},
		{"未知模型", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k", Models: model.StringList{"m3"}}},
		{"空白模型", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k", Models: model.StringList{" "}}},
		{"空密文带掩码", model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k", APIKeyHint: "sk-x...yz"}},
	} {
		k := tc.k
		if err := normalizeImportedChannelKey(&k, allowed, okEnc); err == nil {
			t.Errorf("%s 应被拒绝，实际通过: %+v", tc.name, k)
		}
	}

	k = model.ChannelKey{Protocol: model.ProtocolOpenAIChat, Name: "k", Priority: 0, APIKeyEnc: "SOME-CIPHER-TEXT"}
	if err := normalizeImportedChannelKey(&k, allowed, func(string) error {
		return testError("坏密文")
	}); err == nil {
		t.Error("密文校验失败应拒绝")
	}
}

func testError(msg string) error {
	return errorString(msg)
}

type errorString string

func (e errorString) Error() string { return string(e) }

// 密文校验：同主密钥时真正解密验证；跨主密钥（备份来自别的 RELAY_SECRET）
// 只做 base64/长度结构校验，不因解不开而丢掉合法密文。
func TestValidateBackupBlob(t *testing.T) {
	oldCipher, err := secure.NewCipher("backup-blob-old-secret-123456")
	if err != nil {
		t.Fatal(err)
	}
	newCipher, err := secure.NewCipher("backup-blob-new-secret-123456")
	if err != nil {
		t.Fatal(err)
	}
	enc, err := oldCipher.Encrypt("sk-secret-plaintext-123456")
	if err != nil {
		t.Fatal(err)
	}

	if err := validateBackupBlob("", newCipher, true); err != nil {
		t.Errorf("空串表示免密/无密码，应合法: %v", err)
	}
	if err := validateBackupBlob(enc, oldCipher, true); err != nil {
		t.Errorf("同密钥的合法密文应通过: %v", err)
	}
	if err := validateBackupBlob(enc, newCipher, true); err == nil {
		t.Error("同密钥模式下解不开的密文应被拒绝")
	}
	if err := validateBackupBlob(enc, nil, false); err != nil {
		t.Errorf("跨密钥结构校验应接受合法密文: %v", err)
	}
	if err := validateBackupBlob("PLAINTEXT-NOT-A-CIPHER", nil, false); err == nil {
		t.Error("明文/损坏值不应通过密文结构校验")
	}
	if err := validateBackupBlob(strings.Repeat("A", 3000), nil, false); err == nil {
		t.Error("超长密文应被拒绝")
	}
}
