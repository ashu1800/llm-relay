package pricing

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/relay"
)

var (
	builtinCatalogOnce sync.Once
	builtinCatalog     *Catalog
	// per1M 是每 100 万 token 的计价单位，价格统一为美元。
	per1M = decimal.NewFromInt(1000000)
)

// Price 是某一时刻对「某渠道的某个模型」生效的单价。
type Price struct {
	// ChannelID + ModelName 是价格的归属：同一个模型名在不同渠道成本不同，
	// 所以计费必须带上渠道，不能只按模型名查
	ChannelID       uint
	ModelName       string
	Currency        string
	InputPer1M      decimal.Decimal
	OutputPer1M     decimal.Decimal
	CacheReadPer1M  decimal.Decimal
	CacheWritePer1M decimal.Decimal
	// 非 token 维度单价（每单位，已乘倍率）：按端点种类取用，
	// 对话端点不碰它们（Cost 系列各自只算自己的维度）。
	PerImage     decimal.Decimal
	PerSecond    decimal.Decimal
	PerCharacter decimal.Decimal
	// Kind 是这次计费的口径（image / audio / tts / 空串=token）。
	// 由调用方按端点种类设置（Resolve 无法从单价推断端点种类 ——
	// 同一个模型可能既配了 token 价又配了图像价）。写进 Snapshot 的
	// billing_kind，事后能看出这笔账按什么口径算的。
	Kind string
	// Multiplier 是最终生效的倍率（时段倍率优先，其次固定倍率，都没有则为 1）
	Multiplier decimal.Decimal
	// Source 说明倍率来自哪里：peak / fixed / none
	Source    string
	PeakLabel string
	// PeakApplied 只表示「时段规则命中」，固定倍率不算峰时
	PeakApplied bool
	Base        model.ChannelModel
	// Priced 表示这次计价真的取到了单价（模型在所属币种下配了价）。
	// false 时金额必然为 0，供界面区分「真实的 0 元」与「漏配价」。
	Priced bool
}

// 计费口径（Price.Kind / RequestLog.UsageKind / 快照 billing_kind 共用词表）。
// 空串与 Token 等价：token 是默认口径，日志里绝大多数行都是它。
const (
	BillingKindToken = "token"
	BillingKindImage = "image"
	BillingKindAudio = "audio"
	BillingKindTTS   = "tts"
)

// 倍率来源，写进定价快照，事后能一眼看出这笔钱是按时段算的还是按固定倍率算的。
const (
	MultiplierSourcePeak  = "peak"
	MultiplierSourceFixed = "fixed"
	MultiplierSourceNone  = "none"
)

// Cost 按归一化后的用量计算预估费用（token 口径，对话类端点用）。
// PromptTokens 是未命中缓存的输入，与 CachedTokens 互不重叠。
func (p Price) Cost(u relay.Usage) decimal.Decimal {
	total := decimal.Zero
	total = total.Add(scale(p.InputPer1M, u.PromptTokens))
	total = total.Add(scale(p.OutputPer1M, u.CompletionTokens))
	total = total.Add(scale(p.CacheReadPer1M, u.CachedTokens))
	// 缓存写单价是**独立配置项**：Anthropic 官方对 cache_creation 收输入价的
	// 1.25 倍（5m 档）/ 2 倍（1h 档），其它上游口径不一，所以不做隐式兜底 ——
	// 未配置时按 0 计（站主拍板：不需要为此提醒）。
	// （漏配的后果是这笔费用被记成 0；宁可显式为 0 也不要悄悄替用户按某个
	// 倍率算 —— 倍率填错比漏配更难发现。）
	total = total.Add(scale(p.CacheWritePer1M, u.CacheCreationTokens))
	return total
}

// CostImages 计算文生图费用：张数 × 每张单价（已含倍率）。
// 上游（OpenAI 图像端点）不回 token 用量，张数是图像端点唯一可靠的计量。
func (p Price) CostImages(n int) decimal.Decimal {
	return mulCount(p.PerImage, n)
}

// CostAudioSeconds 计算语音转写费用：秒数 × 每秒单价（已含倍率）。
// 秒数来自上游 verbose_json 的 duration；没有时长信息时调用方不该走这里
// （费用记 0 并在快照里如实标注），不要拿 0 秒凑数 —— 那和漏配价一样难分辨。
func (p Price) CostAudioSeconds(seconds decimal.Decimal) decimal.Decimal {
	if seconds.Sign() <= 0 || p.PerSecond.IsZero() {
		return decimal.Zero
	}
	return p.PerSecond.Mul(seconds)
}

// CostCharacters 计算 TTS 费用：字符数 × 每字符单价（已含倍率）。
// 字符数取自请求体 input 字段的文本长度 —— TTS 的「输入」就是它，
// 上游按字符计价（tts-1 每字符 0.000015 美元），没有 token 可言。
func (p Price) CostCharacters(n int) decimal.Decimal {
	return mulCount(p.PerCharacter, n)
}

// mulCount 是「单价 × 数量」的公共实现（CostImages / CostCharacters 用）。
// 与 scale 的区别：不走 /1e6 —— 这两个维度的单价本来就是每单位口径。
func mulCount(unitPrice decimal.Decimal, n int) decimal.Decimal {
	if n <= 0 || unitPrice.IsZero() {
		return decimal.Zero
	}
	return unitPrice.Mul(decimal.NewFromInt(int64(n)))
}

// scale 计算 price * tokens / 1e6，先乘后除以保留精度。
func scale(price decimal.Decimal, tokens int) decimal.Decimal {
	if tokens <= 0 || price.IsZero() {
		return decimal.Zero
	}
	return price.Mul(decimal.NewFromInt(int64(tokens))).Div(per1M)
}

// Snapshot 是可写入日志的定价快照，保证历史账目不会因日后改价而漂移。
func (p Price) Snapshot(at time.Time) model.JSONMap {
	kind := p.Kind
	if kind == "" {
		kind = BillingKindToken
	}
	return model.JSONMap{
		// model_key 保留原键名：历史日志的解析与界面展示都按它取值，
		// 换名字只会让新旧日志长得不一样
		"priced":             p.Priced,
		"model_key":          p.ModelName,
		"channel_id":         p.ChannelID,
		"currency":           p.Currency,
		"billing_kind":       kind,
		"input_per_1m":       p.InputPer1M.String(),
		"output_per_1m":      p.OutputPer1M.String(),
		"cache_read_per_1m":  p.CacheReadPer1M.String(),
		"cache_write_per_1m": p.CacheWritePer1M.String(),
		// 非 token 维度的单价也进快照：图像/音频模型的价改了之后，
		// 历史那笔「每张 0.04」不能被改写成新价
		"per_image":         p.PerImage.String(),
		"per_second":        p.PerSecond.String(),
		"per_character":     p.PerCharacter.String(),
		"multiplier":        p.Multiplier.String(),
		"multiplier_source": p.Source,
		"fixed_multiplier":  strconv.FormatFloat(p.Base.Multiplier, 'f', -1, 64),
		"peak_applied":      p.PeakApplied,
		"peak_label":        p.PeakLabel,
		// 带时区偏移的本地时间：时段规则是按本地时间判断的，
		// 只记 UTC 的话事后核对「到底算不算峰时」要自己换算
		"resolved_at": at.Format(time.RFC3339),
	}
}

// Engine 负责把「渠道 + 模型名 + 时刻」解析成单价，基准价来自编译期内嵌目录。
// 渠道只提供模型白名单、倍率与时段规则；不再参与币种选择或价格维护。
type Engine struct {
	db      *gorm.DB
	ttl     time.Duration
	mu      sync.RWMutex
	catalog *Catalog
	// rows 是白名单行：提供倍率、时段规则与「这条模型在该渠道是否启用」。
	rows     map[string]model.ChannelModel
	loadedAt time.Time
	lastErr  error
}

// cacheKey 拼出缓存键。用 NUL 分隔而不是 ":" 或 "-"：
// 模型名里本来就可能有这些字符（claude-3-5-sonnet），拼起来会撞键。
func cacheKey(channelID uint, model string) string {
	return strconv.FormatUint(uint64(channelID), 10) + "\x00" + model
}

// NewEngine 构造计价引擎。
func NewEngine(db *gorm.DB, ttl time.Duration) *Engine {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &Engine{
		db:      db,
		ttl:     ttl,
		catalog: BuiltinCatalog(),
		rows:    map[string]model.ChannelModel{},
	}
}

// Invalidate 在定价被修改或同步后强制刷新缓存。
func (e *Engine) Invalidate() {
	e.mu.Lock()
	e.loadedAt = time.Time{}
	e.mu.Unlock()
}

// CurrencyOf 始终返回 USD。渠道币种只为旧数据兼容保留，不再参与计价。
func (e *Engine) CurrencyOf(_ context.Context, _ uint) string {
	return model.CurrencyUSD
}

// Resolve 解析「某个渠道的某个模型」在 at 时刻的单价。
// 白名单行必须启用；基准价只从内置 USD 目录按精确名或同族日期名匹配，最后乘渠道倍率。
func (e *Engine) Resolve(ctx context.Context, channelID uint, modelName string, at time.Time) (Price, bool) {
	key := strings.TrimSpace(modelName)
	if key == "" || channelID == 0 {
		return Price{}, false
	}
	e.refresh(ctx)

	e.mu.RLock()
	defer e.mu.RUnlock()

	base, ok := e.rows[cacheKey(channelID, key)]
	if !ok {
		return Price{}, false
	}

	entry, priced := e.catalog.MatchForBilling(base.PublicName)
	unit := priceSetFromCatalog(entry)
	// 找到启用的模型行就保留快照；目录缺价与渠道倍率无关，由 Priced 明示。
	// 时段规则优先，其次固定倍率。
	//
	// 这里刻意不把两者相乘：用户的心智是「这个时段按 2 倍算」，
	// 固定倍率是「平时也按 1.5 倍算」，相乘会得到 3 倍，没人预期得到。
	//
	// 也刻意不再把倍率夹到 >= 1：倍率可以是折扣（0.5）。
	// 原来的夹取会让打折规则静默失效 —— 配了没反应比报错更难查。
	mult, label, peakHit := MatchPeak(base.PeakRules, at)
	m, source := 1.0, MultiplierSourceNone
	switch {
	case peakHit:
		m, source = mult, MultiplierSourcePeak
	case base.Multiplier > 0 && base.Multiplier != 1:
		m, source = base.Multiplier, MultiplierSourceFixed
	}
	dec := decimal.NewFromFloat(m)

	return Price{
		ChannelID:       channelID,
		ModelName:       base.PublicName,
		Currency:        model.CurrencyUSD,
		InputPer1M:      unit.InputPer1M.Mul(dec),
		OutputPer1M:     unit.OutputPer1M.Mul(dec),
		CacheReadPer1M:  unit.CacheReadPer1M.Mul(dec),
		CacheWritePer1M: unit.CacheWritePer1M.Mul(dec),
		PerImage:        unit.PerImage.Mul(dec),
		PerSecond:       unit.PerSecond.Mul(dec),
		PerCharacter:    unit.PerCharacter.Mul(dec),
		Multiplier:      dec,
		Source:          source,
		PeakLabel:       label,
		PeakApplied:     source == MultiplierSourcePeak,
		Base:            base,
		// Priced 区分「配了价但算出来 0」与「压根没配价」：
		// 前者是真实的 0 元订单，后者是漏配 —— 界面上要能分别指出。
		Priced: priced && !unit.IsZero(),
	}, true
}

// refresh 在缓存过期时重新载入启用中的白名单条目。价格目录是不可变的内置快照。
func (e *Engine) refresh(ctx context.Context) {
	e.mu.RLock()
	fresh := time.Since(e.loadedAt) < e.ttl && e.loadedAt != (time.Time{})
	e.mu.RUnlock()
	if fresh {
		return
	}

	var rows []model.ChannelModel
	err := e.db.WithContext(ctx).Where("enabled = ?", true).Find(&rows).Error

	e.mu.Lock()
	defer e.mu.Unlock()
	if time.Since(e.loadedAt) < e.ttl && e.loadedAt != (time.Time{}) {
		return
	}
	if err != nil {
		e.lastErr = err
		return
	}
	rowMap := make(map[string]model.ChannelModel, len(rows))
	for _, r := range rows {
		rowMap[cacheKey(r.ChannelID, r.PublicName)] = r
	}
	e.rows = rowMap
	e.loadedAt = time.Now()
	e.lastErr = nil
}

// priceSetFromCatalog 将目录内的美元单价转为精确 decimal 计价值。
func priceSetFromCatalog(e CatalogEntry) model.PriceSet {
	toDecimal := func(v float64) decimal.Decimal {
		if v <= 0 {
			return decimal.Zero
		}
		return decimal.NewFromFloat(v)
	}
	return model.PriceSet{
		InputPer1M: toDecimal(e.InputPer1M), OutputPer1M: toDecimal(e.OutputPer1M),
		CacheReadPer1M: toDecimal(e.CacheReadPer1M), CacheWritePer1M: toDecimal(e.CacheWritePer1M),
		PerImage: toDecimal(e.PerImage), PerSecond: toDecimal(e.PerSecond), PerCharacter: toDecimal(e.PerCharacter),
	}
}

// BuiltinCatalog 返回进程内只读的内置价格目录，首次调用时解析并缓存。
func BuiltinCatalog() *Catalog {
	builtinCatalogOnce.Do(func() {
		var err error
		builtinCatalog, err = ParseLiteLLMRaw(embeddedCatalogRaw)
		if err != nil {
			panic("内置价格目录解析失败: " + err.Error())
		}
	})
	return builtinCatalog
}

// MatchChannel 按渠道白名单对外名查找可信的内置价格。
func (c *Catalog) MatchChannel(row model.ChannelModel) (CatalogHit, bool) {
	entry, ok := c.MatchForBilling(row.PublicName)
	if !ok {
		return CatalogHit{}, false
	}
	return CatalogHit{Key: row.PublicName, Entry: entry, Score: 0}, true
}

// PriceCount 返回包含有效价格的目录条目数。
func (c *Catalog) PriceCount() int {
	n := 0
	for _, entry := range c.Entries {
		if entry.HasPrice() {
			n++
		}
	}
	return n
}

// BuiltinPriceCount 返回带有有效价格的内置目录条目数。
func (e *Engine) BuiltinPriceCount() int { return BuiltinCatalog().PriceCount() }

// HasBuiltinPrice 报告模型名能否安全匹配到内置目录价格。
func (e *Engine) HasBuiltinPrice(name string) bool {
	_, ok := BuiltinCatalog().MatchForBilling(name)
	return ok
}

// BuiltinCatalog 返回不可变内置价格快照，供只读管理接口使用。
func (e *Engine) BuiltinCatalog() *Catalog { return BuiltinCatalog() }

// LastError 返回最近一次加载定价表的错误，供系统页展示。
func (e *Engine) LastError() error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lastErr
}

// FormatCost 统一金额展示精度。
func FormatCost(d decimal.Decimal) string {
	return d.Round(8).String()
}

// 价格的合法性校验在 api.applyPriceFields 里随写入一起做：单价非负
// （parseDecimal 拒绝负数）、倍率区间、时段规则（NormalizeRules）。
// 刻意不在这里再包一层 Validate —— 两份规则迟早会不一致，
// 而漏掉的那一条的表现是「保存成功但规则永不命中」。
