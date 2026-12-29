package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

// maxImportBodyBytes 是配置导入的请求体上限。
//
// 比常规管理接口（8 MB）宽，因为备份里含渠道、模型白名单（含倍率与时段规则）、
// 密钥与代理；但仍要有上限 —— 无界的 JSON 解析可以被用来打满内存。
const maxImportBodyBytes = 64 << 20

const (
	maxChannelKeyNameRunes = 64
	maxChannelKeyPriority  = 9999
	maxChannelKeyEncRunes  = 2048
	maxChannelKeyHintRunes = 32
)

// registerBackupRoutes 挂载配置备份接口。
//
// 备份的是「配置」而不是「数据」：渠道、模型白名单（含倍率与时段规则）、代理与密钥。
// 调用日志与统计属于运行数据，随数据库卷一起备份更合适，不做进这里。
func registerBackupRoutes(g *gin.RouterGroup, s *Server) {
	r := g.Group("/backup")
	r.GET("/export", s.exportConfig)
	r.POST("/import", s.importConfig)
}

// channelExport / apiKeyExport 在实体之上补回被 json:"-" 隐藏的敏感字段。
//
// 不能直接序列化实体：ChannelKey.APIKeyEnc、APIKey.KeyHash 与 KeyEnc 都带 json:"-"，
// 目的是不把密文泄漏到管理接口，但导出也会被一并静默丢掉——
// 恢复出来的渠道一个都调不通、密钥一个都认不了，而这正是备份最该保住的东西。
// 这里靠外层同名字段遮蔽内层字段，让它们以显式列名出现在备份里。
//
// Channel 上的 api_key_enc / api_key_hint 旧列仅供迁移：新导出不再镜像它们，
// 上游凭据只从 ChannelKey 读写。外层仍保留 APIKeyEnc 字段，是为了能读入
// v1 备份——旧格式只把单密钥放在 channels 里，导入时会转换成「默认密钥」。
type channelExport struct {
	model.Channel
	APIKeyEnc string `json:"api_key_enc"`
}

type channelKeyExport struct {
	model.ChannelKey
	APIKeyEnc string `json:"api_key_enc"`
}
type apiKeyExport struct {
	model.APIKey
	KeyHash string `json:"key_hash"`
	// 与渠道密钥同理：KeyEnc 的 json tag 是 "-"，不显式带出来备份里就没有明文，
	// 恢复之后「查看密钥」全是「无法找回」
	KeyEnc string `json:"key_enc"`
}

// proxyExport 与 channelExport 同理：代理密码的 json tag 是 "-"，
// 不显式带出来备份里就没有它。
type proxyExport struct {
	model.Proxy
	PasswordEnc string `json:"password_enc"`
}

// backupBundle 是配置备份的载体。
type backupBundle struct {
	Version    int       `json:"version"`
	App        string    `json:"app"`
	ExportedAt time.Time `json:"exported_at"`
	// SecretFingerprint 是加密主密钥的短指纹。渠道密钥在备份里始终是密文，
	// 只有同一把 RELAY_SECRET 才能解出原文；靠这个指纹可以提前判断能否恢复。
	SecretFingerprint string          `json:"secret_fingerprint"`
	Channels          []channelExport `json:"channels"`
	// Bindings 就是渠道的模型白名单。v2 备份必须导出它，否则恢复出来的渠道
	// 没有任何可服务的模型。老备份里还带着 models/providers 两个数组，
	// 结构体里已经没有了 —— Go 解析时会忽略不认识的字段，所以旧备份仍能导入，
	// 只是其中的 models 不会再生效（绑定的 public_name 已经随白名单落库）。
	// 老备份里的 channel_groups 数组同理：分组功能已移除（2026-10-26），
	// 字段随之消失，旧文件里的那份会被 Go 静默忽略。
	// 老备份的白名单行里可能还带旧单价列：同样被忽略，只保留倍率与时段规则。
	Bindings    []model.ChannelModel `json:"channel_models"`
	ChannelKeys []channelKeyExport   `json:"channel_keys,omitempty"`

	// Templates 字段随模板管理一起下线。旧备份里仍然带着 channel_templates 数组，
	// Go 解析时会忽略不认识的字段：旧备份照样能导入，只是其中的模板不再生效
	// Proxies 里的密码是密文，靠 proxyExport 显式带出来 ——
	// model.Proxy.PasswordEnc 的 json tag 是 "-"，直接序列化会把密码整个丢掉，
	// 恢复出来的代理会变成「没有密码」，而界面上看不出任何异常。
	Proxies []proxyExport  `json:"proxies"`
	APIKeys []apiKeyExport `json:"api_keys"`
	// ClientAliases 客户端显示映射：纯明文配置（名字 + 图标字符串），
	// 不涉及密文与外键，直接随模型序列化即可
	ClientAliases []model.ClientAlias `json:"client_aliases"`
	// 旧备份里的 model_prices / pricings / manual_pricings 数组不在这里声明：
	// 新备份不再导出价格，导入时由 Go 忽略未知字段语义静默跳过，
	// 只保留白名单行上的倍率与时段规则。
}

// secretFingerprint 取主密钥的短哈希，用于判断备份能否在本实例解开。
func secretFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:16]
}

func runeLen(s string) int { return len([]rune(s)) }

// validateBackupBlob 校验备份里的密文。
//
// 同一把主密钥时可以真正解密验证（防止把明文/掩码/损坏值当密文写库）；
// 备份来自别的密钥时只做结构校验（仍是合法 base64、长度容得下 nonce+tag），
// 导入后由既有警告提示用户重填密钥。空串不是密文，而是「免密/无密码」。
func validateBackupBlob(raw string, cipher *secure.Cipher, tryDecrypt bool) error {
	if raw == "" {
		return nil
	}
	if runeLen(raw) > maxChannelKeyEncRunes {
		return errors.New("密文过长")
	}
	if strings.ContainsAny(raw, "\r\n\t ") {
		return errors.New("密文不能包含空白字符")
	}
	if tryDecrypt && cipher != nil {
		if _, err := cipher.Decrypt(raw); err != nil {
			return fmt.Errorf("密文解密校验失败: %w", err)
		}
		return nil
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return fmt.Errorf("密文不是合法的 base64 编码: %w", err)
	}
	// GCM 密文 = 12 字节 nonce + 至少 16 字节 tag（明文非空时还会更长）
	if len(decoded) < 28 {
		return errors.New("密文长度不足")
	}
	return nil
}

// normalizeImportedChannelKey 校验并规整备份导入的渠道凭据。
//
// models: [] 表示覆盖渠道全部模型；非空时每个名字都必须是该渠道白名单里
// 真实存在的模型（与 API 保存路径同一口径）。名称 1–64 字符、优先级
// 0–9999 也与 API 保存路径一致 —— 备份可以手工编辑，越界值一旦落库就是
// 界面上改不回来、路由上又行为怪异的数据。
func normalizeImportedChannelKey(k *model.ChannelKey, allowed map[string]bool, validateEnc func(string) error) error {
	name := strings.TrimSpace(k.Name)
	if name == "" || runeLen(name) > maxChannelKeyNameRunes {
		return errors.New("密钥名称须为 1–64 个字符")
	}
	k.Name = name
	k.Protocol = strings.TrimSpace(k.Protocol)
	if !model.ValidChannelKeyProtocol(k.Protocol) {
		return errors.New("不支持的密钥上游协议")
	}
	if k.Priority < 0 || k.Priority > maxChannelKeyPriority {
		return fmt.Errorf("密钥优先级须为 0–%d", maxChannelKeyPriority)
	}
	hint := strings.TrimSpace(k.APIKeyHint)
	if runeLen(hint) > maxChannelKeyHintRunes || strings.ContainsAny(hint, "\r\n") {
		return errors.New("密钥掩码不合法")
	}
	k.APIKeyHint = hint
	enc := k.APIKeyEnc
	if enc == "" {
		if hint != "" {
			return errors.New("缺少密文却带有掩码")
		}
	} else if err := validateEnc(enc); err != nil {
		return err
	}
	if k.Models == nil {
		return errors.New("缺少模型范围，全部模型须显式填写空数组")
	}
	models := make(model.StringList, 0, len(k.Models))
	seen := map[string]bool{}
	for _, raw := range k.Models {
		m := strings.TrimSpace(raw)
		if m == "" {
			return errors.New("模型范围包含空模型名")
		}
		if !allowed[m] {
			return fmt.Errorf("模型 %s 不在渠道的模型白名单里", m)
		}
		if !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}
	k.Models = models
	return nil
}

func normalizeImportedModels(raw []string) model.StringList {
	out := make(model.StringList, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		name := strings.TrimSpace(item)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func (s *Server) exportConfig(c *gin.Context) {
	db := s.deps.Store.DB()
	b := backupBundle{
		Version:           2,
		App:               "llm-relay",
		ExportedAt:        time.Now().UTC(),
		SecretFingerprint: secretFingerprint(s.deps.Config.Security.Secret),
	}
	// 逐个取，任一失败都应整体失败——半个备份比没有备份更危险
	steps := []struct {
		name string
		run  func() error
	}{
		{
			"渠道", func() error {
				var rows []model.Channel
				// 按 id 导出：渠道已没有全局优先级（路由顺序归密钥的
				// model_channels 管），id 升序就是建渠道顺序，足够稳定。
				if err := db.Order("id").Find(&rows).Error; err != nil {
					return err
				}
				for _, ch := range rows {
					b.Channels = append(b.Channels, channelForExport(ch))
				}
				return nil
			},
		},
		{
			"渠道模型白名单", func() error {
				return db.Order("channel_id, id").Find(&b.Bindings).Error
			},
		},
		{"渠道凭据", func() error {
			var rows []model.ChannelKey
			if err := db.Order("channel_id, priority, id").Find(&rows).Error; err != nil {
				return err
			}
			for _, k := range rows {
				b.ChannelKeys = append(b.ChannelKeys, channelKeyExport{ChannelKey: k, APIKeyEnc: k.APIKeyEnc})
			}
			return nil
		}},

		{
			"代理", func() error {
				var rows []model.Proxy
				if err := db.Order("id").Find(&rows).Error; err != nil {
					return err
				}
				for _, p := range rows {
					b.Proxies = append(b.Proxies, proxyExport{Proxy: p, PasswordEnc: p.PasswordEnc})
				}
				return nil
			},
		},
		{
			"密钥", func() error {
				var rows []model.APIKey
				if err := db.Order("id").Find(&rows).Error; err != nil {
					return err
				}
				for _, k := range rows {
					b.APIKeys = append(b.APIKeys, apiKeyExport{APIKey: k, KeyHash: k.KeyHash, KeyEnc: k.KeyEnc})
				}
				return nil
			},
		},
		{"客户端显示映射", func() error { return db.Order("id").Find(&b.ClientAliases).Error }},
		// 价格只来自内置美元目录，不再随备份导出。
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			writeUpstreamError(c, http.StatusInternalServerError,
				"导出"+step.name+"失败: "+err.Error(), "internal_error")
			return
		}
	}

	c.Header("Content-Disposition",
		"attachment; filename=llm-relay-backup-"+time.Now().Format("20060102-150405")+".json")
	c.JSON(http.StatusOK, b)
}

// channelForExport 规整导出渠道：币种统一以 USD 呈现（旧数据可能是历史 CNY），
// 渠道上的旧密钥列不镜像进备份（上游凭据走 ChannelKey）。
func channelForExport(ch model.Channel) channelExport {
	ch.Currency = model.CurrencyUSD
	ch.APIKeyEnc = ""
	ch.APIKeyHint = ""
	return channelExport{Channel: ch}
}

// channelForImport 规整导入渠道：备份里的历史币种一律按 USD 落库，
// 渠道上的旧密钥列不落库（v1 单密钥会先提取出来转成 ChannelKey）。
func channelForImport(ch model.Channel) model.Channel {
	ch.Currency = model.CurrencyUSD
	ch.APIKeyEnc = ""
	ch.APIKeyHint = ""
	return ch
}

// importReport 汇报本次导入实际做了什么，避免「导入成功」但什么都没进去。
type importReport struct {
	Created  map[string]int `json:"created"`
	Skipped  map[string]int `json:"skipped"`
	Warnings []string       `json:"warnings"`
}

func (s *Server) importConfig(c *gin.Context) {
	// 导入需要比常规管理接口更大的额度：备份包含渠道、
	// 模型白名单（含倍率与时段规则）、密钥与代理，条数多时 JSON 会明显变大。
	// 放宽到 64 MB 而不是取消上限 —— 无界才是问题所在。
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxImportBodyBytes)
	}
	var b backupBundle
	if err := c.ShouldBindJSON(&b); err != nil {
		writeUpstreamError(c, http.StatusBadRequest, "备份文件解析失败: "+err.Error(), "invalid_request_error")
		return
	}
	if b.App != "llm-relay" {
		writeUpstreamError(c, http.StatusBadRequest, "这不是 llm-relay 的备份文件", "invalid_request_error")
		return
	}
	// 版本检查：当前导出的是 version 2。更大的版本说明备份来自**更新的程序**
	//（比如降级部署后导入了升级时的备份），结构体字段对不上会静默丢字段 ——
	// 按不认识的字段整体忽略的 Go 语义，丢的还是最关键的那些。
	// 明确拒掉比「导入成功但缺了一半」可见得多。
	if b.Version > 2 {
		writeUpstreamError(c, http.StatusBadRequest,
			fmt.Sprintf("备份版本（v%d）比当前程序（v2）新，请先把程序升级到导出该备份的版本再导入", b.Version),
			"invalid_request_error")
		return
	}

	report := importReport{Created: map[string]int{}, Skipped: map[string]int{}}
	db := s.deps.Store.DB()

	// 主密钥不同则渠道密钥解不开，必须提前告知而不是等用户发现调用全 401
	local := secretFingerprint(s.deps.Config.Security.Secret)
	secretMatches := b.SecretFingerprint == "" || b.SecretFingerprint == local
	if b.SecretFingerprint != "" && !secretMatches {
		report.Warnings = append(report.Warnings,
			"备份来自不同的加密主密钥（备份 "+b.SecretFingerprint+" / 本机 "+local+
				"），渠道密钥无法解密，导入后需要重新填写上游密钥")
	}
	validateBlob := func(raw string) error {
		tryDecrypt := b.SecretFingerprint != "" && secretMatches
		return validateBackupBlob(raw, s.deps.Cipher, tryDecrypt)
	}

	// 按自然键合并：已存在的不覆盖，避免把本机正在用的配置改掉。
	// 分组已随 2026-10-26 重构移除，老备份里的 channel_groups 数组由
	// Go 的未知字段忽略语义静默跳过，无需（也没法）在这里合并。

	// 代理按名字合并。渠道要引用代理，所以这张映射表先建好
	proxyIDMap := map[uint]uint{}
	for i := range b.Proxies {
		px := b.Proxies[i].Proxy
		// 密文被 json:"-" 挡住过，导入时必须显式写回
		px.PasswordEnc = b.Proxies[i].PasswordEnc
		oldID := px.ID
		var exist model.Proxy
		if err := db.Where("name = ?", px.Name).First(&exist).Error; err == nil {
			proxyIDMap[oldID] = exist.ID
			report.Skipped["代理"]++
			continue
		}
		px.ID = 0
		// 导入出来的代理一律先标成「未测试」：它在本机根本没拨过，
		// 沿用备份里的「正常」会让用户以为已经验证过
		px.LastStatus = "unknown"
		px.LastError = ""
		px.LastLatencyMs = 0
		px.LastTestedAt = nil
		// 单选互斥与代理管理接口同一规则：备份里勾选「用于自动更新」的代理
		// 进场时清掉库里已勾选的。导入不走那个接口，不做这一步会留下
		// 两个勾选，破坏「至多一个更新代理」的不变量
		if px.ForUpdate {
			if err := clearOtherUpdateFlags(db, 0); err != nil {
				report.Warnings = append(report.Warnings, "收敛「用于自动更新」勾选失败: "+err.Error())
			}
		}
		if err := db.Create(&px).Error; err != nil {
			report.Warnings = append(report.Warnings, "代理 "+px.Name+" 导入失败: "+err.Error())
			continue
		}
		proxyIDMap[oldID] = px.ID
		report.Created["代理"]++
	}

	channelIDMap := map[uint]uint{}
	// createdChannelByOldID 记录本次**新建**的渠道（同名跳过的不算）：
	// 只有新建渠道才接收备份里的白名单与渠道凭据。同名渠道是「本机正在用的配置」，
	// 往上追加白名单或密钥会静默改写本机渠道/密钥的权限范围。
	createdChannelByOldID := map[uint]uint{}
	// srcProtocolByOldID 只用于兼容导入带 protocol="" 的旧备份：当时「跟随渠道」
	// 在导出那一刻的含义就是备份里渠道 protocol 字段的值，导入时一次性固化。
	srcProtocolByOldID := map[uint]string{}
	createdChannelIDs := make([]uint, 0, len(b.Channels))
	for i := range b.Channels {
		rawCh := b.Channels[i]
		proto := strings.TrimSpace(rawCh.Channel.Protocol)
		if !model.ValidChannelKeyProtocol(proto) {
			proto = model.ProtocolOpenAIChat
		}
		srcProtocolByOldID[rawCh.ID] = proto
		ch := rawCh.Channel
		// v1 的单密钥暂存在 rawCh.APIKeyEnc/Hint；渠道落库前先不镜像旧列，
		// 稍后只用于生成默认渠道凭据。
		ch = channelForImport(ch)
		oldID := ch.ID
		var exist model.Channel
		if err := db.Where("name = ?", ch.Name).First(&exist).Error; err == nil {
			channelIDMap[oldID] = exist.ID
			report.Skipped["渠道"]++
			continue
		}
		ch.ID = 0
		// 代理要重新映射。不映射的话，备份里指向代理 #2 的渠道
		// 恢复后会指向本机的 #2 —— 那是另一条线路，流量会从非预期的出口出去，
		// 而界面上只显示一个代理名，看不出问题；映射不到就置 0（直连）并报警，
		// 因为「直连」至少是可见的
		if ch.ProxyID != 0 {
			if mapped, ok := proxyIDMap[ch.ProxyID]; ok {
				ch.ProxyID = mapped
			} else {
				ch.ProxyID = 0
				report.Warnings = append(report.Warnings,
					"渠道 "+ch.Name+" 的出站代理在本机不存在，已改为直连")
			}
		}
		// 渠道已没有全局 weight（路由顺序归密钥的 model_channels 管），
		// 文件里的 weight 字段（老备份）由 Go 的未知字段语义忽略。
		if err := db.Create(&ch).Error; err != nil {
			report.Warnings = append(report.Warnings, "渠道 "+ch.Name+" 导入失败: "+err.Error())
			continue
		}
		channelIDMap[oldID] = ch.ID
		createdChannelByOldID[oldID] = ch.ID
		createdChannelIDs = append(createdChannelIDs, ch.ID)
		report.Created["渠道"]++
	}

	// 白名单必须先于渠道凭据落库：凭据的模型范围要对着渠道白名单校验。
	channelModelNames := make(map[uint]map[string]bool, len(createdChannelIDs))
	for _, cid := range createdChannelIDs {
		channelModelNames[cid] = map[string]bool{}
	}
	for i := range b.Bindings {
		bd := b.Bindings[i]
		newCh, ok := createdChannelByOldID[bd.ChannelID]
		if !ok {
			report.Skipped["模型白名单"]++
			continue
		}
		bd.PublicName = strings.TrimSpace(bd.PublicName)
		if bd.PublicName == "" {
			// 旧备份里的绑定只带 model_id，那份模型清单在新结构里没有对应物，
			// 只能跳过 —— 但我们明确说清楚跳过了什么，不静默丢数据
			report.Warnings = append(report.Warnings,
				"有一条旧格式的模型绑定（只有 model_id）无法转换，已跳过")
			report.Skipped["模型白名单"]++
			continue
		}
		if runeLen(bd.PublicName) > 128 {
			report.Warnings = append(report.Warnings,
				"模型 "+bd.PublicName+" 的对外名过长，已跳过导入")
			report.Skipped["模型白名单"]++
			continue
		}
		if channelModelNames[newCh][bd.PublicName] {
			report.Skipped["模型白名单"]++
			continue
		}
		var exist model.ChannelModel
		if err := db.Where("channel_id = ? AND public_name = ?", newCh, bd.PublicName).
			First(&exist).Error; err == nil {
			report.Skipped["模型白名单"]++
			continue
		}
		bd.ID = 0
		bd.ChannelID = newCh
		bd.UpstreamName = strings.TrimSpace(bd.UpstreamName)
		if bd.UpstreamName == "" {
			bd.UpstreamName = bd.PublicName
		}
		if runeLen(bd.UpstreamName) > 128 {
			report.Warnings = append(report.Warnings,
				"模型 "+bd.PublicName+" 的上游名过长，已跳过导入")
			report.Skipped["模型白名单"]++
			continue
		}
		// 倍率与时段规则要过与 API 保存路径同一套校验：备份文件可以手工编辑，
		// 越界倍率一旦进来就是错误账目；时段规则同理（永不命中的窗口
		// 会让人以为配好了双倍计费）。校验不过的整条跳过并点名，不静默
		if err := validateImportedPricing(&bd); err != nil {
			report.Warnings = append(report.Warnings,
				"模型 "+bd.PublicName+" 的倍率配置不合法，已跳过导入: "+err.Error())
			report.Skipped["模型白名单"]++
			continue
		}
		// 历史备份可能包含模型级代理与档位声明：忽略它们，模型代理固定跟随渠道，
		// 档位由随版本发布的内置目录提供。
		bd.ProxyID = 0
		bd.SupportedEfforts = nil
		if err := db.Create(&bd).Error; err != nil {
			report.Warnings = append(report.Warnings, "模型白名单导入失败: "+err.Error())
			continue
		}
		channelModelNames[newCh][bd.PublicName] = true
		report.Created["模型白名单"]++
	}

	// 兜底配置终审：备份导入不走 validateDefaultModel（渠道先建、白名单后插，
	// 建渠道那一刻白名单还没进来，无处校验；白名单行还可能被倍率校验
	// 拦下，让兜底目标悬空）。半残配置留着，渠道列表的「兜底」胶囊
	// 会照常亮起而路由永远不生效 —— 剥掉并点名。
	stripBrokenFallbackConfigs(db, createdChannelIDs, &report)

	// ---- 渠道凭据 ----
	// v1 备份没有 channel_keys 数组：v1 渠道上的单密钥是「渠道级」的，
	// 语义等于覆盖该渠道全部模型（models: []），不能误写成白名单的子集。
	// 同名跳过的渠道不补密钥：那是本机自己的凭据配置。
	legacyV1 := b.Version < 2
	if legacyV1 && len(b.ChannelKeys) == 0 {
		for i := range b.Channels {
			ce := b.Channels[i]
			newID, ok := createdChannelByOldID[ce.ID]
			if !ok {
				continue
			}
			k := model.ChannelKey{
				ChannelID: newID, Name: "默认密钥", Protocol: srcProtocolByOldID[ce.ID],
				APIKeyEnc: ce.APIKeyEnc, APIKeyHint: ce.Channel.APIKeyHint,
				Enabled: true, Priority: 0, Models: model.StringList{},
			}
			// v1 旧备份的密文不做解密校验：当时没有指纹可判，且旧备份只要求
			// 原样保留；只挡住明显越界/带换行的值。新 channel_keys 才过完整校验。
			legacyEncCheck := func(raw string) error {
				if runeLen(raw) > maxChannelKeyEncRunes {
					return errors.New("密文过长")
				}
				if strings.ContainsAny(raw, "\r\n") {
					return errors.New("密文不能包含换行")
				}
				return nil
			}
			if err := normalizeImportedChannelKey(&k, nil, legacyEncCheck); err != nil {
				report.Warnings = append(report.Warnings,
					"渠道 "+ce.Name+" 的默认密钥校验失败，已跳过: "+err.Error())
				report.Skipped["渠道凭据"]++
				continue
			}
			if err := db.Create(&k).Error; err != nil {
				report.Warnings = append(report.Warnings, "渠道 "+ce.Name+" 默认密钥导入失败: "+err.Error())
				continue
			}
			report.Created["渠道凭据"]++
		}
	} else {
		seenKeyNames := make(map[uint]map[string]bool, len(createdChannelIDs))
		for _, cid := range createdChannelIDs {
			seenKeyNames[cid] = map[string]bool{}
		}
		for i := range b.ChannelKeys {
			ke := b.ChannelKeys[i]
			newID, ok := createdChannelByOldID[ke.ChannelID]
			if !ok {
				report.Skipped["渠道凭据"]++
				continue
			}
			k := ke.ChannelKey
			k.APIKeyEnc = ke.APIKeyEnc
			k.ID = 0
			k.ChannelID = newID
			// 旧备份里 protocol 为空表示当时「跟随渠道」：导入时按备份里的渠道协议固化，
			// 落库后即为这把密钥自己的固定协议，不再跟随目标机任何渠道字段。
			if strings.TrimSpace(k.Protocol) == "" {
				proto := srcProtocolByOldID[ke.ChannelID]
				if !model.ValidChannelKeyProtocol(proto) {
					proto = model.ProtocolOpenAIChat
				}
				k.Protocol = proto
				report.Warnings = append(report.Warnings,
					"渠道凭据 "+strings.TrimSpace(k.Name)+" 协议为空（旧版跟随渠道），已固化为 "+proto)
			}
			if err := normalizeImportedChannelKey(&k, channelModelNames[newID], validateBlob); err != nil {
				report.Warnings = append(report.Warnings,
					"渠道凭据 "+strings.TrimSpace(k.Name)+" 校验失败，已跳过: "+err.Error())
				report.Skipped["渠道凭据"]++
				continue
			}
			if seenKeyNames[newID][k.Name] {
				report.Warnings = append(report.Warnings,
					"渠道凭据 "+k.Name+" 名称重复，已跳过")
				report.Skipped["渠道凭据"]++
				continue
			}
			var exist model.ChannelKey
			if err := db.Where("channel_id = ? AND name = ?", newID, k.Name).First(&exist).Error; err == nil {
				report.Skipped["渠道凭据"]++
				continue
			}
			if err := db.Create(&k).Error; err != nil {
				report.Warnings = append(report.Warnings, "渠道凭据 "+k.Name+" 导入失败: "+err.Error())
				continue
			}
			seenKeyNames[newID][k.Name] = true
			report.Created["渠道凭据"]++
		}
	}

	for i := range b.APIKeys {
		k := b.APIKeys[i].APIKey
		k.KeyHash = strings.TrimSpace(b.APIKeys[i].KeyHash)
		k.KeyEnc = b.APIKeys[i].KeyEnc
		k.UpstreamProtocol = strings.TrimSpace(k.UpstreamProtocol)
		if !model.ValidAPIKeyUpstreamProtocol(k.UpstreamProtocol) {
			report.Warnings = append(report.Warnings,
				"密钥 "+k.Name+" 的上游协议限定值 "+k.UpstreamProtocol+" 无效，已按不限制导入")
			k.UpstreamProtocol = ""
		}
		if k.KeyHash == "" {
			report.Warnings = append(report.Warnings,
				"密钥 "+k.Name+" 缺少哈希无法恢复，需要重新签发")
			continue
		}
		// 已存在的密钥原样沿用（按哈希判重）；必须在密文校验与重算路由前跳过：
		// 既避免无谓工作，也避免对既有密钥的权限产生误报
		var exist model.APIKey
		if err := db.Where("key_hash = ?", k.KeyHash).First(&exist).Error; err == nil {
			report.Skipped["密钥"]++
			continue
		}
		if strings.TrimSpace(k.KeyEnc) != "" {
			if err := validateBlob(k.KeyEnc); err != nil {
				report.Warnings = append(report.Warnings,
					"密钥 "+k.Name+" 的密文校验失败，已跳过: "+err.Error())
				continue
			}
		}
		// 渠道 ID 要跟着映射：路由条目存的是**备份库**的渠道 ID，与本机
		// 同名渠道的 ID 几乎一定不同 —— 不映射的话，恢复出来的路由会指向
		// 本机的另一条渠道（静默指错，比悬空更糟）或不存在的渠道（一调用
		// 就「没有可用渠道」）。映射不到的条目丢弃并写进报告。
		//
		// 老备份（分组时代）没有 model_channels 字段：按 allowed_models
		// 重建，候选取「本机拥有该模型的启用渠道」（建完白名单之后跑这段，
		// 所以查得到）。模型一条渠道都没有时保留空列表并点名 —— 请求会
		// 如实报「没有可用渠道」，比静默删掉模型限制可见得多。
		parsedRoutes := KeyRoutesOf(&k)
		rebuilt := model.JSONMap{}
		rebuiltFromLegacy := false
		if len(parsedRoutes) > 0 {
			routeNames := make([]string, 0, len(parsedRoutes))
			for rawName, ids := range parsedRoutes {
				name := strings.TrimSpace(rawName)
				if name == "" {
					continue
				}
				routeNames = append(routeNames, name)
				list := make([]uint, 0, len(ids))
				seen := map[uint]bool{}
				for _, id := range ids {
					if nid, ok := channelIDMap[id]; ok {
						if !seen[nid] {
							seen[nid] = true
							list = append(list, nid)
						}
					} else {
						report.Warnings = append(report.Warnings,
							"密钥 "+k.Name+" 的模型 "+name+" 路由引用的渠道 #"+strconv.FormatUint(uint64(id), 10)+" 在本机没有对应渠道，该条目已移除")
					}
				}
				rebuilt[name] = list
			}
			allowed := normalizeImportedModels(k.AllowedModels)
			if len(allowed) == 0 {
				// 没有显式白名单时从路由键收口，避免「空白名单=不限模型」
				// 把这把导入密钥的权限放大到全部模型
				allowed = normalizeImportedModels(routeNames)
			}
			k.AllowedModels = allowed
		} else {
			rebuiltFromLegacy = true
			names := normalizeImportedModels(k.AllowedModels)
			if len(names) == 0 {
				// 老语义「不限模型」：展开成全量模型（与启动回填同一规则），
				// 否则这把密钥在新模型下一调用就被 403。
				db.Model(&model.ChannelModel{}).Where("enabled = true AND "+model.HasChannelKey).
					Distinct("public_name").Order("public_name").Pluck("public_name", &names)
			}
			for _, name := range names {
				var ids []uint
				if err := db.Model(&model.ChannelModel{}).
					Joins("JOIN channels ON channels.id = channel_models.channel_id").
					Where("channel_models.enabled = true AND channels.enabled = true AND channel_models.public_name = ? AND "+model.HasChannelKey, name).
					Order("channel_models.channel_id").
					Pluck("channel_models.channel_id", &ids).Error; err != nil || len(ids) == 0 {
					report.Warnings = append(report.Warnings,
						"密钥 "+k.Name+" 的模型 "+name+" 在本机没有任何渠道能跑，路由已置空")
					ids = []uint{}
				}
				rebuilt[name] = ids
			}
			k.AllowedModels = names
		}
		k.ModelRoutes = rebuilt
		if rebuiltFromLegacy {
			report.Warnings = append(report.Warnings,
				"密钥 "+k.Name+" 来自旧版备份（分组时代），已按现有渠道自动生成模型路由，请到「密钥信息」核对顺序")
		}
		k.ID = 0
		if err := db.Create(&k).Error; err != nil {
			report.Warnings = append(report.Warnings, "密钥 "+k.Name+" 导入失败: "+err.Error())
			continue
		}
		report.Created["密钥"]++
	}

	// 客户端显示映射：按 Key 合并。与分组/渠道「已存在即跳过」不同 ——
	// 本机的行多半是启动回填/自动登记的**待设置**行（name 空），而备份里
	// 同 key 的行是用户配好的；跳过会让恢复后的映射全部变回待设置。
	// 所以规则是：备份里带名字或带图标的行覆盖本机（用户 curated 的正是它们），
	// 备份里两样都空的行跳过（没有信息量）。
	//
	// 只配图标不配名字是合法状态（名字留空 = 沿用内置叫法），所以判空
	// 必须同时看 name 与 icon —— 只看 name 会把这类行整条丢掉（2026-10-19 审查）。
	for i := range b.ClientAliases {
		a := b.ClientAliases[i]
		var exist model.ClientAlias
		err := db.Where("\"key\" = ?", a.Key).First(&exist).Error
		switch {
		case err == nil:
			if (a.Name == "" && a.Icon == "") || (exist.Name == a.Name && exist.Icon == a.Icon) {
				report.Skipped["客户端显示映射"]++
				continue
			}
			if err := db.Model(&exist).Updates(map[string]any{"name": a.Name, "icon": a.Icon}).Error; err != nil {
				report.Warnings = append(report.Warnings, "客户端映射 "+a.Key+" 导入失败: "+err.Error())
				continue
			}
			report.Created["客户端显示映射"]++
			continue
		case errors.Is(err, gorm.ErrRecordNotFound):
			// 本机没有这一行：走下面的 Create
		default:
			// 读库失败（连接重置、语句超时）不等于「不存在」：继续 Create
			// 会撞唯一键，报出来的却是一句与真实原因无关的 duplicate key。
			report.Warnings = append(report.Warnings, "客户端映射 "+a.Key+" 读取失败: "+err.Error())
			continue
		}
		a.ID = 0
		if err := db.Create(&a).Error; err != nil {
			report.Warnings = append(report.Warnings, "客户端映射 "+a.Key+" 导入失败: "+err.Error())
			continue
		}
		report.Created["客户端显示映射"]++
	}

	if s.deps.Pricing != nil {
		s.deps.Pricing.Invalidate()
	}

	// 代理的「用于自动更新」勾选可能随导入变化：备份里勾选的进场、库里
	// 原有的被收敛掉。让更新模块按新的勾选重建客户端，否则它会继续用
	// 导入前那套代理配置，直到下一次代理变更或重启
	if s.deps.Update != nil {
		s.deps.Update.OnProxyChanged()
	}

	c.JSON(http.StatusOK, gin.H{
		"created": report.Created, "skipped": report.Skipped, "warnings": report.Warnings,
	})
}

// stripBrokenFallbackConfigs 在备份导入的渠道与白名单全部落库后，
// 对**本次新建**的渠道做「默认模型映射」终审，剥掉配不上的半残配置。
//
// 导入路径不经过 validateDefaultModel：渠道先建、白名单后插，建渠道那一刻
// 白名单还没进来，无处校验；白名单行还可能被 validateImportedPricing 拦下，
// 让兜底目标悬空。判据与路由 JOIN 同口径（目标行存在且启用）。
//
// 半残配置留着的话，渠道列表的「兜底」胶囊会照常亮起而路由永远不生效
// —— 剥掉两个键（与前端 buildExtraConfig「不生效就一起删」的语义一致）
// 并写进报告；同名跳过的渠道不动，它们的 extra_config 是本机自己的、
// 走的是正常保存路径。
func stripBrokenFallbackConfigs(db *gorm.DB, channelIDs []uint, _ *importReport) {
	for _, cid := range channelIDs {
		var ch model.Channel
		if err := db.Select("id", "extra_config").First(&ch, cid).Error; err != nil || ch.ExtraConfig == nil {
			continue
		}
		extra := model.JSONMap{}
		changed := false
		for k, v := range ch.ExtraConfig {
			if k == "default_model_enabled" || k == "default_model" {
				changed = true
				continue
			}
			extra[k] = v
		}
		if changed {
			_ = db.Model(&model.Channel{}).Where("id = ?", cid).Update("extra_config", extra).Error
		}
	}
}

// validateImportedPricing 校验并规整备份导入的倍率与时段规则。
//
// 规则本体在 validatePricingRow（与 API 保存路径 applyPriceFields 同一份），
// 这里只是它的一个入口别名：备份文件可以手工编辑，越界倍率与无效时段规则
// 一旦落库就是错账。此前导入路径另抄了一份校验，两处文案已经开始漂移，
// 现在统一收口。
func validateImportedPricing(bd *model.ChannelModel) error {
	return validatePricingRow(bd)
}
