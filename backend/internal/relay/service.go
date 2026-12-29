package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/relay/convert"
)

// Options 控制转发行为，避免让 relay 包依赖全局配置。
type Options struct {
	MaxRetries int
	// FirstByteTimeout 只约束「等待上游响应头」这一段；流式正文不受它限制。
	FirstByteTimeout time.Duration
	// UpstreamTimeout 是非流式调用的总时长上限（连接 + 响应头 + 响应体），
	// 防止上游返回响应头之后挂住正文、把请求无限期拖住。0 表示不设上限。
	UpstreamTimeout time.Duration
	// RetrySameUpstreamDelay 是「下一次尝试会打到同一台上游」时的等待时长，
	// 见 backoff.go 的说明。0 表示不等待（本功能引入前的行为）——
	// 用 Options{} 构造的调用方与测试因此完全不受影响。
	RetrySameUpstreamDelay time.Duration
	InjectStreamUsage      bool
}

// 渠道名额等待上限。等不到也照发：并发是软约束，
// 不应该把「上游压力大」直接变成「用户的请求失败」。
const (
	channelSlotWait = 3 * time.Second
	// 上游给了 429 但没带 Retry-After 时的默认退避时长
	defaultRateLimitCooldown = 30 * time.Second
	// 上游 5xx 时的短退避，避免立刻把同一个故障实例再打一遍
	defaultServerErrorCooldown = 5 * time.Second
	// 上游 401/403 的退避：密钥失效或被封不会自愈，冷却期内让后续
	// 请求直接走别的渠道，别每个请求都先撞一遍死渠道。
	defaultAuthErrorCooldown = 30 * time.Second
	// 温和熔断：渠道连续失败达到阈值后自动冷却。
	// 「任何非 2xx 都转移」意味着全挂时每个请求都要把候选链完整撞一遍；
	// 有了这道熔断，第一个请求付学费，后续请求在冷却期内直接绕开。
	failStreakThreshold  = 3
	autoCooldownOnStreak = 60 * time.Second
)

// Service 编排一次中转：选渠道 -> 转发 -> 失败转移。
type Service struct {
	router *Router
	fwd    *Forwarder
	db     *gorm.DB
	opts   Options
	logger *slog.Logger
	state  *ChannelState
	// OnChannelEvent 是渠道健康事件的出口（冷却 / 自动熔断 / 恢复），
	// 由 HTTP 层注入并转发到 live 推送。熔断机制本身早已生效，
	// 但对外一直是黑盒 —— 这里的目的就是把它变成看得见的。
	// 回调在转发路径上同步执行，必须轻（查一次库 + 一次广播），不得阻塞。
	OnChannelEvent func(ChannelEvent)
}

// ChannelEvent 是一次渠道健康状态翻转。
type ChannelEvent struct {
	ChannelID uint
	// Kind：cooldown = 上游信号冷却（429/5xx/401/403，首次进入）；
	// auto_cooldown = 连续失败达阈值的自动熔断；recovered = 恢复健康
	Kind string
	// Reason 是人读得过的原因（上游状态码 / 最近一次错误摘要）
	Reason string
	// Until 是冷却截止时间（cooldown / auto_cooldown 有值）
	Until time.Time
}

// emit 在回调已注入时发一条事件。nil 检查集中在这里，
// 三个触发点都不必再判空。
func (s *Service) emit(e ChannelEvent) {
	if s.OnChannelEvent != nil {
		s.OnChannelEvent(e)
	}
}

// SetChannelState 注入渠道运行期状态，用于并发闸门与冷却。
func (s *Service) SetChannelState(st *ChannelState) { s.state = st }

// Probe 用一条最小请求探一次上游，供管理界面的「测试连通性」使用。
//
// 刻意**不**做重试、不写请求日志、不计费：它回答的是「这条渠道现在通不通」，
// 而不是「这次请求最终会不会成功」。跟着重试会把「上游在限流」
// 这种一眼能看出的状态藏起来，那正是用户点这个按钮时想知道的。
func (s *Service) Probe(ctx context.Context, cand Candidate, body []byte) (*Attempt, error) {
	// 探测报文是站内通用语（Chat）形状（model/messages/…，见 api/admin_channel_probe），
	// 由 convert.UpstreamRequest 按凭据实际出站协议统一改写路径与报文
	// （Anthropic -> /v1/messages，Responses -> /v1/responses，Gemini 把模型名写进路径）。
	// 这里**不要**提前把路径换成目标协议的端点：那样会被 isChatPath 判成非对话请求，
	// 于是报文不再被转换，上游收到一个 Chat 形状的请求，报「input is required」。
	//
	// embeddings 是例外：它的原生端点 /v1/embeddings 本来就不是对话端点，
	// convert.UpstreamRequest 对非对话路径不做转换；而探测入参仍是 Chat 形状
	// （messages），原样发过去只会被上游报「input is required」。所以这里直接把
	// prompt 从 messages 里抽出来改写成 embeddings 的 {"model": …, "input": …}，
	// 并走原生 /v1/embeddings。
	if cand.UpstreamProtocol() == model.ProtocolEmbeddings {
		embBody, err := embeddingsProbeBody(body)
		if err != nil {
			return nil, err
		}
		return s.fwd.Do(ctx, cand, "/v1/embeddings", embBody, http.Header{}, false, false, false)
	}
	return s.fwd.Do(ctx, cand, "/v1/chat/completions", body, http.Header{}, false, false, false)
}

// embeddingsProbeBody 把 Chat 形状的探测报文转成 embeddings 原生态的
// {"model": …, "input": …}：从 messages 的 content（字符串，或多段文本块）里
// 抽出 prompt，按行拼成 input。已带 input 的报文原样保留 input（只保留 model），
// 不把 messages 传给 embeddings 端点。
func embeddingsProbeBody(body []byte) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析 embeddings 探测报文失败: %w", err)
	}
	out := map[string]any{}
	if m, ok := payload["model"].(string); ok && m != "" {
		out["model"] = m
	}
	if input, ok := payload["input"]; ok {
		out["input"] = input
		return json.Marshal(out)
	}
	var parts []string
	if messages, ok := payload["messages"].([]any); ok {
		for _, raw := range messages {
			msg, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch c := msg["content"].(type) {
			case string:
				if c != "" {
					parts = append(parts, c)
				}
			case []any:
				for _, block := range c {
					if bm, ok := block.(map[string]any); ok {
						if t, ok := bm["text"].(string); ok && t != "" {
							parts = append(parts, t)
						}
					} else if s, ok := block.(string); ok && s != "" {
						parts = append(parts, s)
					}
				}
			}
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "")
	}
	out["input"] = strings.Join(parts, "\n")
	return json.Marshal(out)
}

// SetProxyResolver 把「按 id 查代理配置」的能力交给转发器。
func (s *Service) SetProxyResolver(fn ProxyResolver) { s.fwd.SetProxyResolver(fn) }

// InvalidateProxy 让某个代理缓存的客户端失效。代理的地址/端口/密码一改、
// 或被删掉时都要调用，否则旧连接会继续按老配置拨下去。
func (s *Service) InvalidateProxy(id uint) { s.fwd.InvalidateProxy(id) }

// NewService 构造转发服务。
func NewService(db *gorm.DB, router *Router, opts Options, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		router: router,
		fwd:    NewForwarder(opts.FirstByteTimeout, opts.UpstreamTimeout),
		db:     db,
		opts:   opts,
		logger: logger,
	}
}

// RelayRequest 描述一次入站调用。
type RelayRequest struct {
	TraceID      string
	InboundProto string
	UpstreamPath string
	PublicModel  string
	// AllowedChannels 是密钥为该模型配置的候选渠道（有序，越小越优先，
	// 来自 api 层对 model_channels 的解析）。非空时只在这些渠道内选；
	// 空表示不按密钥限制。
	//
	// 曾经还有一个 AllowedGroups 字段（密钥的分组白名单）：分组随
	// 2026-10-26 的破坏性重构一起移除，路由范围改由密钥的每模型渠道路由
	// 决定 —— 那个字段连同它的解析链路一并删掉了。
	AllowedChannels []uint
	// RequireProtocols 限定候选凭据的实际出站协议（直通端点用，见 CandidateQuery）。
	// 凭据级协议非空时覆盖渠道协议，空串跟随渠道。
	RequireProtocols []string
	// Direct 标记这是一次「直通」请求（图像/音频端点，2026-11 P2）：
	// 请求体**不经过** OpenAI Chat 归一化，响应也**不经过**协议转换 ——
	// 原样转发、原样回传。转发层据此跳过 convert.UpstreamRequest /
	// UpstreamResponseBody（见 forward.go Do）。
	Direct bool
	// CacheHit 由 api 层在命中响应缓存时置位（2026-11 P3），随 BuildLog
	// 落进日志行：命中的请求不打上游，token 与金额如实为 0 —— 这列是
	// 「缓存给的 0」与「上游没计量的 0」的唯一区分标志。
	CacheHit bool
	// Body 是归一化后发给上游的载荷；InboundBody 是客户端原始报文。
	// 对话请求在入口通常已归一化成 OpenAI Chat；仅 Responses 入站且允许原生直通的请求
	// 可令 Body 初始为 nil，由 BuildChatBody 在首次需要落到非 Responses 候选时才惰性构造。
	Body        []byte
	InboundBody []byte
	// BuildChatBody 惰性把 InboundBody（原生 Responses 报文）归一化为 OpenAI Chat。
	// 为什么必须惰性：previous_response_id、web_search 等原生参数 Chat 无法表达，
	// 若入口无条件先转 Chat，会让本可原生直通的 Responses 请求被提前 400 拒掉；
	// 若轮到非 Responses 候选时才转、且转不了就返回 ErrRequestUnsupported（400），
	// 既让 Responses 候选能吃满原生能力，又绝不静默丢上下文去兼容 Chat 上游。
	BuildChatBody func() ([]byte, error)
	Headers       http.Header
	APIKeyID      uint
	APIKeyName    string
	ClientIP      string
	// ClientID / ClientName / ClientUA 是发起这次调用的客户端身份
	// （见 ExtractClient 的规则表）。在 handler 层采集、随日志落快照 ——
	// 与 ClientIP 同一族：列表的「客户端」列显示它，空 = 没认出来
	// （极端情况是请求根本没带 UA）。
	ClientID   string
	ClientName string
	ClientUA   string
	Stream     bool
	// ThinkingLevel 是入站请求体里的思考等级（归一档位，见 ExtractThinkingLevel）。
	// 随日志落一份快照：列表的「思考」列显示它；空 = 请求没带思考参数。
	ThinkingLevel string
}

// RelayResult 是编排结果。
type RelayResult struct {
	Attempt   *Attempt
	Candidate Candidate
	Retries   int
	TraceID   string
	StartedAt time.Time
	// Passthrough 表示 res.Attempt 对应的那次尝试是否走了原生协议直通。
	// 与 res.Attempt 成对维护，供 handler 决定直接回写原始报文还是过入站 Translator。
	Passthrough bool
	// Trail 记录每一次失败尝试，便于日志中还原故障转移链路。
	Trail []AttemptTrail

	// releaseSlot 释放本次成功尝试占用的渠道并发名额。
	//
	// 名额必须一直持有到响应体转发结束：流式请求在收到响应头时 fwd.Do 就返回了，
	// 若在那里释放，真正占用上游连接的整段时间里该渠道的 inflight 是 0 ——
	// max_concurrency 形同虚设，Router 的 Saturated 也永远为 false，
	// 「渠道饱和就排到后面」这条策略从不生效。
	releaseSlot func()
}

// ReleaseSlot 释放渠道并发名额。响应体转发结束后必须调用，重复调用无副作用。
func (r *RelayResult) ReleaseSlot() {
	if r == nil || r.releaseSlot == nil {
		return
	}
	// 先清空再调用：重复调用不能把计数减成负数
	fn := r.releaseSlot
	r.releaseSlot = nil
	fn()
}

// AttemptTrail 是单次失败尝试的摘要。
type AttemptTrail struct {
	ChannelID      uint
	ChannelName    string
	ChannelKeyID   uint
	ChannelKeyName string
	// UpstreamProtocol 是这一次失败尝试实际使用的出站协议。同渠道混配
	// Responses / Chat 密钥时，没有这一列就分不清每一跳打的是什么协议。
	UpstreamProtocol string
	StatusCode       int
	Error            string
	// WaitBeforeMs 是「在这一次失败之后、换到下一个渠道之前」等待的毫秒数。
	//
	// 它让「上游以为在攻击他」这件事变得可见：链路里能直接读到
	// 「在渠道 X 上等了 500ms 才换到 Y」，而不是只能翻容器日志。
	// 0 表示没有等待（换到了不同上游，或功能关闭）。
	WaitBeforeMs int
	// Usage 是该次失败尝试的用量（上游在错误体里回报过才有，见
	// forward.go 对 4xx body 的提取）。失败尝试的 token 上游可能照收
	// （context-length-exceeded 的 400 就是典型），不记的话重试密集时
	// 账面与上游账单的偏差会越拉越大。只进日志详情展示，不并入主字段
	// ——「同一请求的 token 变大」是账面语义变化，默认不做。
	Usage *Usage
}

// attemptUsagePtr 把尝试的用量装进 trail（nil 指针 = 上游没回报，前端不展示）。
func attemptUsagePtr(att *Attempt) *Usage {
	if att == nil || !att.HasUsage {
		return nil
	}
	u := att.Usage
	return &u
}

// ErrNoChannel 表示该模型当前没有可用渠道。
var ErrNoChannel = errors.New("没有可用的渠道")

// ErrRequestUnsupported 表示请求本身无法转成目标上游协议（例如发音频给 Anthropic）。
//
// 为什么必须单独一个类型：这是**客户端**的问题，不是渠道的问题。
// 若按普通上游错误处理，会连带走两条错路 ——
// ① 逐个渠道重试一遍（每个都必然同样失败，白白消耗上游配额）；
// ② markChannelFailure 记上一笔失败，健康的渠道被误判成故障，
//
//	重试次数够了还会被冷却摘掉。用户发一次音频，可能把好渠道打进冷却。
//
// 定义在 convert 包（错误由那边产生），这里做个别名让本包调用方少一个 import。
var ErrRequestUnsupported = convert.ErrUnsupportedContent

// noChannelReason 说明为什么没有可用渠道。
//
// 特意把「密钥路由范围」讲清楚：否则从「没有可用的渠道: 模型 xxx」
// 完全看不出是密钥限制导致的，而这种失败往往出现在改完密钥配置之后，
// 排查时最容易怀疑到别处去。
func (req *RelayRequest) noChannelReason() string {
	protoNote := ""
	if len(req.RequireProtocols) == 1 {
		protoNote = fmt.Sprintf("（限定上游协议 %s）", req.RequireProtocols[0])
	}
	if len(req.AllowedChannels) > 0 {
		return fmt.Sprintf("模型 %s 在密钥指定的 %d 条候选渠道内%s没有可用渠道（凭据可能协议不匹配、已停用、模型范围未覆盖或正在冷却，请到「密钥信息」检查该模型的渠道路由与上游协议限定）",
			req.PublicModel, len(req.AllowedChannels), protoNote)
	}
	return fmt.Sprintf("模型 %s %s", req.PublicModel, protoNote) + "当前没有可用渠道"
}

// useNativeResponsesPassthrough 判定某条候选是否能直接承接 Responses 原始报文：
// 入站是 /v1/responses、未走图像/音频直通、且这把凭据的实际出站协议也是 openai-responses。
// 逐候选判定而不是只看入站：未限定协议的调用密钥允许 Responses 凭据失败后切到
// Chat 凭据（此时该跳退回 req.Body 的通用语 Chat 报文），两种候选可在同一候选链里共存。
func useNativeResponsesPassthrough(req *RelayRequest, cand Candidate) bool {
	return req != nil && !req.Direct &&
		req.InboundProto == model.ProtocolOpenAIResponses &&
		convert.IsChatUpstreamPath(req.UpstreamPath) &&
		cand.UpstreamProtocol() == model.ProtocolOpenAIResponses
}

// isProtocolPassthrough 判定响应是否真的按上游原始字节直通给客户端（不经格式转换器）。
// 两类：
//  1. Responses 入站 + Responses 上游（nativePT）：完整走原生直通；
//  2. OpenAI Chat 入站 + openai-chat / custom 上游：上游就是 Chat 形状，
//     convert.UpstreamResponseBody / UpstreamStream 对它们本来就不改写，
//     入站侧 p.translator 也是 NewPassthrough —— 这是货真价实的协议直通。
//
// 其余（尤其 Responses 入站但上游是 Chat/Anthropic 等）都要过入站 Translator，不能标直通。
func isProtocolPassthrough(req *RelayRequest, cand Candidate, nativePT bool) bool {
	if req == nil || req.Direct || !convert.IsChatUpstreamPath(req.UpstreamPath) {
		return false
	}
	if nativePT {
		return true
	}
	up := cand.UpstreamProtocol()
	return req.InboundProto == model.ProtocolOpenAIChat &&
		(up == model.ProtocolOpenAIChat || up == model.ProtocolCustom)
}

// availableModelsHint 在「没有可用渠道」时补一句「这个范围里现在能调什么」。
//
// 白名单化之后，请求失败的绝大多数原因就是「这个模型名没被任何可用渠道的白名单覆盖」。
// 只回一句「没有可用的渠道」，用户对着渠道列表也看不出差在哪；
// 直接把可用模型名列出来，一眼就能发现是名字写错还是渠道没配。
// 只在请求已经失败时查库，正常路径不受影响。
func (s *Service) availableModelsHint(ctx context.Context, req *RelayRequest) string {
	db := s.router.db.WithContext(ctx)
	q := db.Table("channel_models").
		Distinct("channel_models.public_name").
		Joins("JOIN channels ON channels.id = channel_models.channel_id AND channels.enabled = true").
		Joins(model.ChannelKeyJoin).
		Where("channel_models.enabled = true")
	if len(req.AllowedChannels) > 0 {
		q = q.Where("channels.id IN ?", req.AllowedChannels)
	}
	// 诊断提示必须与路由同一套协议过滤：直通端点要求 OpenAI 兼容协议时，
	// 只有 Anthropic 凭据的模型其实「不可用」，不能出现在可用模型列表里。
	if len(req.RequireProtocols) > 0 {
		q = q.Where(model.ChannelKeyProtocolSQL+" IN ?", req.RequireProtocols)
	}

	var names []string
	if err := q.Order("channel_models.public_name").Limit(12).Pluck("channel_models.public_name", &names).Error; err != nil {
		return ""
	}
	coolingTotal, _ := s.coolingCount(req)
	if len(names) == 0 && len(req.RequireProtocols) > 0 {
		// 白名单里明明配了这个模型，只是没有匹配协议（或全部在冷却）的凭据：
		// 不能说成「没有配置模型白名单」，那会把人往错误方向带。
		hint := fmt.Sprintf("；当前范围内没有出站协议符合 %s 的启用凭据可服务该模型（请检查上游密钥的协议、启用状态与模型范围）",
			strings.Join(req.RequireProtocols, "/"))
		if coolingTotal > 0 {
			hint += "。注意：此刻有 " + strconv.Itoa(coolingTotal) + " 条匹配的渠道正在冷却中（退避到期后自动恢复）"
		}
		return hint
	}
	return modelsHintText(names, 0, coolingTotal, 0)
}

// coolingCount 数出「能接这个模型、但此刻正在冷却」的渠道，返回 (总数, 其中兜底渠道数)。
//
// 冷却状态在内存里（ChannelState），**数据库查不到** —— 而上面那段可用模型
// 提示是查库得来的。两者拼在一起就会出现自相矛盾的报错，2026-09-20 实测踩到：
//
//	没有可用的渠道: 模型 deepseek-v4.1-flash … 没有可用渠道；
//	当前范围内可用的模型有 deepseek-v4.1-flash、glm-5.3-flash
//
// 请求的模型名就在「可用」列表里，却说没有渠道。真相是那条渠道连续失败 6 次、
// 正在退避 30 秒 —— 提示里一个字都没提，用户只能对着渠道列表发呆。
//
// **兜底候选也要数进去**：配了默认模型映射的渠道本可以接住这个请求，
// 但它同样被冷却过滤剔除（buildCandidates 对两轮查询共用那段过滤）。
// 不数它的话，用户会以为「兜底没生效」，而真相是「兜底生效了、也被挡住了」——
// 这两件事的排查方向完全不同（查配置 vs 查上游）。
//
// 判据必须与路由一致：同一个 InCooldown、同一份候选范围（启用渠道 + 启用分组 +
// 启用白名单行 + 密钥/分组白名单）。两边各查各的迟早漂移成
// 「提示说没冷却、路由说有」。
func (s *Service) coolingCount(req *RelayRequest) (total, fallback int) {
	if s.state == nil || s.router == nil {
		return 0, 0
	}
	now := time.Now()
	byChannel := map[uint][]uint{}
	for _, p := range s.coveringKeysForModel(req) {
		byChannel[p.ChannelID] = append(byChannel[p.ChannelID], p.KeyID)
	}
	for id, keys := range byChannel {
		if _, cooling := s.state.InCooldown(id, now); cooling {
			total++
			continue
		}
		if len(keys) == 0 {
			continue
		}
		allKeysCooling := true
		for _, kid := range keys {
			if kid == 0 {
				allKeysCooling = false
				break
			}
			if _, cooling := s.state.InKeyCooldown(kid, now); !cooling {
				allKeysCooling = false
				break
			}
		}
		if allKeysCooling {
			total++
		}
	}
	return total, 0
}

// modelKeyPair 是「能服务这个模型的一对 (渠道, 启用凭据)」。
type modelKeyPair struct {
	ChannelID uint
	KeyID     uint
}

// coveringKeysForModel 列出范围内能服务该模型的所有启用凭据。
// 与 Router.queryCandidates 同一套条件（启用渠道 + 启用白名单行 + ChannelKeyJoin
// + 直通端点的协议过滤），诊断与路由必须看到同一批候选凭据。
func (s *Service) coveringKeysForModel(req *RelayRequest) []modelKeyPair {
	if s.router == nil || s.router.db == nil || req == nil {
		return nil
	}
	q := s.router.db.WithContext(context.Background()).
		Table("channel_models").
		Select("channel_models.channel_id AS channel_id, channel_keys.id AS key_id").
		Joins("JOIN channels ON channels.id = channel_models.channel_id AND channels.enabled = true").
		Joins(model.ChannelKeyJoin).
		Where("channel_models.enabled = true").
		Where("channel_models.public_name = ?", req.PublicModel)
	if len(req.AllowedChannels) > 0 {
		q = q.Where("channels.id IN ?", req.AllowedChannels)
	}
	if len(req.RequireProtocols) > 0 {
		q = q.Where(model.ChannelKeyProtocolSQL+" IN ?", req.RequireProtocols)
	}
	var rows []modelKeyPair
	if err := q.Order("channel_models.channel_id, channel_keys.priority, channel_keys.id").Find(&rows).Error; err != nil {
		return nil
	}
	return rows
}

// channelIDsForModel 取「这个模型名在范围内、会被路由考虑到的渠道 ID」。
//
// 注意这里**不能**复用 Router.Candidates：它会把冷却中的渠道直接剔掉，
// 而本函数要回答的恰恰是「剔掉了几个」。
func (s *Service) channelIDsForModel(req *RelayRequest) []uint {
	if s.router == nil || s.router.db == nil || req == nil {
		return nil
	}
	q := s.router.db.WithContext(context.Background()).
		Table("channel_models").
		Distinct("channel_models.channel_id").
		Joins("JOIN channels ON channels.id = channel_models.channel_id AND channels.enabled = true").
		Joins(model.ChannelKeyJoin).
		Where("channel_models.enabled = true").
		Where("channel_models.public_name = ?", req.PublicModel)
	if len(req.AllowedChannels) > 0 {
		q = q.Where("channels.id IN ?", req.AllowedChannels)
	}
	// 协议过滤与路由同一口径（凭据实际出站协议），否则诊断会把一条
	// 「只有 Anthropic 凭据」的渠道算进直通端点的可服务渠道。
	if len(req.RequireProtocols) > 0 {
		q = q.Where(model.ChannelKeyProtocolSQL+" IN ?", req.RequireProtocols)
	}
	var ids []uint
	if err := q.Order("channel_models.channel_id").Pluck("channel_models.channel_id", &ids).Error; err != nil {
		return nil
	}
	return ids
}

// modelsHintText 拼装「没有可用渠道」时的补充说明。
//
// 抽成纯函数是为了能直接断言文案（这个包没有 DB 测试环境）。
//
// 四个数字各自对应一种「看着配好了、实际用不了」的状态，缺一个都会让
// 用户对着渠道列表找不出差在哪：
//   - names 为空          → 压根没配白名单
//   - cooling > 0         → 有渠道、但连续失败后正在退避（内存态，查库查不到）
//   - fallbackCooling > 0 → 其中还有开了默认模型映射的兜底渠道，它也没能顶上
//   - brokenFallback > 0  → 开了默认模型映射但模型名没填 / 不在自己白名单里
func modelsHintText(names []string, brokenFallback, cooling, fallbackCooling int) string {
	var b strings.Builder
	if len(names) == 0 {
		b.WriteString("；当前范围内没有任何渠道配置模型白名单，请到「渠道管理」里给渠道加上模型")
	} else {
		b.WriteString("；当前范围内可用的模型有 " + strings.Join(names, "、"))
	}
	if cooling > 0 {
		// 这一句专门消解那个自相矛盾的提示：上面刚说「可用的模型有 X」，
		// 用户请求的正是 X，却被告知没有渠道 —— 原因是那些渠道在冷却中。
		// 点名它们，并顺带给出下一步（等退避结束，或去渠道页看失败原因）
		b.WriteString("。注意：此刻有 " + strconv.Itoa(cooling) +
			" 条渠道能接这个模型，但它们刚失败过、正在冷却中（退避几十秒后自动恢复；" +
			"若反复出现，去「渠道管理」看该渠道最近的错误）")
		// 兜底渠道也在冷却里，要说清楚 —— 否则配了兜底的人会以为兜底没生效，
		// 而真相是它**生效了但同样被冷却挡住了**（2026-09-20 实测）。
		// 这两件事的排查方向完全不同：前者去查配置，后者去查上游。
		if fallbackCooling > 0 {
			b.WriteString("；其中 " + strconv.Itoa(fallbackCooling) +
				" 条是开了「默认模型映射」的兜底渠道，它们本该接住这个请求，但同样在冷却中")
		}
	}
	if brokenFallback > 0 {
		// 与上面那句并置而不替换：半残渠道可能与正常渠道同时存在，
		// 只报其中一种会让用户以为另一种也没问题
		b.WriteString("。另有 " + strconv.Itoa(brokenFallback) +
			" 条渠道开了「默认模型映射」但不会生效（没填模型名，或填的名字不在它自己的白名单里）")
	}
	return b.String()
}

// Relay 执行转发，按候选顺序做故障转移。
//
// 契约：err 非 nil 时 res 也**必须**非 nil（失败路径统一 return res, err）。
// 调用方拿到错误后第一件事就是读 res.Attempt（按真实状态码回客户端）、
// 最后还要 finalizeLog(res)——返回 (nil, err) 会让这些解引用直接 panic，
// 之前就发生过：handler 的新分支撞上「无可用渠道」的 nil 返回，
// 精心准备的可用模型提示全被一个裸 500 吞掉。
func (s *Service) Relay(ctx context.Context, req *RelayRequest) (*RelayResult, error) {
	started := time.Now()
	res := &RelayResult{TraceID: req.TraceID, StartedAt: started}

	var tried []uint
	var lastErr error
	// lastAttempt / lastCand 暂存「最后一次拿到上游应答的失败尝试」。
	// 候选链全部失败时把它放进结果：调用方能据此把上游真实的状态码与
	// 错误体回给客户端，而不是一律压成 502 —— 比如所有渠道都 401 时，
	// 客户端看到的应该是 401，那才是值得排查的方向。
	var lastAttempt *Attempt
	var lastCand Candidate
	var lastPassthrough bool
	// succeededChannel 记录本次请求最终成功承接的渠道：失败记账在 defer 的
	// 后台 goroutine 里执行，必须知道「这个渠道后来接管成功了」，否则同渠道
	// 先失败的凭据会把已恢复健康的渠道重新标成 degraded。
	var succeededChannel uint

	// prevHop 记录「刚失败的那一次」，供下一轮开始前的退避判定（见 backoff.go）。
	//
	// 不能复用上面的 lastCand：它的语义是「最后一次**拿到上游应答**的失败」，
	// 网络层失败时刻意不更新它（那正是 :449 注释说的用途）。而退避判定需要
	// 的恰恰是包含网络层失败在内的「刚失败的那一次」——混用会让失败响应里的
	// 候选与应答对不上（候选来自刚断连的渠道、应答却是更早那个 429 的）。
	var prevHop retryHop

	// failures 收集本次转发中的渠道失败，函数返回时统一记账。
	// 不在循环里立即记，是为了等「多渠道共识」判定（见 recordFailures）：
	// 单次失败看不出是渠道的问题还是请求的问题，试完才知道。
	var failures []failRecord
	// 失败记账挪到后台 goroutine：这些 UPDATE（每条未豁免失败一次）原先
	// 同步挡在 Relay 返回之前 —— 「撞 3 个渠道后第 4 个成功」的流式请求，
	// 客户端首字节前要多等 3 次 DB 往返。记账不在关键路径上：UPDATE 是
	// 单条原子语句（无读-改-写竞态）、熔断计数自带锁；服务关停时的竞态
	// 最多让 goroutine 里的 UPDATE 报错进日志，无其它副作用。
	defer func() { go s.recordFailuresFor(failures, succeededChannel) }()
	maxAttempts := s.opts.MaxRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	// 候选查询放在重试循环**外**：重试轮内数据库的渠道数据不会变（失败
	// 记账已异步落库，几毫秒的窗口也影响不了本次转发），每次重试重新做
	// 三表 JOIN + 策略查询纯属浪费 —— 全渠道故障场景下一次请求要打
	// 2(N+1) 次查询，恰好在系统最脆弱时给 DB 加压。轮内改为内存过滤
	// （filterTried）：跳过已试过的与刚进入冷却的渠道。
	// 附带修正轮转语义：RR 游标每个请求只前进一格 —— 原先每次重试都
	// 推一格，带 3 次重试的请求让游标跳 4 格，轮转分布被故障转移流量扭曲。
	allCands, err := s.router.Candidates(ctx, CandidateQuery{
		PublicModel:      req.PublicModel,
		AllowedChannels:  req.AllowedChannels,
		RequireProtocols: req.RequireProtocols,
	})
	if err != nil {
		return res, err
	}

	// attemptNo 声明在循环外：失败收尾（循环后的兜底 return）要用它设
	// RetryCount —— break 提前退出时也保留着「实际进行到第几轮」
	attemptNo := 0
	for ; attemptNo < maxAttempts; attemptNo++ {
		cands := s.router.filterTried(allCands, tried)
		if len(cands) == 0 {
			if attemptNo == 0 {
				return res, fmt.Errorf("%w: %s", ErrNoChannel, req.noChannelReason()+s.availableModelsHint(ctx, req))
			}
			break
		}

		cand := cands[0]

		// 故障转移前的退避：下一次尝试若仍打在同一台上游，先等一会儿。
		//
		// 位置刻意选在这里（候选已定、还没抢名额）：
		//   · 候选已定 —— 「下一个是谁」要经过 filterTried（它会跳过刚进冷却
		//     的渠道）才确定；
		//   · 在 AcquireWait 之前 —— 等待期间不占着渠道并发名额；
		//   · 候选耗尽时走上面的 break/return，最后一次尝试之后不会白等。
		//
		// 代价要知道：这段等待期间**全局并发闸门的名额仍被占着**
		// （relay_handler 在整个请求期间持有）。这正是「换到不同上游不等」
		// 的理由 —— 上游大面积故障时让一批请求同时睡下，会把闸门睡满，
		// 把「上游慢」放大成「本地 429」。
		if d := retryDelayFor(prevHop, cand, s.opts); d > 0 {
			s.logger.Info("故障转移前退避",
				"trace_id", req.TraceID,
				"delay", d.String(),
				"from_channel", prevHop.ChannelID,
				"to_channel", cand.Channel.ID,
				"last_status", prevHop.Status)
			// 客户端在等待期间断开：与「刚发出去就断开」同一处置 ——
			// 收件人已经不在了，换渠道重发毫无意义。这一次尝试根本没发生，
			// 所以不记 Trail、也不记渠道失败。
			if !waitBeforeRetry(ctx, d) {
				return res, ctx.Err()
			}
			// 等待时长记到**刚才那条失败记录**上（链路语义是
			// 「在渠道 X 上失败后等了 N 毫秒才换走」）。
			//
			// 越界保护：d > 0 说明 prevHop 非零，而 prevHop 只在两处
			// 「已经 append 过 Trail」的失败分支里被设置，所以这里必然
			// 至少有一条记录。仍然判一下 —— 转发是热路径，一次 panic
			// 的代价远大于一行边界检查。
			if n := len(res.Trail); n > 0 {
				res.Trail[n-1].WaitBeforeMs = int(d.Milliseconds())
			}
		}

		identity := cand.ChannelKeyID
		if identity == 0 {
			identity = cand.Channel.ID
		}
		tried = append(tried, identity)

		acquired := s.state.AcquireWait(ctx, cand.Channel.ID,
			ChannelMaxConcurrency(cand.Channel.ExtraConfig), channelSlotWait)
		if !acquired && ctx.Err() != nil {
			return res, ctx.Err() // 客户端已断开，没必要继续
		}
		if !acquired {
			s.logger.Warn("渠道并发已满，仍继续转发",
				"channel_id", cand.Channel.ID, "channel", cand.Channel.Name)
		}

		nativePT := useNativeResponsesPassthrough(req, cand)
		passthrough := isProtocolPassthrough(req, cand, nativePT)
		callBody := req.Body
		if nativePT {
			callBody = req.InboundBody
		} else if len(callBody) == 0 && req.BuildChatBody != nil {
			built, berr := req.BuildChatBody()
			if berr != nil {
				if acquired {
					s.state.Release(cand.Channel.ID)
				}
				// 与转换器直接报 ErrUnsupportedContent 一致：不记渠道失败、不换渠道
				// 白耗配额（换到下一个非 Responses 候选同样转不了），如实回客户端 400。
				if !errors.Is(berr, ErrRequestUnsupported) {
					berr = fmt.Errorf("%w: %v", ErrRequestUnsupported, berr)
				}
				res.Trail = append(res.Trail, AttemptTrail{
					ChannelID: cand.Channel.ID, ChannelName: cand.Channel.Name,
					ChannelKeyID: cand.ChannelKeyID, ChannelKeyName: cand.ChannelKeyName,
					UpstreamProtocol: cand.UpstreamProtocol(),
					Error:            berr.Error(),
				})
				return res, berr
			}
			// 缓存在 req.Body：同一请求若还要试其它非 Responses 候选，不必重复解析
			req.Body = built
			callBody = built
		}
		attempt, err := s.fwd.Do(ctx, cand, req.UpstreamPath, callBody, req.Headers, s.opts.InjectStreamUsage, req.Direct, nativePT)
		if attempt != nil {
			attempt.Passthrough = passthrough
		}
		if err != nil {
			// 这一次没成，名额当场归还，让其它请求能用
			if acquired {
				s.state.Release(cand.Channel.ID)
			}
			// 客户端已断开（手动结束推理、关掉页面、请求超时取消）：
			// 换渠道重发毫无意义 —— 收件人已经不在了，下一个渠道只会
			// 对着空气再推理一遍。也**不**记渠道失败：渠道没有问题，
			// 问题在客户端侧；把好渠道打进 degraded 只会让后续请求错误地避开它。
			//
			// 判定看外层 ctx：fwd.Do 内部自设的 bodyTimeout 到期（上游太慢）
			// 不会取消外层 ctx，那种失败仍会正常走故障转移，不受这条豁免影响。
			if ctx.Err() != nil {
				res.Trail = append(res.Trail, AttemptTrail{
					ChannelID: cand.Channel.ID, ChannelName: cand.Channel.Name,
					ChannelKeyID: cand.ChannelKeyID, ChannelKeyName: cand.ChannelKeyName,
					UpstreamProtocol: cand.UpstreamProtocol(),
					Error:            "客户端已断开: " + err.Error(),
				})
				return res, ctx.Err()
			}
			// 请求本身无法转换时立刻停手：换渠道结果一样，重试只是
			// 白耗上游配额，还会把健康渠道一笔笔记成失败（见
			// ErrRequestUnsupported 的说明）。直接返回，交给上层回 400。
			if errors.Is(err, ErrRequestUnsupported) {
				res.Trail = append(res.Trail, AttemptTrail{
					ChannelID: cand.Channel.ID, ChannelName: cand.Channel.Name,
					ChannelKeyID: cand.ChannelKeyID, ChannelKeyName: cand.ChannelKeyName,
					UpstreamProtocol: cand.UpstreamProtocol(),
					Error:            err.Error(),
				})
				return res, err
			}
			res.Trail = append(res.Trail, AttemptTrail{
				ChannelID: cand.Channel.ID, ChannelName: cand.Channel.Name,
				ChannelKeyID: cand.ChannelKeyID, ChannelKeyName: cand.ChannelKeyName,
				UpstreamProtocol: cand.UpstreamProtocol(),
				Error:            err.Error(),
				Usage:            attemptUsagePtr(attempt),
			})
			lastErr = err
			failures = append(failures, failRecord{
				channelID: cand.Channel.ID, keyID: cand.ChannelKeyID, keyName: cand.ChannelKeyName,
				msg: err.Error(),
			})
			// attempt 为 nil：网络层失败，没有上游应答可供退避判定参考
			prevHop = hopOf(cand, nil)
			continue
		}

		if attempt.Retryable() {
			// 同上：不可用的尝试不占用名额
			if acquired {
				s.state.Release(cand.Channel.ID)
			}
			// 物理性请求级错误（413/414/431）直接短路：请求的尺寸不因
			// 换渠道而变，后面的候选只会报同样的错、白耗配额。
			// 不转移、不冷却、不记账 —— 渠道只是如实拒绝了过大的请求。
			// 带着上游应答返回（error 为 nil），调用方按真实状态码回给客户端。
			if physicalRequestError(attempt.StatusCode) {
				res.Trail = append(res.Trail, AttemptTrail{
					ChannelID: cand.Channel.ID, ChannelName: cand.Channel.Name,
					ChannelKeyID: cand.ChannelKeyID, ChannelKeyName: cand.ChannelKeyName,
					UpstreamProtocol: cand.UpstreamProtocol(),
					StatusCode:       attempt.StatusCode, Error: summarizeErrorBody(attempt.Body),
				})
				res.Attempt = attempt
				res.Candidate = cand
				res.Passthrough = attempt.Passthrough
				return res, nil
			}
			s.applyCooldownForKey(cand.Channel.ID, cand.ChannelKeyID, attempt)
			msg := summarizeErrorBody(attempt.Body)
			res.Trail = append(res.Trail, AttemptTrail{
				ChannelID: cand.Channel.ID, ChannelName: cand.Channel.Name,
				ChannelKeyID: cand.ChannelKeyID, ChannelKeyName: cand.ChannelKeyName,
				UpstreamProtocol: cand.UpstreamProtocol(),
				StatusCode:       attempt.StatusCode, Error: msg,
				Usage: attemptUsagePtr(attempt),
			})
			lastErr = fmt.Errorf("上游返回 %d: %s", attempt.StatusCode, msg)
			// 是否「请求形状类」状态码先记下，等试完候选做共识判定；
			// 渠道级的（401/403/429/5xx）没有共识豁免一说
			failures = append(failures, failRecord{
				channelID: cand.Channel.ID, keyID: cand.ChannelKeyID, keyName: cand.ChannelKeyName,
				msg: msg, status: attempt.StatusCode, shape: requestShapeStatus[attempt.StatusCode],
			})
			if attempt.Stream != nil {
				_ = attempt.Stream.Close()
			}
			lastAttempt, lastCand = attempt, cand
			lastPassthrough = attempt.Passthrough
			prevHop = hopOf(cand, attempt)
			continue
		}

		// 走到这里说明上游返回了 2xx：成功，直接回给客户端。
		// （任何非 2xx 都在上面 Retryable 分支里转走了；413/414/431 在那里被短路。）
		//
		// 名额**不在这里释放**：流式响应此刻只拿到了响应头，正文还在从上游读，
		// 调用方转发结束后会调 res.ReleaseSlot()。
		s.markChannelSuccess(cand.Channel.ID)
		s.markKeySuccess(cand.ChannelKeyID)
		succeededChannel = cand.Channel.ID
		// 首包延迟记入渠道运行态（EWMA），随健康快照下发到渠道页的
		//「运行状态」tooltip（见 limit.go 对 latency 字段的说明 —— 它不再
		// 参与路由排序，least_latency 已随 2026-10-26 分组重构移除）。
		if s.state != nil {
			s.state.RecordLatency(cand.Channel.ID, attempt.HeaderMs)
		}
		res.Attempt = attempt
		res.Candidate = cand
		res.Passthrough = attempt.Passthrough
		res.Retries = attemptNo
		if acquired {
			channelID := cand.Channel.ID
			res.releaseSlot = func() { s.state.Release(channelID) }
		}
		return res, nil
	}

	if lastErr == nil {
		lastErr = ErrNoChannel
	}
	// 候选链全部失败：带上最后一次上游应答，
	// 让调用方回真实状态码。此时 Stream 已关闭、名额已归还，
	// ReleaseSlot 对空回调是幂等的，失败路径不会重复归还。
	if lastAttempt != nil {
		res.Attempt = lastAttempt
		res.Candidate = lastCand
		res.Passthrough = lastPassthrough
	}
	// 失败链也带上转移规模（仅成功路径设过）：候选链全灭的请求无论
	// 实际撞了几个渠道，日志里的 RetryCount 原先都是 0 —— 故障发生时
	// 恰恰最需要知道转移了几层
	res.Retries = attemptNo
	return res, lastErr
}

// applyCooldown 按上游的限流/故障信号把渠道暂时摘掉。
//
// 这段是「上游已经在限流，我们却还在往上打」的解法：
// 收到 429 后带 Retry-After 就按它退避，没带就按默认值，
// 让后续流量自动去别的渠道，而不是把同一个上游打得更惨。
func (s *Service) applyCooldown(channelID uint, attempt *Attempt) {
	s.applyCooldownForKey(channelID, 0, attempt)
}

func (s *Service) applyCooldownForKey(channelID, keyID uint, attempt *Attempt) {
	if s.state == nil || attempt == nil {
		return
	}
	retryAfter := ""
	if attempt.Headers != nil {
		retryAfter = attempt.Headers.Get("Retry-After")
	}
	var wait time.Duration
	switch {
	case attempt.StatusCode == http.StatusTooManyRequests:
		wait = ParseRetryAfter(retryAfter, time.Now())
		if wait <= 0 {
			wait = defaultRateLimitCooldown
		}
	case attempt.StatusCode == http.StatusServiceUnavailable:
		wait = ParseRetryAfter(retryAfter, time.Now())
		if wait <= 0 {
			wait = defaultServerErrorCooldown
		}
	case attempt.StatusCode >= 500 && attempt.StatusCode < 600:
		// 5xx 短暂退避，换凭据/换渠道重试
		wait = defaultServerErrorCooldown
	case attempt.StatusCode == http.StatusUnauthorized || attempt.StatusCode == http.StatusForbidden:
		// 密钥失效/被封：退避作用于这把凭据，同渠道其它凭据仍可接管
		wait = defaultAuthErrorCooldown
	default:
		return
	}
	if keyID != 0 {
		// 冷却只作用于具体凭据；不广播渠道级 cooldown 事件，避免界面上
		// 把仍在为其它凭据正常服务的渠道显示成熔断。
		if s.state.CooldownKey(keyID, wait) {
			s.logger.Warn("渠道凭据进入冷却",
				"channel_id", channelID, "key_id", keyID,
				"status", attempt.StatusCode, "cooldown", wait.String())
		}
		return
	}
	// 只在「新进入冷却」时广播：冷却中的渠道反复 429 是常态，
	// 每次都通知就是告警轰炸。Cooldown 的返回值正是为此而设。
	if s.state.Cooldown(channelID, wait) {
		s.emit(ChannelEvent{ChannelID: channelID, Kind: "cooldown",
			Reason: fmt.Sprintf("上游返回 %d", attempt.StatusCode), Until: time.Now().Add(wait)})
	}
	s.logger.Warn("渠道进入冷却",
		"channel_id", channelID, "status", attempt.StatusCode, "cooldown", wait.String())
}

// failRecord 是一次失败尝试的记账材料。
type failRecord struct {
	channelID uint
	keyID     uint
	keyName   string
	msg       string
	status    int // 0 表示网络层错误
	// shape 标记这次失败是否「请求形状类」状态码（见 requestShapeStatus），
	// 供共识判定决定要不要豁免记账。
	shape bool
}

// exemptedByConsensus 判定每条失败记录是否被「多渠道共识」豁免记账：
// 一次转发里有 >=2 个**不同渠道**报了**同一个**请求形状类状态码（比如都 400），
// 说明问题出在请求本身 —— 渠道是无辜的，不该被记成 degraded。
//
// 必须按渠道去重：同一渠道的多把凭据各报一次 400 不是「跨渠道共识」，
// 只是同一家上游在重复同一个判断；把它算成两票会让渠道真故障时被静默豁免。
// 渠道级错误（401/403/429/5xx/网络失败，即 shape=false 的记录）永远不豁免 ——
// 两个渠道密钥都坏不代表第三个也坏。
func exemptedByConsensus(failures []failRecord) []bool {
	shapeChannels := map[int]map[uint]bool{}
	for _, f := range failures {
		if f.shape {
			set := shapeChannels[f.status]
			if set == nil {
				set = map[uint]bool{}
				shapeChannels[f.status] = set
			}
			set[f.channelID] = true
		}
	}
	out := make([]bool, len(failures))
	for i, f := range failures {
		if !f.shape {
			out[i] = false
			continue
		}
		out[i] = len(shapeChannels[f.status]) >= 2
	}
	return out
}

// recordFailures 在一次转发结束后统一记账（Relay 用 defer 调用）。
// 共识豁免之外的失败逐条落库并喂给熔断计数。
func (s *Service) recordFailures(failures []failRecord) {
	s.recordFailuresFor(failures, 0)
}

// recordFailuresFor 与 recordFailures 同款，但知道本次请求最终成功的渠道：
// 同渠道接管成功后（例如 key1 401、同渠道 key2 200），先前那次失败不能
// 把渠道重新标成 degraded / 推进连击 —— 渠道此刻明明在正常服务。
//
// 另外把记账分成两层：
//   - 401/403/429/5xx 且带凭据 ID 的失败归到具体凭据（keyFailStreak），
//     不推进渠道 failStreak、不改渠道 health_status，因此全部凭据都失败
//     也不会把整条渠道熔断（同渠道其它凭据在冷却到期后仍可接管）；
//   - 网络层错误/请求形状类等渠道级失败按渠道去重：一次请求试遍同渠道
//     多把凭据，也只算这条渠道的 1 次失败。
func (s *Service) recordFailuresFor(failures []failRecord, succeededChannel uint) {
	if len(failures) == 0 {
		return
	}
	active := make([]failRecord, 0, len(failures))
	for _, f := range failures {
		if succeededChannel != 0 && f.channelID == succeededChannel {
			continue
		}
		active = append(active, f)
	}
	if len(active) == 0 {
		return
	}
	exempt := exemptedByConsensus(active)
	seenChannel := make(map[uint]bool, len(active))
	for i, f := range active {
		if exempt[i] {
			s.logger.Info("共识判定为请求级错误，不记渠道失败",
				"channel_id", f.channelID, "status", f.status)
			continue
		}
		if keyFailureStatus(f.status) {
			// 凭据级失败永远不推进渠道 failStreak / health_status：即使一次请求
			// 把所有凭据都撞失败，也只是这些凭据各自冷却，渠道本身不被熔断。
			if f.keyID != 0 {
				s.markKeyFailure(f.channelID, f.keyID, f.keyName, f.msg)
			}
			continue
		}
		if seenChannel[f.channelID] {
			continue
		}
		seenChannel[f.channelID] = true
		s.markChannelFailure(f.channelID, f.msg)
	}
}

// keyFailureStatus 报告这个上游状态码是否应归因到具体渠道凭据：
// 401/403（密钥失效或被封）、429（该凭据限流）、5xx（该凭据的上游调用异常）。
// 与 applyCooldownForKey 的冷却范围同一口径：这些失败的退避只作用于
// 具体凭据，同渠道其它凭据仍可接管。
func keyFailureStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return status >= 500 && status < 600
}

// markKeyFailure 记录单把渠道凭据的连续失败，并驱动凭据级温和熔断。
// 刻意不动渠道行（health_status/last_error）与渠道 failStreak ——
// 同渠道还有其它凭据能服务时，把渠道标成 degraded 是错误诊断。
func (s *Service) markKeyFailure(channelID, keyID uint, keyName, msg string) {
	if s.state == nil || keyID == 0 {
		return
	}
	if s.state.NoteKeyFailure(keyID) >= failStreakThreshold {
		if s.state.CooldownKey(keyID, autoCooldownOnStreak) {
			s.logger.Warn("渠道凭据连续失败，自动冷却",
				"channel_id", channelID, "key_id", keyID, "key_name", keyName,
				"streak", failStreakThreshold, "cooldown", autoCooldownOnStreak.String())
		}
	}
}

// markKeySuccess 清零单把凭据的连续失败计数（成功一次即完全康复）。
func (s *Service) markKeySuccess(keyID uint) {
	if s.state != nil && keyID != 0 {
		s.state.NoteKeySuccess(keyID)
	}
}

// markChannelFailure 记录渠道异常，供后台展示与后续调度参考。
// 同时驱动温和熔断：连续失败达到阈值的渠道自动冷却 ——
// 「任何非 2xx 都转移」意味着全挂时每个请求都要把候选链完整撞一遍，
// 有了这道熔断，第一个请求付学费，后续请求在冷却期内直接绕开。
func (s *Service) markChannelFailure(channelID uint, msg string) {
	// 按 rune 截断：字节切半会产生非法 UTF-8，last_error 的 UPDATE
	// 会因 PG 编码校验整条失败，渠道健康状态与熔断记账跟着丢
	msg = TruncateRunes(msg, 500)
	now := time.Now().UTC()
	err := s.db.Model(&model.Channel{}).Where("id = ?", channelID).Updates(map[string]any{
		"health_status":   "degraded",
		"last_error":      msg,
		"last_checked_at": now,
	}).Error
	if err != nil {
		s.logger.Warn("更新渠道健康状态失败", "channel_id", channelID, "err", err)
	}
	// 连击数达到阈值就冷却。冷却到期后渠道若还在失败，一次就能再次
	// 触发；只有成功过一次（NoteSuccess 清零）才算真正恢复 ——
	// 所以不会出现「冷却刚好过期，失败一次又被摘掉」导致永远没机会
	// 自愈的死循环：到期后的第一次尝试就是机会。
	if s.state != nil && s.state.NoteFailure(channelID) >= failStreakThreshold {
		if s.state.Cooldown(channelID, autoCooldownOnStreak) {
			// 同样只在新进入冷却时广播（与 applyCooldown 同理）
			s.emit(ChannelEvent{ChannelID: channelID, Kind: "auto_cooldown",
				Reason: msg, Until: time.Now().Add(autoCooldownOnStreak)})
		}
		s.logger.Warn("渠道连续失败，自动冷却",
			"channel_id", channelID, "streak", failStreakThreshold, "cooldown", autoCooldownOnStreak.String())
	}
}

// markChannelSuccess 恢复渠道健康状态。
func (s *Service) markChannelSuccess(channelID uint) {
	// 连续失败计数清零：成功一次即完全康复（熔断解除的前提）
	if s.state != nil {
		s.state.NoteSuccess(channelID)
	}
	res := s.db.Model(&model.Channel{}).
		Where("id = ? AND health_status <> ?", channelID, "healthy").
		Updates(map[string]any{"health_status": "healthy", "last_error": ""})
	if res.Error != nil {
		s.logger.Warn("更新渠道健康状态失败", "channel_id", channelID, "err", res.Error)
		return
	}
	// 只有 degraded -> healthy 真的翻转时才广播「已恢复」：
	// 渠道健康时每条成功请求都会走到这里，无差别广播就是每秒一条噪音
	if res.RowsAffected > 0 {
		s.emit(ChannelEvent{ChannelID: channelID, Kind: "recovered",
			Reason: "最近一次转发成功"})
	}
}

// summarizeErrorBody 从上游错误响应里抽取可读信息。
func summarizeErrorBody(raw []byte) string {
	if len(raw) == 0 {
		return "上游未返回错误详情"
	}
	// 按 rune 截断（理由同 markChannelFailure）：切出非法 UTF-8 会让
	// 这段摘要写不进任何 varchar 列，排障线索整条丢掉
	return TruncateRunes(strings.TrimSpace(string(raw)), 300)
}

// NewTraceID 生成请求追踪 ID。
func NewTraceID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
