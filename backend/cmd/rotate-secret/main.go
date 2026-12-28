// rotate-secret 把渠道密钥从一个加密主密钥迁移到另一个。
//
// 为什么需要它：渠道里的上游密钥用 RELAY_SECRET 派生出的 AES-GCM 密钥加密存储。
// 直接换掉 RELAY_SECRET 会让所有已存库的密钥解不开，表现为渠道全部认证失败——
// 而密钥原文只在上游方手里，用户未必还留着，等于把已有配置弄丢。
//
// 只处理 channel_keys 表：channels 上的旧密钥列仅供数据库迁移读取，
// 迁移后已经清空，不参与轮换。
//
// 用法：
//
//	RELAY_SECRET=<新密钥> OLD_SECRET=<旧密钥> DB_... go run ./cmd/rotate-secret
//	# 加 -dry-run 只检查不改动
//
// 更推荐把两个密钥都从标准输入喂进来（见 -stdin）：命令行参数与
// 进程环境对同机其他用户是可见的（/proc/<pid>/cmdline、systemd 日志），
// 标准输入不会留下任何可读痕迹。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"llm-relay/internal/config"
	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

func main() {
	oldSecretFlag := flag.String("old-secret", "", "旧的主密钥。建议改用 OLD_SECRET 环境变量或 -stdin，见下")
	dryRun := flag.Bool("dry-run", false, "只检查能否解密，不写回数据库")
	readStdin := flag.Bool("stdin", false, "从标准输入按行读取新旧主密钥（第一行旧、第二行新），最安全的方式")
	flag.Parse()

	// 旧主密钥的取值优先级：标准输入 > 环境变量 > 命令行参数。
	//
	// 命令行参数的可见性比多数人以为的差得多：同一台机器上的任何用户
	// 都能通过 /proc/<pid>/cmdline 或 ps aux 读到别人进程的完整 argv，
	// 而且 shell 历史、systemd journal、CI 日志里也会留一份。
	// 对一个「用来轮换主密钥」的工具来说，把旧密钥暴露在 argv 里
	// 等于让这次轮换白做 —— 旧密钥本来就是因为怀疑泄漏才要换掉。
	//
	// -old-secret 仍然保留：手工排障时最方便，且老文档与脚本还在用。
	var oldSecret, stdinNewSecret string
	if *readStdin {
		// 第一行旧密钥、第二行新密钥。用 ReadString 而不是 Scanner：
		// Scanner 的默认缓冲上限是 64KB，对密钥来说远远够用，
		// 但它会静默截断超长行 —— 宁可在这里显式处理换行。
		r := bufio.NewReader(os.Stdin)
		first, err := r.ReadString('\n')
		if err != nil && first == "" {
			fatal("从标准输入读取旧主密钥失败: %v", err)
		}
		second, err := r.ReadString('\n')
		if err != nil && second == "" {
			fatal("从标准输入读取新主密钥失败: %v", err)
		}
		oldSecret = strings.TrimRight(first, "\r\n")
		stdinNewSecret = strings.TrimRight(second, "\r\n")
	}
	if oldSecret == "" {
		oldSecret = os.Getenv("OLD_SECRET")
	}
	if oldSecret == "" {
		oldSecret = *oldSecretFlag
	}
	if oldSecret == "" {
		fatal("必须指定旧主密钥：推荐管道输入（-stdin），也支持 OLD_SECRET 环境变量或 -old-secret")
	}

	cfg, err := config.Load(os.Getenv("CONFIG_PATH"))
	if err != nil {
		fatal("加载配置失败: %v", err)
	}
	newSecret := cfg.Security.Secret
	if *readStdin && stdinNewSecret != "" {
		// 命令行给的新密钥覆盖配置文件里的：-stdin 模式下配置文件里那个
		// 通常是旧的（.env 还没改），以管道传入的为准
		newSecret = stdinNewSecret
	}
	if newSecret == "" {
		fatal("新主密钥为空，请通过 RELAY_SECRET 环境变量或 -stdin 的第二行指定")
	}
	if newSecret == oldSecret {
		fatal("新旧主密钥相同，无需轮换")
	}

	oldCipher, err := secure.NewCipher(oldSecret)
	if err != nil {
		fatal("旧主密钥不可用: %v", err)
	}
	newCipher, err := secure.NewCipher(newSecret)
	if err != nil {
		fatal("新主密钥不可用: %v", err)
	}

	dsn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		cfg.Database.Host, cfg.Database.Port, cfg.Database.User,
		cfg.Database.Password, cfg.Database.DBName, cfg.Database.SSLMode)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		fatal("连接数据库失败: %v", err)
	}

	var keys []model.ChannelKey
	if err := db.Order("id").Find(&keys).Error; err != nil {
		fatal("读取渠道凭据失败: %v", err)
	}

	rotated, emptyCount, failures, err := migrateChannelKeySecrets(db, keys, oldCipher, newCipher, *dryRun)
	for _, msg := range failures {
		fmt.Println(msg)
	}
	if err != nil {
		fatal("轮换写入失败（事务已回滚，未改动任何凭据）: %v", err)
	}
	if len(failures) > 0 {
		fmt.Printf("共 %d 条凭据无法轮换；为保证原子性未写入任何改动\n", len(failures))
		os.Exit(1)
	}
	if *dryRun {
		fmt.Printf("可迁移 %d 条渠道凭据，未设置 %d 条（dry-run，未写入任何改动）\n", rotated, emptyCount)
		return
	}
	fmt.Printf("已迁移 %d 条渠道凭据，未设置 %d 条\n", rotated, emptyCount)
}

// migrateChannelKeySecrets 规划并原子地轮换渠道凭据密文。
//
// 先对全部凭据完成「旧密钥解密 → 新密钥重加密 → 再解回校验」，任何一条
// 失败就整体放弃、一条都不写；全部通过后把更新放进同一个数据库事务。
// 不这样做的话，中途失败会留下「一部分旧密文、一部分新密文」的半截库：
// 换回旧密钥解不开已轮换的，用新密钥解不开还没轮换的，两条路都走不通。
func migrateChannelKeySecrets(db *gorm.DB, keys []model.ChannelKey,
	oldCipher, newCipher *secure.Cipher, dryRun bool) (rotated int, empty int, failures []string, err error) {
	type update struct {
		id  uint
		enc string
	}
	updates := make([]update, 0, len(keys))
	for _, key := range keys {
		if key.APIKeyEnc == "" {
			empty++
			continue
		}
		plain, derr := oldCipher.Decrypt(key.APIKeyEnc)
		if derr != nil {
			failures = append(failures, fmt.Sprintf("  [失败] 渠道凭据 #%d 旧主密钥解不开: %v", key.ID, derr))
			continue
		}
		reEnc, eerr := newCipher.Encrypt(plain)
		if eerr != nil {
			failures = append(failures, fmt.Sprintf("  [失败] 渠道凭据 #%d 重新加密失败: %v", key.ID, eerr))
			continue
		}
		if back, berr := newCipher.Decrypt(reEnc); berr != nil || back != plain {
			failures = append(failures, fmt.Sprintf("  [失败] 渠道凭据 #%d 回读校验不一致，已跳过", key.ID))
			continue
		}
		updates = append(updates, update{id: key.ID, enc: reEnc})
	}
	if len(failures) > 0 {
		// 有任何一条失败都不写：先在内存里把全部产物准备好，保证全有或全无。
		return 0, empty, failures, nil
	}
	if dryRun || len(updates) == 0 {
		return len(updates), empty, nil, nil
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		for _, u := range updates {
			if err := tx.Model(&model.ChannelKey{}).Where("id = ?", u.id).
				Update("api_key_enc", u.enc).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, empty, nil, err
	}
	return len(updates), empty, nil, nil
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[错误] "+format+"\n", args...)
	os.Exit(1)
}
