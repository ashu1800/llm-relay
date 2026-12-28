package relay

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

// Candidate 是一个可用于本次请求的渠道。
type Candidate struct {
	Channel        model.Channel
	Binding        model.ChannelModel
	ChannelKeyID   uint
	ChannelKeyName string
	// ChannelKeyProtocol 是该凭据自己声明的出站协议；空串表示跟随渠道协议。
	// 真正转发与日志一律走 UpstreamProtocol()，不能在别处直接读 Channel.Protocol。
	ChannelKeyProtocol string
	APIKeyPlain        string
	// Available 表示当前时刻是否在渠道的可用时段内。
	Available bool
	// Saturated 表示该渠道的在途请求已达自身上限。它只是被排到后面，
	// 不出局——全部渠道都饱和时仍然要能发出去。
	Saturated bool
	// Fallback 表示这条候选是靠渠道的「默认模型映射」接下的：
	// 客户端请求的模型名没有精确命中该渠道的白名单，于是改用渠道配置的
	// 默认模型。这类候选永远排在精确命中之后（见 sortCandidates）。
	//
	// 注意 Binding 已被改写成默认模型那一行：PublicName 是计费键
	// （计价引擎按白名单行的对外名查价），UpstreamName 是真正发给上游的名字。
	Fallback bool
	// keyOrder 是这条候选在密钥路由列表里的下标（越小越优先）。
	// 不在列表里的候选取一个排它之后的大值（见 sortOrderOf）。
	keyOrder int
}

// EgressProxyID 统一使用渠道级代理；模型条目不再单独指定代理。
func (c Candidate) EgressProxyID() uint { return c.Channel.ProxyID }

// UpstreamProtocol 返回这把凭据实际出站使用的协议：凭据级协议非空时覆盖
// 渠道协议，空串跟随渠道。转换、鉴权头、响应转换与日志口径统一走这里
// （判据只有 model.EffectiveChannelProtocol 一处）。
func (c Candidate) UpstreamProtocol() string {
	return model.EffectiveChannelProtocol(c.Channel.Protocol, c.ChannelKeyProtocol)
}

// Router 负责按密钥的模型渠道路由挑选候选渠道，并给出故障转移顺序。
type Router struct {
	db     *gorm.DB
	cipher *secure.Cipher
	// logger 用于记录「渠道密钥解不开被剔除」这类需要人看见的异常
	logger *slog.Logger

	// state 为运行期渠道状态，可为空（未接入时限流能力自动关闭）
	state *ChannelState
}

// SetChannelState 注入渠道运行期状态，用于冷却过滤与并发饱和判定。
func (r *Router) SetChannelState(st *ChannelState) { r.state = st }

// SetLogger 覆盖默认日志器，传 nil 不生效。
func (r *Router) SetLogger(l *slog.Logger) {
	if l != nil {
		r.logger = l
	}
}

// NewRouter 构造路由器。logger 默认 slog.Default()，main 里可换成全局那一份。
func NewRouter(db *gorm.DB, cipher *secure.Cipher) *Router {
	return &Router{db: db, cipher: cipher, logger: slog.Default()}
}

// CandidateQuery 是一次候选渠道查询的条件。
type CandidateQuery struct {
	PublicModel string
	// AllowedChannels 是密钥为该模型配置的候选渠道（有序，越小越优先）。
	// 空表示不按密钥限制（探测、部分测试路径）——候选取全部能跑这个模型的渠道。
	// 非空时只在列表内的渠道中选，且排序以列表顺序为第一优先（见 sortCandidates）。
	AllowedChannels []uint
	// RequireProtocols 限定候选凭据**实际出站协议**（凭据级协议非空时覆盖渠道
	// 协议，空串跟随渠道；图像/音频等直通端点用）：这些端点不做协议转换，
	// Anthropic / Gemini 协议凭据根本无法受理 —— 在 SQL 粗筛层就排除，
	// 而不是靠转发层失败。
	// 空表示不限制（对话端点的行为不变）。
	RequireProtocols []string
	// Exclude 指定已试过的渠道凭据 ID；同一渠道的其他凭据仍可接管。
	Exclude []uint
}

// candidateRow 是一次候选查询取回的一行。
type candidateRow struct {
	model.Channel
	PublicName   string
	UpstreamName string
	BindingID    uint
	KeyID        uint
	KeyName      string
	KeyAPIKeyEnc string
	// KeyProtocol 是凭据自己声明的出站协议（空串跟随渠道）。
	KeyProtocol string
}

// Candidates 只按对外模型名精确匹配。每把启用且覆盖该模型的凭据是一个独立候选。
func (r *Router) Candidates(ctx context.Context, q CandidateQuery) ([]Candidate, error) {
	rows, err := r.queryCandidates(ctx, q)
	if err != nil {
		return nil, err
	}
	cands := r.buildCandidates(rows, q, time.Now())
	sortCandidates(cands, q.AllowedChannels)
	return cands, nil
}

func (r *Router) queryCandidates(ctx context.Context, q CandidateQuery) ([]candidateRow, error) {
	var rows []candidateRow
	query := r.db.WithContext(ctx).
		Table("channels").
		Select("channels.*, channel_models.public_name AS public_name, channel_models.upstream_name AS upstream_name, channel_models.id AS binding_id, channel_keys.id AS key_id, channel_keys.name AS key_name, channel_keys.api_key_enc AS key_api_key_enc, channel_keys.protocol AS key_protocol").
		Joins("JOIN channel_models ON channel_models.channel_id = channels.id AND channel_models.enabled = true").
		Joins(model.ChannelKeyJoin).
		Where("channels.enabled = true AND channel_models.public_name = ?", q.PublicModel).
		Order("channels.id ASC, channel_keys.priority ASC, channel_keys.id ASC")

	// 密钥路由：只在该密钥为这个模型指定的渠道中选。
	// 空切片与 nil 都表示不限制 —— 不带密钥上下文的调用方不该被影响。
	if len(q.AllowedChannels) > 0 {
		query = query.Where("channels.id IN ?", q.AllowedChannels)
	}
	// 直通端点的协议限定（见 RequireProtocols 注释）。判据是**凭据实际出站
	// 协议**（凭据协议为空时跟随渠道协议，见 model.ChannelKeyProtocolSQL），
	// 不是只按 channels.protocol —— 同渠道里一把凭据改成 OpenAI 协议时，
	// 它也应当能承接直通请求。放进 SQL 而不是 buildCandidates 的内存过滤：
	// 这属于「凭据根本不能受理」的硬条件，与启用状态同级 —— 粗筛掉的凭据
	// 不进 candidateRow，也不会出现在「无可用渠道」的可用性统计里迷惑人。
	if len(q.RequireProtocols) > 0 {
		query = query.Where(model.ChannelKeyProtocolSQL+" IN ?", q.RequireProtocols)
	}
	if err := query.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("查询候选渠道失败: %w", err)
	}
	return rows, nil
}

func (r *Router) buildCandidates(rows []candidateRow, q CandidateQuery, now time.Time) []Candidate {
	excluded := make(map[uint]bool, len(q.Exclude))
	for _, id := range q.Exclude {
		excluded[id] = true
	}

	cands := make([]Candidate, 0, len(rows))
	for _, rw := range rows {
		if rw.KeyID != 0 {
			if excluded[rw.KeyID] {
				continue
			}
		} else if excluded[rw.ID] {
			continue
		}
		if r.state != nil && rw.KeyID != 0 {
			if _, cooling := r.state.InKeyCooldown(rw.KeyID, now); cooling {
				continue
			}
		}
		if r.state != nil {
			if _, cooling := r.state.InCooldown(rw.ID, now); cooling {
				continue
			}
		}
		binding := model.ChannelModel{ID: rw.BindingID, ChannelID: rw.ID, PublicName: rw.PublicName, UpstreamName: rw.UpstreamName, Enabled: true}
		// 凭据协议必须合法（空串 = 跟随渠道）。手工改库或损坏数据里的未知
		// 协议不能静默落到默认 OpenAI 转换上 —— 那会把请求发到上游不认识的
		// 形状，排障方向完全跑偏。与坏密文凭据一样剔出本轮并留日志。
		if rw.KeyProtocol != "" && !model.ValidChannelKeyProtocol(rw.KeyProtocol) {
			if r.logger != nil {
				r.logger.Warn("渠道凭据协议非法，已从候选中剔除",
					"channel_id", rw.ID, "channel", rw.Name,
					"key_id", rw.KeyID, "key_name", rw.KeyName, "protocol", rw.KeyProtocol)
			}
			continue
		}
		maxConc := ChannelMaxConcurrency(rw.ExtraConfig)
		c := Candidate{
			Channel: rw.Channel, Binding: binding, ChannelKeyID: rw.KeyID, ChannelKeyName: rw.KeyName,
			ChannelKeyProtocol: rw.KeyProtocol,
			Available:          SlotAvailable(rw.Slots, now),
			Saturated:          maxConc > 0 && r.state.Inflight(rw.ID) >= maxConc,
		}
		plain := ""
		if rw.KeyAPIKeyEnc != "" {
			if r.cipher == nil {
				if r.logger != nil {
					r.logger.Warn("渠道密钥解密器未就绪，已从候选中剔除",
						"channel_id", rw.ID, "channel", rw.Name, "key_id", rw.KeyID, "key_name", rw.KeyName)
				}
				continue
			}
			var err error
			plain, err = r.cipher.Decrypt(rw.KeyAPIKeyEnc)
			if err != nil {
				// 密文解不开（换过主密钥、数据损坏）还放行的话，请求会带着空密钥
				// 发给上游、以 401 收场 —— 用户会去查上游，而问题其实在本地。
				// 剔出本轮候选并留下日志；APIKeyEnc 为空的免密凭据不受影响。
				if r.logger != nil {
					r.logger.Warn("渠道密钥解密失败，已从候选中剔除",
						"channel_id", rw.ID, "channel", rw.Name,
						"key_id", rw.KeyID, "key_name", rw.KeyName, "err", err)
				}
				continue
			}
		}
		c.APIKeyPlain = plain
		cands = append(cands, c)
	}
	return cands
}

// sortOrderOf 返回 id 在 order（密钥路由列表）里的下标；不在列表里时返回
// len(order) —— 排在所有已配置条目之后。抽成纯函数便于单测。
func sortOrderOf(order []uint, id uint) int {
	for i, v := range order {
		if v == id {
			return i
		}
	}
	return len(order)
}

// filterTried 在已排序的候选里跳过本次已试过的与刚进入冷却的渠道，保持相对顺序。
//
// 重试轮内用（候选查询已挪到循环外，见 Relay）：tried 随每次失败增长；
// 冷却状态可能被**其它并发请求**触发的熔断实时改变，所以每轮都要重新
// 查一遍 InCooldown —— 这也是轮内过滤仍能尊重新冷却的原因。
func (r *Router) filterTried(cands []Candidate, tried []uint) []Candidate {
	skip := make(map[uint]bool, len(tried))
	for _, id := range tried {
		skip[id] = true
	}
	now := time.Now()
	out := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		if c.ChannelKeyID != 0 {
			if skip[c.ChannelKeyID] {
				continue
			}
		} else if skip[c.Channel.ID] {
			continue
		}
		if r.state != nil {
			// 轮内也要复查凭据冷却：候选查询在循环外只做了一次，并发请求
			// 或上一轮失败可能已经把某把凭据打进冷却（同渠道其它凭据仍可继续）。
			if c.ChannelKeyID != 0 {
				if _, cooling := r.state.InKeyCooldown(c.ChannelKeyID, now); cooling {
					continue
				}
			}
			if _, cooling := r.state.InCooldown(c.Channel.ID, now); cooling {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// sortCandidates 依据密钥的路由顺序重排候选，第一个即首选渠道。
//
// 进到这里时候选已按渠道 id 升序（见 Candidates 的查询）—— 那只是确定性的
// 兜底序，真正的优先级来自密钥的 model_channels 列表。
//
// 排序分两层，顺序是刻意的：
//  1. 先按可用性分区（可用时段内且未达并发上限的优先）—— 一条到点才可用的
//     渠道，不该因为列表序号靠后就被一条当前不可用的渠道挡在前面；
//  2. 同一可用档内按密钥列表顺序稳定排列（sortOrderOf，未列入的垫底）。
//
// 同一渠道内保留 SQL 返回的凭据优先级与 ID 顺序。
func sortCandidates(cands []Candidate, keyOrder []uint) {
	for i := range cands {
		cands[i].keyOrder = sortOrderOf(keyOrder, cands[i].Channel.ID)
	}
	sortByAvailabilityAndKeyOrder(cands)
}

// sortByAvailabilityAndKeyOrder 可用时段内且未达并发上限的渠道优先；
// 同档之内按密钥路由顺序（keyOrder，已在 sortCandidates 里算好）升序。
//
// 判定抽成纯函数方便单测：它决定「用户配的顺序」与「当下可用性」谁先谁后 ——
// 答案是可用性先分区、顺序在同区内生效。
func sortByAvailabilityAndKeyOrder(cands []Candidate) {
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].Available != cands[j].Available {
			return cands[i].Available
		}
		if cands[i].Saturated != cands[j].Saturated {
			return !cands[i].Saturated
		}
		return cands[i].keyOrder < cands[j].keyOrder
	})
}

// SlotAvailable 判断当前时刻是否落在渠道声明的可用时段内。
// slots 为空表示全天可用。时段支持跨午夜（结束时间早于开始时间）。
// 时刻按服务器本地时区判断（与定价时段规则同一口径）。
func SlotAvailable(slots model.JSONList, now time.Time) bool {
	if len(slots) == 0 {
		return true
	}
	weekday := int(now.Weekday()) // 0=周日
	if weekday == 0 {
		weekday = 7 // 归一化成 1..7，与 ISO 一致
	}
	cur := now.Format("15:04")

	for _, s := range slots {
		days := toIntSlice(s["days"])
		if len(days) > 0 && !containsInt(days, weekday) {
			continue
		}
		start, _ := s["start"].(string)
		end, _ := s["end"].(string)
		start = strings.TrimSpace(start)
		end = strings.TrimSpace(end)
		if start == "" || end == "" {
			continue
		}
		if start <= end {
			if cur >= start && cur <= end {
				return true
			}
		} else { // 跨午夜
			if cur >= start || cur <= end {
				return true
			}
		}
	}
	return false
}

func toIntSlice(v any) []int {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	result := make([]int, 0, len(list))
	for _, item := range list {
		if f, ok := item.(float64); ok {
			result = append(result, int(f))
		}
	}
	return result
}

func containsInt(list []int, target int) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}
