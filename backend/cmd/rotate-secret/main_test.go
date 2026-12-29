package main

import (
	"os"
	"testing"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
	"llm-relay/internal/store"
)

// 轮换必须是原子的：只要有一把凭据的旧密文解不开，就一条都不写；
// 全部可轮换时在同一事务里写全部新密文。半截轮换会让新旧主密钥都解不开。
func TestRotateSecretAtomicity(t *testing.T) {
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
	const prefix = "rot-it-"
	cleanup := func() {
		db.Exec(`DELETE FROM channel_keys WHERE channel_id IN (SELECT id FROM channels WHERE name LIKE ?)`, prefix+"%")
		db.Exec(`DELETE FROM channels WHERE name LIKE ?`, prefix+"%")
	}
	cleanup()
	t.Cleanup(cleanup)

	oldCipher, err := secure.NewCipher("rot-it-old-secret-123456789")
	if err != nil {
		t.Fatal(err)
	}
	newCipher, err := secure.NewCipher("rot-it-new-secret-123456789")
	if err != nil {
		t.Fatal(err)
	}
	otherCipher, err := secure.NewCipher("rot-it-other-secret-123456789")
	if err != nil {
		t.Fatal(err)
	}

	ch := model.Channel{
		Name: prefix + "ch", Protocol: model.ProtocolOpenAIChat,
		BaseURL: "http://127.0.0.1:1/v1", Enabled: true,
	}
	if err := db.Create(&ch).Error; err != nil {
		t.Fatalf("建渠道失败: %v", err)
	}
	enc1, _ := oldCipher.Encrypt("sk-rot-one-123456789")
	enc2, _ := oldCipher.Encrypt("sk-rot-two-123456789")
	badEnc, _ := otherCipher.Encrypt("sk-rot-bad-123456789")
	keys := []model.ChannelKey{
		{ChannelID: ch.ID, Name: "k1", Protocol: model.ProtocolOpenAIChat, APIKeyEnc: enc1, Enabled: true},
		{ChannelID: ch.ID, Name: "k2", Protocol: model.ProtocolOpenAIChat, APIKeyEnc: enc2, Enabled: true},
		{ChannelID: ch.ID, Name: "bad", Protocol: model.ProtocolOpenAIChat, APIKeyEnc: badEnc, Enabled: true},
	}
	for i := range keys {
		if err := db.Create(&keys[i]).Error; err != nil {
			t.Fatalf("建凭据失败: %v", err)
		}
	}
	var loaded []model.ChannelKey
	if err := db.Where("channel_id = ?", ch.ID).Order("id").Find(&loaded).Error; err != nil {
		t.Fatal(err)
	}

	rotated, _, failures, err := migrateChannelKeySecrets(db, loaded, oldCipher, newCipher, false)
	if err != nil {
		t.Fatalf("存在失败项时不应返回事务错误，实际 %v", err)
	}
	if len(failures) != 1 || rotated != 0 {
		t.Fatalf("有一条坏密文时应整体拒绝: rotated=%d failures=%v", rotated, failures)
	}
	var after []model.ChannelKey
	if err := db.Where("channel_id = ?", ch.ID).Order("id").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	for i := range after {
		if after[i].APIKeyEnc != loaded[i].APIKeyEnc {
			t.Errorf("失败时不得写入任何凭据，%s 被改动了", after[i].Name)
		}
	}

	// 去掉坏凭据：dry-run 不写，正式运行一次全写且全部用新密钥可解
	good := loaded[:2]
	rotated, _, failures, err = migrateChannelKeySecrets(db, good, oldCipher, newCipher, true)
	if err != nil || len(failures) != 0 || rotated != 2 {
		t.Fatalf("dry-run 结果不对: rotated=%d failures=%v err=%v", rotated, failures, err)
	}
	if err := db.Where("channel_id = ?", ch.ID).Order("id").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	if after[0].APIKeyEnc != enc1 || after[1].APIKeyEnc != enc2 {
		t.Error("dry-run 不应写入数据库")
	}

	rotated, _, failures, err = migrateChannelKeySecrets(db, good, oldCipher, newCipher, false)
	if err != nil || len(failures) != 0 || rotated != 2 {
		t.Fatalf("正式轮换结果不对: rotated=%d failures=%v err=%v", rotated, failures, err)
	}
	if err := db.Where("channel_id = ?", ch.ID).Order("id").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	wants := []string{"sk-rot-one-123456789", "sk-rot-two-123456789"}
	for i, want := range wants {
		if after[i].APIKeyEnc == enc1 || after[i].APIKeyEnc == enc2 {
			t.Errorf("%s 的密文未更新", after[i].Name)
		}
		plain, err := newCipher.Decrypt(after[i].APIKeyEnc)
		if err != nil || plain != want {
			t.Errorf("%s 用新密钥解不开: %q %v", after[i].Name, plain, err)
		}
		if _, err := oldCipher.Decrypt(after[i].APIKeyEnc); err == nil {
			t.Errorf("%s 用旧密钥仍能解开，轮换不完整", after[i].Name)
		}
	}
}
