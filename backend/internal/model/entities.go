package model

import (
	"time"

	"github.com/shopspring/decimal"
)

// Protocol 常量：渠道支持的出站协议类型。
const (
	ProtocolOpenAIChat      = "openai-chat"
	ProtocolOpenAIResponses = "openai-responses"
	ProtocolAnthropic       = "anthropic-messages"
	ProtocolGemini          = "gemini-generateContent"
	ProtocolEmbeddings      = "openai-embeddings"
	ProtocolCustom          = "custom"
)

// 报文留存策略。
const (
	PayloadStoreAll    = "all"
	PayloadStoreErrors = "errors"
	PayloadStoreNone   = "none"
)

// Channel 上游渠道。旧 APIKeyEnc 仅供迁移，运行时凭据由 ChannelKey 保存。
//
// 两条约定：
//   - 渠道自己声明能跑哪些模型（ChannelModel = 对外名 → 上游名的白名单与映射），
//     不依赖任何「模型目录」表；
//   - 出站上游协议由每把 ChannelKey.Protocol 显式声明（不再由渠道统一指定）。
type Channel struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Name string `gorm:"size:128;not null" json:"name"`

	// Protocol 仅作为旧表与旧备份兼容存储列保留（not null default 'openai-chat'），
	// 不再充当「默认上游协议」参与路由、转发或模型发现；上游协议由每把
	// ChannelKey.Protocol 显式指定，仅在迁移旧空协议凭据时读取它一次性固化。
	Protocol   string `gorm:"size:32;not null;default:openai-chat" json:"protocol"`
	BaseURL    string `gorm:"size:512;not null" json:"base_url"`
	APIKeyEnc  string `gorm:"size:2048" json:"-"`
	APIKeyHint string `gorm:"size:32" json:"api_key_hint"`
	// Currency 仅保留旧库兼容性，实时计价固定为 USD，历史日志按各自快照解释。
	Currency string `gorm:"size:8;not null;default:USD" json:"currency"`
	// ProxyID 指定这个渠道走哪个出站代理（见 model.Proxy）；0 表示直连。
	// 用 0 而不是 NULL：零值就等于默认行为，能少一层判空；带 default 的列在
	// 已有数据上加列也安全（非空且无默认值时 AutoMigrate 会直接失败）
	ProxyID     uint     `gorm:"not null;default:0" json:"proxy_id"`
	Enabled     bool     `gorm:"not null" json:"enabled"`
	MonitorType string   `gorm:"size:32;not null;default:none" json:"monitor_type"`
	Slots       JSONList `gorm:"type:jsonb" json:"available_slots"`
	ExtraConfig JSONMap  `gorm:"type:jsonb" json:"extra_config"`
	// 列名显式写成 custom_map：字段名与 json 名不一致，
	// 不显式声明的话写原生列映射时极易误用 custom_mapping
	CustomMap JSONMap `gorm:"column:custom_map;type:jsonb" json:"custom_mapping"`
	// Icon 是渠道图标：可以是 data URI（从上游抓来的 favicon）、
	// 任意 http(s) 图片地址，或者用户直接写的一两个字符。
	// 用 text 而不是定长：favicon 转成 base64 动辄几 KB，size:512 会在
	// 保存时被数据库直接拒绝（或静默截断成一个坏图片）
	Icon          string     `gorm:"type:text" json:"icon"`
	HealthStatus  string     `gorm:"size:32;not null;default:unknown" json:"health_status"`
	LastError     string     `gorm:"size:1024" json:"last_error"`
	LastCheckedAt *time.Time `json:"last_checked_at"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// ChannelKey 是渠道下的一份上游凭据。Models 为空表示支持该渠道全部模型；
// 非空时仅支持列出的渠道模型对外名。
type ChannelKey struct {
	// Protocol 是这把凭据唯一的上游协议，必填且必须是 ValidChannelKeyProtocol 允许的非空值。
	// 不再有「空串跟随渠道」语义；数据库层由迁移保证 NOT NULL 且无默认值。
	Protocol   string     `gorm:"size:32;not null" json:"protocol"`
	ID         uint       `gorm:"primaryKey" json:"id"`
	ChannelID  uint       `gorm:"index;not null;uniqueIndex:idx_channel_key_name" json:"channel_id"`
	Name       string     `gorm:"size:64;not null;uniqueIndex:idx_channel_key_name" json:"name"`
	APIKeyEnc  string     `gorm:"size:2048" json:"-"`
	APIKeyHint string     `gorm:"size:32" json:"api_key_hint"`
	Enabled    bool       `gorm:"not null" json:"enabled"`
	Priority   int        `gorm:"not null;default:0" json:"priority"`
	Models     StringList `gorm:"type:jsonb" json:"models"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// ChannelModel 是渠道的模型白名单条目，同时承担模型映射：
// 客户端请求 PublicName，转发时替换成 UpstreamName（留空则同名）。
//
// 对外模型目录不再单独维护一张表：/v1/models 与路由都直接看这里的白名单，
// 避免出现「模型建好了但没绑渠道」这种两边对不上的状态。
// channelKeyName 的唯一索引是渠道内唯一，而不是全局唯一。
// GORM 的 uniqueIndex 标签需在两个字段上使用同一个名称。
type ChannelModel struct {
	ID           uint   `gorm:"primaryKey" json:"id"`
	ChannelID    uint   `gorm:"uniqueIndex:idx_channel_model;not null" json:"channel_id"`
	PublicName   string `gorm:"size:128;uniqueIndex:idx_channel_model;not null" json:"public_name"`
	UpstreamName string `gorm:"size:128;not null" json:"upstream_name"`
	// ProxyID 让单个模型走自己的代理，覆盖渠道级的设置；0 = 跟随渠道。
	// 「同一个渠道里，便宜的模型直连、贵的走代理」这种需求靠渠道级代理做不到
	ProxyID uint `gorm:"not null;default:0" json:"proxy_id"`
	// 不带 gorm default：带默认值的字段在值为零（false）时会被 GORM 从 INSERT
	// 里省掉，转而去用列默认值 true —— 「停用」就永远存不进去，界面上点了保存、
	// 库里依然是启用。与渠道的 ProviderID 是同一个坑。
	Enabled bool `gorm:"not null" json:"enabled"`

	// ---- 倍率 ----
	//
	// 单价已于 2026-10-27 迁到模型级（见 ModelPrice）：原来四个价格列挂在这
	// 一行上，理由是「同一个模型名在不同渠道成本不同」，但那让「给某模型定价」
	// 变成「在每条渠道里各填一遍」。现在单价的唯一归属是模型，渠道只保留
	// **倍率** —— 它表达的正是「这条渠道比标价贵/便宜多少」，这才是渠道差异
	// 该用的表达方式。
	//
	// Multiplier 是固定倍率（1 = 原价），0 表示「没配」，由代码归一到 1。
	//
	// 这一列**要**保留 default:0：0 恰好就是想要的语义
	// （引擎只在 multiplier > 0 且 != 1 时才用它）。
	// 反过来，NOT NULL 且无默认会留下一个很难查的坑：每一条原生 INSERT
	// 都必须显式给值，漏写就直接违反约束 —— 实测踩过：级联删除的测试用例
	// 插白名单时没写 multiplier，插入静默失败，最后报出来的却是
	// 「删除前绑定数 期望 1 实际 0」这种指错方向的断言。
	Multiplier float64 `gorm:"column:multiplier;type:numeric(10,4);not null;default:0" json:"multiplier"`
	// PeakRules 是时段倍率规则（命中时段时以它为准，优先于固定倍率）
	PeakRules JSONList `gorm:"type:jsonb" json:"peak_rules"`

	// SupportedEfforts is retained for legacy database and backup compatibility;
	// runtime model capabilities come from the built-in catalog.
	SupportedEfforts StringList `gorm:"type:jsonb" json:"supported_efforts"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Proxy 出站代理。渠道可以指定走某个代理转发（见 Channel.ProxyID）。
//
// 只支持这三种：socks5 / http / https，其中 https 表示「用 TLS 连到代理本身」。
// 之所以不做「代理池 / 自动切换」：那是另一个量级的东西，
// 而这里的实际需求是「某些上游在国内直连不通」。
type Proxy struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Name string `gorm:"size:64;uniqueIndex;not null" json:"name"`
	// Protocol 见 model.ProxyProtocol* 常量
	Protocol string `gorm:"size:16;not null;default:socks5" json:"protocol"`
	Host     string `gorm:"size:255;not null" json:"host"`
	Port     int    `gorm:"not null" json:"port"`
	Username string `gorm:"size:128" json:"username"`
	// PasswordEnc 是 AES-GCM 密文，不随 JSON 输出。
	// 与渠道密钥同一套加密：代理密码同样是凭据，落到备份文件里必须是密文。
	PasswordEnc string `gorm:"size:512" json:"-"`
	// HasPassword 让界面知道「已经配了密码」而不必回传密文（gorm 不存这一列）
	HasPassword bool `gorm:"-" json:"has_password"`
	// 与渠道同一类坑：带 gorm default 标签的布尔字段存不进 false
	Enabled bool `gorm:"not null" json:"enabled"`
	// ForUpdate 勾选「用于自动更新」：版本检测与更新下载走这个代理，
	// 给服务器连不上 GitHub 的部署用。同一时间至多一个代理勾选
	// （互斥由 API 层保证，见 admin_proxies.go），生效还要求代理处于
	// 启用状态 —— 停用即自动回退到设置页手填的代理或直连。
	// 之所以是软引用（不存外键）：更新模块每次重建客户端时现查现用，
	// 删掉勾选的代理不需要任何清理，行为自然回退。
	ForUpdate bool `gorm:"not null" json:"for_update"`
	// 最近一次连通性测试的结果。缓存下来，打开页面就能看到上次的结果，
	// 不必每次进页面都去拨一遍（拨号要花时间，代理不通时更慢）
	LastStatus    string     `gorm:"size:16;not null;default:unknown" json:"last_status"`
	LastLatencyMs int        `gorm:"not null;default:0" json:"last_latency_ms"`
	LastError     string     `gorm:"size:512" json:"last_error"`
	LastTestedAt  *time.Time `json:"last_tested_at"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// 代理协议常量。
const (
	ProxyProtocolSOCKS5 = "socks5"
	ProxyProtocolHTTP   = "http"
	ProxyProtocolHTTPS  = "https"
)

// APIKey 对外下发的调用密钥。鉴权只认哈希，明文另外用主密钥加密存一份。
//
// 为什么不只存哈希：那是最安全的做法，但用户一旦丢了明文就只能重建密钥 ——
// 而「回看一眼自己发出去的密钥」是本地自用工具里最常见的需求，
// 每次都要重建会逼着人把明文记在别处，反而更不安全。
// 与渠道密钥（ChannelKey.APIKeyEnc）用同一套加密与同一条原则：
// 密文不随列表接口下发，只有显式查看时才解密，且带 json:"-" 防止误泄漏。
type APIKey struct {
	ID      uint   `gorm:"primaryKey" json:"id"`
	Name    string `gorm:"size:64;not null" json:"name"`
	KeyHash string `gorm:"size:64;uniqueIndex;not null" json:"-"`
	// KeyEnc 是加密后的密钥明文。老数据没有这一列（升级前创建的密钥），
	// 那种情况下明文确实找不回来了，界面上如实说明而不是显示半截。
	KeyEnc        string     `gorm:"type:text" json:"-"`
	KeyPrefix     string     `gorm:"size:32" json:"key_prefix"`
	Enabled       bool       `gorm:"not null" json:"enabled"`
	AllowedModels StringList `gorm:"type:jsonb" json:"allowed_models"`
	// RateLimitRPM 是该密钥每分钟允许的请求数；0 表示用全局默认值，负值表示不限
	RateLimitRPM int `gorm:"not null;default:0" json:"rate_limit_rpm"`
	// CacheEnabled 是该密钥是否参与响应缓存（2026-11 P3）。缓存**按密钥显式
	// 开启**：temperature>0 的请求命中缓存会拿到与上次相同的答案 —— 这对
	// 编码 agent 的幂等重放是对的，对「每次都要新鲜输出」的场景是错的；
	// 谁该被缓存由密钥的用途决定，不该由网关猜。全局开关
	//（config.Relay.Cache.Enabled）关闭时本字段无效。
	//
	// 不带 gorm default（规则 11 的坑）；列由 migrateLegacySchema 补齐
	//（DEFAULT false = 默认不缓存，保留）。
	CacheEnabled bool `gorm:"not null" json:"cache_enabled"`
	// UpstreamProtocol 限定这把下游调用密钥只能路由到哪类出站协议的上游凭据。
	// 空串 = 不限制（保持跨协议转换与跨协议故障转移能力）；非空时按凭据实际出站
	// 协议（凭据 protocol 非空优先，否则取渠道 protocol）在路由 SQL 层过滤，
	// 首跳、故障重试、冷却接管与 /v1/models 全部只命中该协议，绝不跨协议降级。
	// 可选值见 ValidAPIKeyUpstreamProtocol。
	UpstreamProtocol string `gorm:"size:32;not null;default:''" json:"upstream_protocol"`
	// ModelRoutes 是每个模型的候选渠道优先级：{"模型名": [渠道ID按优先级升序]}。
	//
	// 分组已移除（2026-10-26 破坏性重构）：转发时在「白名单含该模型的启用渠道」
	// 与本表条目的交集内、按列表顺序做故障转移 —— 顺序完全由密钥自己决定，
	// 渠道不再有全局 weight。与 AllowedModels 的约束：
	//   - AllowedModels 非空（创建密钥时强制），且本表的键集合与它一致；
	//   - 列表里的渠道必须存在且白名单里有该模型（api.normalizeKeyRoutes 校验），
	//     之后渠道被删 / 白名单被改导致条目失效时，路由侧静默跳过该条目 ——
	//     剩余条目为空即「无可用渠道」，报错里会点名去密钥页修改。
	// 老库升级由 store 的一次性回填生成（按当时的渠道 weight 顺序）。
	// column:model_channels 必须显式声明：Go 字段名 ModelRoutes 的默认列名是
	// model_routes，而写路径（Updates(map)）与前端契约用的都是 model_channels。
	// 没有这个声明时 AutoMigrate 会把 model_routes 旧列保留/重建，读路径绑到
	// 旧列 → 「界面上怎么保存都是旧顺序」（2026-10-26 实测踩过：GET 回的
	// model_channels 永远是回填时的旧值，psql 直查却是新值）。
	ModelRoutes JSONMap    `gorm:"column:model_channels;type:jsonb" json:"model_channels"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// RequestLog 单次调用明细。金额只做成本感知，不参与任何扣减。
type RequestLog struct {
	ID          uint   `gorm:"primaryKey" json:"id"`
	TraceID     string `gorm:"size:64;index" json:"trace_id"`
	APIKeyID    uint   `gorm:"index" json:"api_key_id"`
	APIKeyName  string `gorm:"size:64" json:"api_key_name"`
	ChannelID   uint   `gorm:"index" json:"channel_id"`
	ChannelName string `gorm:"size:128" json:"channel_name"`
	// ChannelKeyID / ChannelKeyName 是最终承接本次应答（或最后一次有应答失败）
	// 的上游凭据快照。只记渠道 ID 的话，同渠道多把密钥、尤其不同协议的密钥
	// 之间切换时，日志看不出到底用的是哪一把（以前只把失败尝试的密钥写进 RetryTrail）。
	ChannelKeyID   uint   `gorm:"not null" json:"channel_key_id"`
	ChannelKeyName string `gorm:"size:64;not null" json:"channel_key_name"`
	InboundProto   string `gorm:"size:32" json:"inbound_protocol"`
	UpstreamProto  string `gorm:"size:32" json:"upstream_protocol"`
	// ProtocolPassthrough 记录本次应答是否真的绕过了协议转换、按上游原生报文直通。
	// 不能靠 inbound_protocol == upstream_protocol 判断：Responses→Responses 在
	// 引入原生直通前也会先转 Chat 再转回 Responses，协议名相等但内容经过往返有损转换。
	// 不加 gorm default（规则 11）；列由 migrateLegacySchema 以 DEFAULT false 补齐。
	ProtocolPassthrough bool   `gorm:"not null" json:"protocol_passthrough"`
	ModelRequested      string `gorm:"size:128;index" json:"model_requested"`
	ModelUpstream       string `gorm:"size:128" json:"model_upstream"`
	// FallbackMapped 表示这次调用是被渠道的「默认模型映射」接下的：
	// ModelRequested 是客户端请求的名字（没命中任何白名单），
	// ModelUpstream 才是真正发给上游的默认模型名。
	//
	// 这个标记是**唯一的发现途径**：开了兜底之后，客户端把模型名写错
	// 也不再得到 502（会被兜底悄悄接走），只有靠它才能回答
	// 「有多少请求其实没命中白名单」。**刻意不带 gorm default** ——
	// 带默认值的 bool 在零值时会被 GORM 从 INSERT 里整列省掉（见
	// api/channels_test.go 的 TestBooleanFieldsHaveNoGormDefault）。
	FallbackMapped bool `json:"fallback_mapped"`
	// CacheHit 表示这次响应来自缓存而不是上游（2026-11 P3）。命中请求
	// 不打渠道、不消耗上游，token 与金额如实为 0（不是漏抓）—— 这是
	// 「缓存命中」与「上游没计量」两种 0 的区分标志，看板据此剔除它
	// 以免把「0 上游消耗」算进渠道统计。与 FallbackMapped 同款不带 default。
	CacheHit bool `json:"cache_hit"`
	// ThinkingLevel 是入站请求体里思考参数的归一档位
	// （off/minimal/low/medium/high/on/auto，见 relay.ExtractThinkingLevel）。
	// 空串 = 请求没带思考参数 —— 不是「关」，是「没说」，前端据此显示 —。
	ThinkingLevel string `gorm:"size:16" json:"thinking_level"`
	// UsageKind 是这次调用的计量口径（2026-11 P1 引入，随图像/音频端点上线路）：
	//   空串        按 token 计（对话类端点，绝大多数日志都是这种）；
	//   image      按张计（文生图，费用 = 张数 × PerImage）；
	//   audio      按秒计（语音转写，费用 = 秒数 × PerSecond）；
	//   tts        按字符计（文本转语音，费用 = 字符数 × PerCharacter）。
	//
	// 与 PricingSnapshot 里的 billing_kind 是同一件事：快照里那份管
	// 「这笔账当时怎么算的」（历史不可漂移），这一列管「列表按什么口径筛」。
	// 空串语义与 ThinkingLevel 相同：NULL（老行）与空串一视同仁。
	UsageKind  string `gorm:"size:16" json:"usage_kind"`
	IsStream   bool   `json:"stream"`
	StatusCode int    `json:"status_code"`
	Error      string `gorm:"size:1024" json:"error"`
	RetryCount int    `json:"retry_count"`

	PromptTokens        int  `json:"prompt_tokens"`
	CompletionTokens    int  `json:"completion_tokens"`
	TotalTokens         int  `json:"total_tokens"`
	CachedTokens        int  `json:"cached_tokens"`
	CacheCreationTokens int  `json:"cache_creation_tokens"`
	ReasoningTokens     int  `json:"reasoning_tokens"`
	UsageEstimated      bool `json:"usage_estimated"`

	EstimatedCost decimal.Decimal `gorm:"type:numeric(18,8);default:0" json:"estimated_cost"`
	// CostCurrency 是这笔账的币种：取下发请求时那条渠道的 Currency，随日志
	// 一起快照下来。**不能靠 join channels 现查** —— 渠道换个币种，历史账目
	// 就被整体改写了（与 PricingSnapshot 是同一个道理）。
	// default:USD 同上：加列之前的历史行都是按美元口径算出来的。
	CostCurrency    string  `gorm:"size:8;not null;default:USD" json:"cost_currency"`
	PricingSnapshot JSONMap `gorm:"type:jsonb" json:"pricing_snapshot"`

	FirstByteMs int `json:"first_byte_ms"`
	TotalMs     int `json:"total_ms"`
	// BodyReads / LastByteMs 是流式读循环里的交付观测（2026-09-30 立），
	// 用来回答「首字之后那段窗口到底是不是生成时段」：
	//
	//   BodyReads = 1  → 上游把整段正文一次发出（响应头与正文同时到），
	//                    首字之后量到的只是尾包传输，速度算不出来；
	//   BodyReads >= 2 → 正文确实是分多次交付的，LastByteMs − FirstByteMs
	//                    就是正文真正用了多久送达，可以当生成时段用。
	//
	// 基准与 FirstByteMs 相同（本次上游尝试的 StartedAt），三者相减才有意义；
	// 拿 TotalMs 去减会把排队与重试退避算进生成时段（TotalMs 从处理器入口起算）。
	// 加列之前的历史行两列都是 0（前端按「没有观测」退回旧口径，见 speed.ts）。
	BodyReads  int `json:"body_reads"`
	LastByteMs int `json:"last_byte_ms"`

	UpstreamMs int `json:"upstream_ms"`
	// 发起这次调用的客户端：ClientID 是识别出的稳定标识（claude-code /
	// cursor / curl / …，见 relay.ExtractClient 的规则表），ClientName 是
	// 识别当时的显示名（"Claude Code"）。
	//
	// 两个都存，各司其职：ClientName 是识别规则在那一刻的快照 —— 规则表会
	// 随新客户端出现而持续演进，将来前端把某个客户端改名/换图标，不该改写
	// 历史行「当时它自称什么」这个事实（与 CostCurrency、PricingSnapshot 同一
	// 个道理）；ClientID 则是给图标映射与将来的机器筛选用的稳定键 ——
	// Cline 曾经叫 Claude Dev、Roo Code 曾经叫 Roo Cline，显示名漂过，id 没漂。
	//
	// 加列之前的历史行两列都是空串（AutoMigrate 加的可空列），前端按
	// 「当时没记」显示 —，与 client_ip 同一种空值语义。
	ClientID   string `gorm:"size:64" json:"client_id"`
	ClientName string `gorm:"size:64" json:"client_name"`
	// ClientUA 是入站 User-Agent 原文，**列表不展示、只在详情抽屉可见**：
	// 它长且噪声大（含括号、分号、版本号），但它是「规则为什么没认出这个
	// 客户端」的唯一证据 —— 探出一个新客户端后照着它补规则表。
	//
	// 1024 与 Error 列同尺寸，截断发生在**存**这一步（出口统一走
	// relay.ExtractClient 的 TruncateRunes）—— 库里留完整原文：被砍掉的
	// 恰恰可能是版本号或尾部括号里的工具名，那正是识别最需要的那段。
	ClientUA  string    `gorm:"size:1024" json:"client_ua"`
	ClientIP  string    `gorm:"size:64" json:"client_ip"`
	CreatedAt time.Time `gorm:"index:idx_log_created,priority:1" json:"created_at"`
	// RetryTrail 是故障转移链路的逐次尝试摘要（渠道/状态码/错误/用量），
	// 与 PricingSnapshot 同理存快照。失败尝试的 token 上游可能照收
	// （context-length-exceeded 的 400 就是典型），详情里看得见，
	// 账面对不上上游账单时才有线索。没有失败尝试时为空。
	RetryTrail JSONMap `gorm:"type:jsonb" json:"retry_trail"`
}

// RequestPayload 请求/响应原始报文，按策略留存。
type RequestPayload struct {
	ID              uint      `gorm:"primaryKey" json:"id"`
	LogID           uint      `gorm:"uniqueIndex;not null" json:"log_id"`
	RequestBody     string    `gorm:"type:text" json:"request_body"`
	ResponseBody    string    `gorm:"type:text" json:"response_body"`
	RequestHeaders  JSONMap   `gorm:"type:jsonb" json:"request_headers"`
	ResponseHeaders JSONMap   `gorm:"type:jsonb" json:"response_headers"`
	CreatedAt       time.Time `json:"created_at"`
}

// Setting 键值型系统设置。
type Setting struct {
	Key       string    `gorm:"primaryKey;size:64" json:"key"`
	Value     JSONMap   `gorm:"type:jsonb" json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ClientAlias 客户端显示映射（用户可管理的「对照表」）。
//
// 日志里的客户端显示名与图标按「用户映射 > 内置 CLIENT_META > 落库快照」
// 的优先级解析：这张表是最上层，让用户把自建工具（如 deepseek-harness）
// 映射成顺眼的名字（DSH）与图标，也能改写内置客户端的叫法。
//
// Key 的派生口径（relay.ClientKey 是唯一权威实现，回填 SQL 与前端
// clientDisplay.ts 各复刻一份并注释互指）：client_id 非空取 id，否则取
// 观测到的 client_name token —— 未识别的客户端只有 token 这一个身份。
//
// 行的来源有二：日志落库时自动登记（Name/Icon 空 = 待设置，等用户来配），
// 与启动时从 request_logs 回填的一次性 DISTINCT。Name 清空即回到待设置。
// 映射是「当前显示」：它改不了也不该改 client_name 快照（那是「当时它
// 自称什么」的事实），与 PricingSnapshot 的快照哲学同一条。
type ClientAlias struct {
	ID uint `gorm:"primaryKey" json:"id"`
	// Key 是解析时的查找键（见上），全局唯一
	Key string `gorm:"size:64;uniqueIndex" json:"key"`
	// Name 映射后的显示名；空 = 待设置（显示层回落到内置/快照）
	Name string `gorm:"size:64" json:"name"`
	// Icon 与渠道图标同一套口径：data URI / http(s) 地址 / 一两个字符，
	// 或内置图标文件名（前端 client-icons/ 目录下的 .svg）；空 = 待设置。
	//
	// http(s) 地址只在「抓取失败、按原样存下」时才会留在库里 ——
	// 保存接口会先把它抓成 data URI（见 api.cacheClientIcon），
	// 因为存地址等于每次打开日志页都要去请求一次那个外链。
	Icon      string    `gorm:"type:text" json:"icon"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ModelPrice 模型级定价（2026-10-27 从 ChannelModel 迁出）。
//
// 为什么从「渠道 × 模型」改成模型级：原设计把单价挂在白名单行上，理由是
// 同一个模型名在不同渠道成本不同（官网直连 vs 中转站）。实际使用中这条
// 理由让「我想给 gpt-5 定个价」变成「我得在每条渠道里各填一遍」，而站主
// 关心的是「这个模型卖多少钱」，渠道差异用**倍率**表达就够了 —— 倍率留在
// 渠道上（ChannelModel.Multiplier），单价收到这里。
//
// 运行时计价已改为读取随版本发布的内置 USD 目录；下方 USD/RMB 字段仅为旧数据库、
// 备份和历史兼容保留，不再参与实时取价，也不由管理台维护。
type ModelPrice struct {
	ID uint `gorm:"primaryKey" json:"id"`
	// ModelName 是**对外的模型名**（ChannelModel.PublicName），全局唯一。
	// 只对 PublicName 定价、不对 UpstreamName：用户看到与计费的都是前者。
	ModelName string `gorm:"column:model_name;size:128;unique;not null" json:"model_name"`

	// ---- 美元单价（每 100 万 token）----
	// 四种单价对应现有计费口径：输入 / 输出 / 缓存读 / 缓存写。
	// 0 表示这一档没配（与「配成 0 元」在账面上等价，都是 0 元）。
	USDInputPer1M      decimal.Decimal `gorm:"column:usd_input_per1_m;type:numeric(18,8);not null;default:0" json:"usd_input_per_1m"`
	USDOutputPer1M     decimal.Decimal `gorm:"column:usd_output_per1_m;type:numeric(18,8);not null;default:0" json:"usd_output_per_1m"`
	USDCacheReadPer1M  decimal.Decimal `gorm:"column:usd_cache_read_per1_m;type:numeric(18,8);not null;default:0" json:"usd_cache_read_per_1m"`
	USDCacheWritePer1M decimal.Decimal `gorm:"column:usd_cache_write_per1_m;type:numeric(18,8);not null;default:0" json:"usd_cache_write_per_1m"`

	// ---- 人民币单价（每 100 万 token）----
	RMBInputPer1M      decimal.Decimal `gorm:"column:rmb_input_per1_m;type:numeric(18,8);not null;default:0" json:"rmb_input_per_1m"`
	RMBOutputPer1M     decimal.Decimal `gorm:"column:rmb_output_per1_m;type:numeric(18,8);not null;default:0" json:"rmb_output_per_1m"`
	RMBCacheReadPer1M  decimal.Decimal `gorm:"column:rmb_cache_read_per1_m;type:numeric(18,8);not null;default:0" json:"rmb_cache_read_per_1m"`
	RMBCacheWritePer1M decimal.Decimal `gorm:"column:rmb_cache_write_per1_m;type:numeric(18,8);not null;default:0" json:"rmb_cache_write_per_1m"`

	// ---- 非 token 维度单价（每单位，不是每百万）----
	//
	// 三个维度对应三类非对话端点（2026-11 P1 引入）：
	//   PerImage     文生图，每张（dall-e-3 标准档 0.04 美元/张）
	//   PerSecond    语音转写，每秒音频（whisper 0.0001 美元/秒）
	//   PerCharacter 文本转语音，每字符（tts-1 0.000015 美元/字符）
	//
	// 单位刻意沿用参考价库的原始口径（每单位），与上面四档的「每百万」不同：
	// 「每百万张」和「每百万秒」都是没人能直觉换算的口径，参考价填充时还得
	// 自作主张乘 1e6，填错了账面直接错一个数量级且无人报警。
	//
	// 0 表示这一维没配；带 default:0 是安全的（0 恰好是想要的语义，与
	// Multiplier 同一条注释的道理），AutoMigrate 可以直接给已有数据的表
	// 加 NOT NULL DEFAULT 0 的列。
	USDPerImage     decimal.Decimal `gorm:"column:usd_per_image;type:numeric(18,8);not null;default:0" json:"usd_per_image"`
	USDPerSecond    decimal.Decimal `gorm:"column:usd_per_second;type:numeric(18,8);not null;default:0" json:"usd_per_second"`
	USDPerCharacter decimal.Decimal `gorm:"column:usd_per_character;type:numeric(18,8);not null;default:0" json:"usd_per_character"`
	RMBPerImage     decimal.Decimal `gorm:"column:rmb_per_image;type:numeric(18,8);not null;default:0" json:"rmb_per_image"`
	RMBPerSecond    decimal.Decimal `gorm:"column:rmb_per_second;type:numeric(18,8);not null;default:0" json:"rmb_per_second"`
	RMBPerCharacter decimal.Decimal `gorm:"column:rmb_per_character;type:numeric(18,8);not null;default:0" json:"rmb_per_character"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// USDPrice / RMBPrice 按币种取一组单价。
//
// 计价引擎用这一个入口而不是自己 switch：币种判断只允许一处实现
// （与 NormalizeCurrency 同一条规矩），否则加第三个币种时漏改一处的
// 表现是「该币种的渠道全部按美元记账」—— 账面上看不出异常。
type PriceSet struct {
	InputPer1M      decimal.Decimal
	OutputPer1M     decimal.Decimal
	CacheReadPer1M  decimal.Decimal
	CacheWritePer1M decimal.Decimal
	// 非 token 维度（每单位）：与四档 token 价同一语义，0 = 该维没配。
	// 计价引擎按端点种类取对应维度（对话端点只用 token 四档，
	// 图像端点只用 PerImage，见 pricing.Price 的 Cost* 系列）。
	PerImage     decimal.Decimal
	PerSecond    decimal.Decimal
	PerCharacter decimal.Decimal
}

// PriceFor 返回指定币种的一组单价。
//
// 未识别 / 空币种回落到美元：这是**记账口径**而不是「猜一个」——
// 能走到这里的币种都先经过 NormalizeCurrency（见 pricing.Engine），
// 真出现未知值时按美元记至少与历史一致，不会把人民币数字标成第三种货币。
func (m ModelPrice) PriceFor(currency string) PriceSet {
	if c, ok := NormalizeCurrency(currency); ok && c == CurrencyCNY {
		return PriceSet{
			InputPer1M:      m.RMBInputPer1M,
			OutputPer1M:     m.RMBOutputPer1M,
			CacheReadPer1M:  m.RMBCacheReadPer1M,
			CacheWritePer1M: m.RMBCacheWritePer1M,
			PerImage:        m.RMBPerImage,
			PerSecond:       m.RMBPerSecond,
			PerCharacter:    m.RMBPerCharacter,
		}
	}
	return PriceSet{
		InputPer1M:      m.USDInputPer1M,
		OutputPer1M:     m.USDOutputPer1M,
		CacheReadPer1M:  m.USDCacheReadPer1M,
		CacheWritePer1M: m.USDCacheWritePer1M,
		PerImage:        m.USDPerImage,
		PerSecond:       m.USDPerSecond,
		PerCharacter:    m.USDPerCharacter,
	}
}

// IsZero 报告这一币种的全部档位（token 四档 + 三个非 token 维度）是否
// 全为 0（= 该币种没配价）。只配了图像价（token 四档全 0）的模型在这里
// 是「有价」—— 图像端点靠它计费，不能因为对话端点用不上就当漏配。
func (p PriceSet) IsZero() bool {
	return p.InputPer1M.IsZero() && p.OutputPer1M.IsZero() &&
		p.CacheReadPer1M.IsZero() && p.CacheWritePer1M.IsZero() &&
		p.PerImage.IsZero() && p.PerSecond.IsZero() && p.PerCharacter.IsZero()
}
