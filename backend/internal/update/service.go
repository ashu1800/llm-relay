package update

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"llm-relay/internal/model"
	"llm-relay/internal/proxy"
	"llm-relay/internal/secure"
	"llm-relay/internal/version"
)

// 更新源与缓存相关的默认值。
const (
	// settingKey 是更新配置在 settings 表里的键。
	// 放进数据库而不是环境变量，是因为「临时改一下代理看能不能通 GitHub」
	// 是排障时的常规动作，为它重启一次服务代价太大。
	settingKey = "update"

	// checkCacheTTL 是检测结果的缓存时长。
	// 20 分钟的理由：GitHub 未带 token 时的限额是 60 次/小时，
	// 而管理台每次刷新页面都会问一次 —— 不缓存的话，一个人多刷几次
	// 就能把限额耗光，之后所有人看到的都是「限额已用尽」。
	checkCacheTTL = 20 * time.Minute

	// maxRollbackVersions 是回滚列表里最多展示几个版本。
	// 界面上是一个单选列表，超过三四个就没人会认真读了，
	// 而「回滚」这个动作本身也不该鼓励随便挑一个试试。
	maxRollbackVersions = 3

	// rollbackScanLimit 是回滚列表要拉取多少个 release 再筛选。
	// 要比 maxRollbackVersions 大：当前版本附近可能有若干预发布版、
	// 草稿版需要被过滤掉，只拉 3 条会筛出不足 3 个候选。
	rollbackScanLimit = 15

	// updateTimeout 是一次更新任务的总时限。
	//
	// 这个数字必须**大于**下载客户端的超时（10 分钟），否则会出现
	// 「下载还在正常跑，外层先超时把它掐了」——现象是更新偶尔在
	// 网络慢的时候莫名失败，而日志里只有一句 context deadline exceeded。
	updateTimeout = 20 * time.Minute

	// BackgroundCheckInterval 是后台定时检测的间隔（2026-09-30 立）。
	//
	// 原先只在「打开版本面板」时才检测一次（结果缓存 20 分钟），于是
	// 「有没有新版本」这个问题在没人打开面板的时候永远没有答案 ——
	// 而一键更新的价值恰恰在于早点知道。现在服务端自己按这个间隔查一次，
	// 结果写进与手动检测同一个缓存：面板与徽标拿到的永远是 5 分钟内的结果，
	// 而且**不需要**管理台为了这件事去轮询 GitHub。
	//
	// 5 分钟与限额的关系：GitHub 未带 token 时是 60 次/小时的**共享**限额，
	// 每小时 12 次只占五分之一，留足了余量；配 token 后是 5000 次/小时。
	// 再密就只是白烧限额，不会让人更早知道 —— 发布本身也不是分钟级的。
	BackgroundCheckInterval = 5 * time.Minute

	// initialCheckDelay 见下方变量声明（它必须是变量：测试要缩短它）。
)

// initialCheckDelay 是进程启动后第一次后台检测之前的等待。
//
// 不立刻查：崩溃重启循环里每次启动都会打一次 GitHub，而限额是共享的。
// 一分钟也足够让「刚重启完就想看版本」的人打开面板时拿到结果
// （面板自己会触发一次检测，不必等这个循环）。
//
// 是变量而不是常量，只因为测试要把这一分钟缩到毫秒
// （与 release.go 的 retryBackoffBase 同一手法，见 shortenInitialCheckDelay）。
var initialCheckDelay = time.Minute

// Config 是更新功能的可配置项（存在 settings 表里）。
type Config struct {
	// Enabled 为 false 时，界面不提供「检测更新」入口。
	// 默认 true —— 这个功能的全部价值就在于能发现新版本，
	// 默认关掉等于默认不用。
	Enabled bool `json:"enabled"`
	// Repo 是发布源仓库，形如 owner/name
	Repo string `json:"repo"`
	// Token 是可选的 GitHub token（提升 API 限额）。
	// 只对 api.github.com 发送，绝不发给资源 CDN
	Token string `json:"token"`
	// Proxy 是可选的出站代理，给国内直连不通 GitHub 的部署用
	Proxy string `json:"proxy"`
}

// DefaultConfig 返回内置默认配置。
func DefaultConfig() Config {
	return Config{Enabled: true, Repo: defaultRepo}
}

// Info 是「检测更新」接口的响应。
type Info struct {
	Current string `json:"current"`
	Latest  string `json:"latest"`
	// HasUpdate 表示 latest 比 current 新
	HasUpdate bool `json:"has_update"`
	// BuildType 见 version 包的常量，前端据此决定显示哪种入口
	BuildType string `json:"build_type"`
	// CanApply 表示**当前形态下能否一键更新**。
	// 与 HasUpdate 是两个独立的问题：source 构建即便有新版本也不能自动更新。
	CanApply bool `json:"can_apply"`
	// ApplyMode 是即将采用的更新方式：binary / manual
	ApplyMode string `json:"apply_mode"`
	// BlockedReason 在 CanApply 为 false 时说明原因，直接显示给用户
	BlockedReason string `json:"blocked_reason,omitempty"`
	// Release 是发布说明（更新日志），可能为空
	Release *ReleaseInfo `json:"release,omitempty"`
	// Warning 是「检测本身出了问题」时的说明（网络不通、限额用尽）。
	// 这种情况下 HasUpdate 为 false，但用户需要知道这不是「已是最新」
	Warning string `json:"warning,omitempty"`
	// Cached 表示这次返回的是缓存结果
	Cached bool `json:"cached"`
	// CheckedAt 是该结果的取得时刻（缓存时是首次取得的时刻）
	CheckedAt time.Time `json:"checked_at"`
}

// RollbackCandidate 是可回滚到的某个版本。
type RollbackCandidate struct {
	Version     string `json:"version"`
	PublishedAt string `json:"published_at"`
	HTMLURL     string `json:"html_url"`
}

// 业务性拒绝的哨兵错误。
//
// 它们的共同点：错误文案本身就是**给用户的结论**（读一句话就知道该干嘛），
// 而不是需要去看日志的故障。API 层靠 errors.Is把它们归为 409，
// 其余错误归为 500 —— 用类型而不是文案子串判断，改措辞不会让
// 分类静默漂移（动态信息用 %w 包住哨兵，见各构造点）。
var (
	// ErrTaskRunning 已有更新任务在跑（全局只允许一个）。
	ErrTaskRunning = errors.New("已有更新任务正在进行，请等它结束")
	// ErrModeUnsupported Apply 收到了不认识的 mode。
	ErrModeUnsupported = errors.New("不支持的更新方式")
	// ErrCannotApply 当前构建形态不允许一键更新（源码构建 / 无法定位自身）。
	ErrCannotApply = errors.New("当前部署形态不支持在线更新")
	// ErrBuildTypeRejected 当前构建形态不支持请求的动作（如源码形态的在线回滚）。
	ErrBuildTypeUnsupported = errors.New("当前构建类型不支持该操作")
)

// IsBusinessError 报告 err 是否属于「用户可理解的业务性拒绝」。
//
// 分类逻辑放在错误定义的旁边而不是 API 层：哪些错误是业务拒绝，
// 只有构造它们的地方知道；API 层只负责把结论翻译成 409/500。
func IsBusinessError(err error) bool {
	return errors.Is(err, ErrTaskRunning) ||
		errors.Is(err, ErrModeUnsupported) ||
		errors.Is(err, ErrCannotApply) ||
		errors.Is(err, ErrBuildTypeUnsupported)
}

// Service 是更新功能的核心。
type Service struct {
	db     *gorm.DB
	logger *slog.Logger

	// cipher 用于解开勾选代理（代理管理里勾选「用于自动更新」的）的密码。
	// nil 时解不开密码的代理会回退到设置里的手填代理并记 Warn。
	cipher *secure.Cipher

	// client 由配置（代理/token/仓库）构造，配置变更时重建。
	// 用 mu 保护：配置可以在运行时改，而检测更新可能正好在跑。
	mu     sync.RWMutex
	client *Client
	cfg    Config

	// cache 是检测结果的进程内缓存
	cacheMu   sync.Mutex
	cache     *Info
	cacheAt   time.Time
	cacheRepo string

	// checkMu 串行化「真的要访问 GitHub」的那一段（见 Check 里的合并逻辑）。
	//
	// 定时检测让并发从偶然变成常态：后台循环、打开面板、手点「检测更新」
	// 三者很可能撞在同一秒上，各发一次请求既浪费共享限额，也可能让两次
	// 结果互相覆盖（迟到的那个带着更旧的 release）。
	checkMu sync.Mutex

	// 后台检测的日志状态：只记「事件」——首次成功 / 发现新版本 / 开始失败 /
	// 恢复成功。不每次一条的原因很具体：国内直连 GitHub 常年不通、要靠代理，
	// 每 5 分钟一条 WARN 会把这台机器上真正重要的日志淹掉。
	schedMu      sync.Mutex
	schedFailing bool
	schedLogged  bool
	schedLatest  string

	// task 是当前正在跑的更新任务（binary 形态的自我替换）。
	// 全局只允许一个：两个人同时点「更新」去做同一件事没有意义，
	// 而并发的文件替换会把备份文件搅乱，让回滚失去依据。
	taskMu sync.Mutex
	task   *Task

	// autoHandoff 由装配层（cmd/server）在支持无感交接的环境注入：
	// 替换可执行文件成功后调用它，让新进程接手监听套接字、老进程排空在途请求。
	// 返回 nil = 新进程已接手（老进程即将排空退出）；
	// 返回错误 = 本次交接未完成，当前进程继续服务（更新已落盘，可稍后手动重启）。
	// 为 nil 表示当前环境不支持自动交接（Windows / 非 systemd / 测试），
	// 保持「更新完手动重启」的旧路径。
	handoffMu     sync.RWMutex
	autoHandoffFn func(ctx context.Context) error
}

// SetAutoHandoff 注入「替换完成后自动无感交接」的钩子。
//
// 为什么由装配层注入而不是 update 包自己调 upgrade：
// update 只负责把新文件放到磁盘上，它不知道监听套接字在谁手里、
// 也不知道 systemd 的 MAINPID 该交给谁 —— 那是 cmd/server 的职责。
// 注入还让「不支持无感的环境」天然退回旧路径（钩子为 nil）。
func (s *Service) SetAutoHandoff(fn func(ctx context.Context) error) {
	s.handoffMu.Lock()
	s.autoHandoffFn = fn
	s.handoffMu.Unlock()
}

func (s *Service) autoHandoff() func(ctx context.Context) error {
	s.handoffMu.RLock()
	defer s.handoffMu.RUnlock()
	return s.autoHandoffFn
}

// Task 是一次更新任务的进度快照。
//
// 每个字段都必须有 json tag。这一点看起来是废话，但漏掉三个（Ended /
// Failed / Done）就会产生一个很隐蔽的故障：Go 默认把无 tag 的导出字段
// 序列化成**大写的原名**（"Done" 而不是 "done"），于是前端的
// `!task.done` 恒为 true —— 界面永远认为任务在运行，进度条卡住不消失，
// 「重启」按钮永远不出现。编译期没有任何提示，类型检查也发现不了
// （TS 的接口只是编译期约定，运行时 JSON 里少一个字段不会报错）。
type Task struct {
	ID      string     `json:"id"`
	Kind    string     `json:"kind"` // update / rollback
	Target  string     `json:"target"`
	Phase   string     `json:"phase"`
	Percent int        `json:"percent"`
	Message string     `json:"message"`
	Started time.Time  `json:"started_at"`
	Ended   *time.Time `json:"ended,omitempty"`
	Failed  bool       `json:"failed"`
	Done    bool       `json:"done"`

	// Handoff 是替换文件后自动无感交接的结果，前端据此决定下一步：
	//	""        未尝试（当前环境不支持自动交接，或任务尚未走到替换完成）
	//	"pending" 正在交接（新进程正在接手监听套接字；前端转入「等新进程」）
	//	"ok"      新进程已接手，老进程即将排空退出
	//	"failed"  尝试交接但未完成，老进程继续服务（界面回到手动重启入口）
	// 为什么需要这个字段：交接成功后老进程立刻关闭监听，前端下一次轮询
	// 很可能已经落到新进程 —— 而任务是内存态，新进程里查不到它。
	// 只靠任务状态会把「切换成功」误判成「任务丢了」。
	Handoff string `json:"handoff,omitempty"`

	// Logs 是给界面看的任务日志（失败时用它排查原因）。
	// 不加 omitempty：空数组与「字段不存在」在前端是两件事 ——
	// 前者是「当前没有日志」，后者会让 `task.logs?.length` 这类判断
	// 落到 undefined 上，而那个分支本该走「没有日志」。
	Logs []string `json:"logs"`

	// mu 保护任务字段与内部日志；服务级 taskMu 只保护当前任务指针。
	mu sync.RWMutex
	// 内部字段不序列化
	cancel context.CancelFunc
	logs   []string
}

// Snapshot 返回可安全序列化的任务副本。
//
// 返回副本而不是原对象：任务在后台 goroutine 里持续被改写，
// 直接把指针交给 HTTP 层去序列化会与那些写入撞上数据竞争
// （`go test -race` 会报，而线上表现为偶发的进度数字错乱）。
func (t *Task) Snapshot() *Task {
	if t == nil {
		return (&Task{}).Normalized()
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	cp := &Task{
		ID: t.ID, Kind: t.Kind, Target: t.Target, Phase: t.Phase,
		Percent: t.Percent, Message: t.Message, Started: t.Started,
		Ended: t.Ended, Failed: t.Failed, Done: t.Done, Handoff: t.Handoff,
		Logs: append([]string{}, t.logs...),
	}
	return cp
}

// NewService 构造更新服务。
//
// cipher 用来解开勾选代理的密码（见 resolveUpdateProxyURL）。
func NewService(db *gorm.DB, logger *slog.Logger, cipher *secure.Cipher) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{db: db, logger: logger, cipher: cipher}
	cfg, err := s.loadConfig()
	if err != nil {
		// 读配置失败不该让服务起不来：用默认值继续，界面上会显示
		// 「检测更新」的结果里带 Warning，用户能看到实际发生了什么
		logger.Warn("读取更新配置失败，使用默认值", "err", err)
		cfg = DefaultConfig()
	}
	s.applyConfig(cfg)
	return s
}

// GetConfig 返回当前配置（含从数据库读到的值）。
func (s *Service) GetConfig() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// SaveConfig 保存配置并重建客户端。
func (s *Service) SaveConfig(cfg Config) error {
	cfg.Repo = strings.TrimSpace(cfg.Repo)
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.Proxy = strings.TrimSpace(cfg.Proxy)
	if cfg.Repo == "" {
		cfg.Repo = defaultRepo
	}
	if !strings.Contains(cfg.Repo, "/") {
		return fmt.Errorf("仓库必须形如 owner/name，当前: %q", cfg.Repo)
	}

	row := model.Setting{Key: settingKey, Value: model.JSONMap{
		"enabled": cfg.Enabled,
		"repo":    cfg.Repo,
		"token":   cfg.Token,
		"proxy":   cfg.Proxy,
	}}
	if err := s.db.Save(&row).Error; err != nil {
		return fmt.Errorf("保存更新配置失败: %w", err)
	}

	s.applyConfig(cfg)
	// 配置变了，缓存的检测结果就过期了（换了仓库还显示旧仓库的结果会误导）
	s.invalidateCache()
	return nil
}

// applyConfig 重建客户端。构造失败时保留旧客户端并把原因记下来，
// 由检测接口通过 Warning 暴露 —— 比让整个更新功能直接不可用要好。
func (s *Service) applyConfig(cfg Config) {
	client, err := NewClient(ClientOptions{Repo: cfg.Repo, Token: cfg.Token, ProxyURL: s.resolveUpdateProxyURL(cfg.Proxy)})
	if err != nil {
		s.logger.Warn("更新客户端构造失败，沿用上一次的配置", "err", err)
		s.mu.Lock()
		s.cfg = cfg
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.cfg = cfg
	s.client = client
	s.mu.Unlock()
}

// OnProxyChanged 代理管理里的代理发生增删改后调用。
//
// 勾选「用于自动更新」的代理变了（换勾选对象、改地址、停用、删除），
// 客户端就要按新的代理重建 —— 与 SaveConfig 走同一条 applyConfig 路径，
// 重建失败同样只记 Warn、沿用旧客户端。
func (s *Service) OnProxyChanged() {
	s.applyConfig(s.GetConfig())
}

// FetchFile 用更新通道的下载链路抓取一个内容不大的文件。
//
// 目前唯一的调用方是参考价库的运行期更新（pricing.CatalogStore 的
// 「更新参考价库」）：它与版本更新同源 —— 同一份代理优先级（勾选代理 >
// 设置页手填 > 直连）、同一套目标校验（https + 主机白名单 + 公网 IP）。
// 管理台里能为版本更新配的代理，对参考价库同样生效，不需要第二份配置。
//
// 国内直连 raw.githubusercontent.com 常年被重置，而 release 资产有 CDN
// 兜着没有这个问题 —— 所以这里走镜像回退链（FetchRawWithMirrors，镜像
// 名单在 release.go 里硬编码，实测过才加），第二返回值是实际生效的 URL。
func (s *Service) FetchFile(ctx context.Context, rawURL string, maxSize int64) ([]byte, string, error) {
	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		return nil, "", fmt.Errorf("更新客户端不可用（构造失败或服务未就绪）")
	}
	return client.FetchRawWithMirrors(ctx, rawURL, maxSize)
}

// resolveUpdateProxyURL 决定重建客户端时用哪个代理。
//
// 优先级：代理管理里勾选「用于自动更新」且启用中的代理（单选互斥，
// 至多一个）> 设置页手填的代理地址（fallback）> 直连（空串）。
// 勾选代理必须处于启用状态：停用即视为不用于更新，行为自然回退。
//
// 查询或解密出任何问题都只记 Warn 然后走 fallback，不返回错误：
// 更新是低频操作，勾选的代理坏了应当表现为「检测失败带 Warning」
// （现有链路本来就会把这种失败显示给用户），而不是让重建路径 panic。
func (s *Service) resolveUpdateProxyURL(fallback string) string {
	if s.db == nil {
		// 与 loadConfig 同款防护：测试或特殊装配可能没有库
		return fallback
	}
	var row model.Proxy
	err := s.db.Where("for_update = ? AND enabled = ?", true, true).Order("id").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fallback
	}
	if err != nil {
		s.logger.Warn("查询用于自动更新的代理失败，回退到设置里的代理", "err", err)
		return fallback
	}
	cfg, err := proxy.FromEntity(row, s.cipher)
	if err != nil {
		s.logger.Warn("用于自动更新的代理密码解不开，回退到设置里的代理", "proxy_id", row.ID, "err", err)
		return fallback
	}
	// FromEntity 刻意不校验（见它的注释），这里必须补上：库里若有协议非法的
	// 行（手工改库、老数据），不拦的话无效 URL 会让 NewClient 整个失败、
	// 客户端停留在旧配置 —— 回退手填比卡死在旧状态有用得多
	if err := cfg.Validate(); err != nil {
		s.logger.Warn("用于自动更新的代理配置无效，回退到设置里的代理", "proxy_id", row.ID, "err", err)
		return fallback
	}
	return cfg.URL()
}

// loadConfig 从 settings 表读配置。
func (s *Service) loadConfig() (Config, error) {
	cfg := DefaultConfig()
	if s.db == nil {
		return cfg, nil
	}
	var row model.Setting
	err := s.db.First(&row, "key = ?", settingKey).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	read := func(k string, dst *string) {
		if v, ok := row.Value[k].(string); ok {
			*dst = v
		}
	}
	if v, ok := row.Value["enabled"].(bool); ok {
		cfg.Enabled = v
	}
	read("repo", &cfg.Repo)
	read("token", &cfg.Token)
	read("proxy", &cfg.Proxy)
	if cfg.Repo == "" {
		cfg.Repo = defaultRepo
	}
	return cfg, nil
}

func (s *Service) invalidateCache() {
	s.cacheMu.Lock()
	s.cache = nil
	s.cacheAt = time.Time{}
	s.cacheMu.Unlock()
}

// Check 检测更新。
//
// force 为 true 时跳过缓存。缓存不只是省流量 —— 它决定了
// 「点开面板」这个动作会不会打一次 GitHub API，而限额是共享的。
//
// 检测失败时**不返回错误**，而是返回一个带 Warning 的正常响应：
// 这是界面上的一个角落，让整个面板报错弹出红条会盖住其它信息
// （尤其是「当前版本号」这个永远该可见的事实）。
func (s *Service) Check(ctx context.Context, force bool) *Info {
	cfg := s.GetConfig()

	base := s.currentState()

	if !cfg.Enabled {
		base.Warning = "更新检测已在系统设置中关闭"
		return base
	}

	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		base.Warning = "更新客户端不可用（配置有误），请检查系统设置里的更新配置"
		return base
	}

	if !force {
		if cached := s.fromCache(cfg.Repo); cached != nil {
			// 缓存里的 CanApply 依赖运行期状态（能否定位自身可执行文件），
			// 所以每次都要用当前状态重新算，不能连它一起缓存
			cached.CanApply, cached.ApplyMode, cached.BlockedReason = s.applyMode()
			return cached
		}
	}

	// 走到这里说明要真的发一次请求（缓存过期、或调用方要求强制检测）。
	//
	// 串行化并合并并发调用：排队期间若别人刚查过（最典型的组合是
	// 后台定时任务与「打开面板」撞在一起），直接用那份结果，不再发第二次 ——
	// 既省共享限额，也避免两次请求的结果互相覆盖（迟到的那个可能带着更旧的 release）。
	startedAt := time.Now()
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	return s.fetchAndCache(ctx, cfg, base, client, startedAt)
}

// fetchAndCache 在**已持有 checkMu** 的前提下访问 GitHub 并把结果写进缓存。
//
// 拆出来是为了让「定时检测」与「手动检测」共用同一条路径：
// 两条路径的差别只在 force 与谁先拿到锁，取数、判定、写缓存的逻辑必须只有一份，
// 否则迟早出现「面板看到的样子与定时检测写进去的不一样」。
//
// startedAt 是调用方开始这次检测的时刻：若缓存在这之后被刷新过，
// 说明排队期间已经有人查过了，直接用它（见 Check 的说明）。
func (s *Service) fetchAndCache(ctx context.Context, cfg Config, base *Info, client *Client, startedAt time.Time) *Info {
	if cached := s.fromCacheSince(cfg.Repo, startedAt); cached != nil {
		cached.CanApply, cached.ApplyMode, cached.BlockedReason = s.applyMode()
		return cached
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	rel, err := client.FetchLatestRelease(ctx)
	if err != nil {
		// 失败时若有缓存就退回去用，并说明数据可能不是最新的
		if cached := s.fromCache(cfg.Repo); cached != nil {
			cached.Cached = true
			cached.Warning = "无法连接 GitHub，以下为上次检测的结果：" + err.Error()
			cached.CanApply, cached.ApplyMode, cached.BlockedReason = s.applyMode()
			return cached
		}
		base.Warning = err.Error()
		return base
	}

	info := base
	info.Latest = strings.TrimPrefix(rel.TagName, "v")
	info.HasUpdate = version.Newer(info.Latest, info.Current)
	info.CheckedAt = time.Now().UTC()
	info.Release = &ReleaseInfo{
		TagName:     rel.TagName,
		Name:        rel.Name,
		Body:        rel.Body,
		PublishedAt: rel.PublishedAt,
		HTMLURL:     rel.HTMLURL,
		Prerelease:  rel.Prerelease,
	}

	s.toCache(info, cfg.Repo)
	return info
}

// StartCheckLoop 启动后台定时检测，跟着进程生命周期走（ctx 结束即退出）。
//
// interval <= 0 时用 BackgroundCheckInterval。第一次检测延后 initialCheckDelay
// （见那里的说明），之后每 interval 一次。
func (s *Service) StartCheckLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = BackgroundCheckInterval
	}
	s.logger.Info("后台版本检测已启动",
		"interval", interval.String(),
		"first_check_in", initialCheckDelay.String(),
		"enabled", s.GetConfig().Enabled,
	)
	// 在这里（同步）把首次延迟读出来，而不是在 goroutine 里读：
	// 一来值在启动这一刻就定下，二来测试会临时改写这个包级变量，
	// 让 goroutine 去读会与那次写入构成数据竞争（go test -race 会报）。
	delay := initialCheckDelay
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.runScheduledCheck(ctx)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runScheduledCheck(ctx)
			}
		}
	}()
}

// runScheduledCheck 跑一次后台检测，并按「状态变化」决定要不要记日志。
//
// 拿不到锁时**不排队**：那一拍已经有别人在查（用户正打开面板/正点检测），
// 等它不如跳过 —— 五分钟后还有下一拍，而现在等来的也只是同一份缓存。
func (s *Service) runScheduledCheck(ctx context.Context) {
	if !s.GetConfig().Enabled {
		// 更新检测被关掉时连请求都不发：Check 会返回一条「已关闭」的 warning，
		// 那不算故障，每 5 分钟记一条纯属噪音
		return
	}
	if !s.checkMu.TryLock() {
		return
	}
	defer s.checkMu.Unlock()

	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		// 配置有误（客户端构造失败）时 applyConfig 已经 Warn 过了，这里不重复
		return
	}

	info := s.fetchAndCache(ctx, s.GetConfig(), s.currentState(), client, time.Now())

	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	warn := info.Warning != ""
	switch {
	case warn && !s.schedFailing:
		s.logger.Warn("后台检测更新失败（同类失败不再重复记录，恢复时会说明）", "reason", info.Warning)
	case !warn && s.schedFailing:
		s.logger.Info("后台检测更新已恢复", "latest", info.Latest, "has_update", info.HasUpdate)
	case !warn && !s.schedLogged:
		s.logger.Info("后台检测更新就绪", "current", info.Current, "latest", info.Latest, "has_update", info.HasUpdate)
	case !warn && info.HasUpdate && info.Latest != s.schedLatest:
		s.logger.Info("检测到新版本", "latest", info.Latest, "current", info.Current, "can_apply", info.CanApply)
	}
	s.schedFailing = warn
	if !warn {
		s.schedLogged = true
		s.schedLatest = info.Latest
	}
}

// currentState 组装与网络无关的那部分信息。
//
// 设置页的仓库/开关回显走 GET /update/config，不混在这里 ——
// 两份响应各自服务一个问题，字段才不会互相牵连。
func (s *Service) currentState() *Info {
	canApply, mode, reason := s.applyMode()
	return &Info{
		Current:       version.Version,
		Latest:        version.Version,
		BuildType:     version.BuildType,
		CanApply:      canApply,
		ApplyMode:     mode,
		BlockedReason: reason,
		CheckedAt:     time.Now().UTC(),
	}
}

// applyMode 判定「当前部署形态下能不能一键更新、走哪条路」。
//
// 两种形态的判定与理由是这套功能里最该被写清楚的一段：
//
//	source  不能更新。没有发布产物与之对应，自动更新只会用官方二进制
//	        覆盖掉开发者自己编译的那份，那不是「更新」而是「破坏工作区」。
//	binary  能，直接自我替换。这是唯一一条「进程改自己」的路径。
func (s *Service) applyMode() (canApply bool, mode, reason string) {
	switch version.BuildType {
	case version.BuildSource:
		return false, "manual",
			"当前是源码构建（未使用官方发布产物），请用 git pull 后重新部署"
	case version.BuildBinary:
		if _, err := SelfPath(); err != nil {
			return false, "binary", err.Error()
		}
		return true, "binary", ""
	default:
		return false, "manual", "无法识别的构建类型: " + version.BuildType
	}
}

// 缓存读写。缓存的是「与网络有关的那部分」，运行期状态不缓存。

func (s *Service) fromCache(repo string) *Info {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.cache == nil || s.cacheRepo != repo {
		return nil
	}
	if time.Since(s.cacheAt) > checkCacheTTL {
		return nil
	}
	cp := *s.cache
	cp.Cached = true
	return &cp
}

// fromCacheSince 取「在 since 之后刷新过」的缓存，**不看** 20 分钟的 TTL。
//
// 只给 Check 的合并逻辑用：排队期间别人刚查过，那份数据比我这次能拿到的还新，
// 就不必再发一次请求了。
func (s *Service) fromCacheSince(repo string, since time.Time) *Info {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.cache == nil || s.cacheRepo != repo || !s.cacheAt.After(since) {
		return nil
	}
	cp := *s.cache
	cp.Cached = true
	return &cp
}

func (s *Service) toCache(info *Info, repo string) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	cp := *info
	cp.Cached = false
	s.cache = &cp
	s.cacheAt = time.Now()
	s.cacheRepo = repo
}

// ---------------------------------------------------------------------------
// 应用更新
// ---------------------------------------------------------------------------

// Apply 启动一次更新。立即返回任务快照，真正的下载在后台跑。
//
// 为什么是后台任务而不是同步执行（见包注释第 2 点）：下载是分钟级的，
// 同步 HTTP 请求必然会被某一层掐断。返回任务 ID 后，界面轮询
// /system/update/progress 就能看到阶段与百分比，刷新页面也不丢。
//
// mode 参数允许前端显式指定走哪条路（"binary"），
// 留空则按当前构建形态自动选。留这个口子是为了让接口语义保持稳定 ——
// 显式传一个与形态不符的 mode 会得到明确的「不支持」，而不是静默走错路。
func (s *Service) Apply(ctx context.Context, mode string) (*Task, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		_, auto, reason := s.applyMode()
		if reason != "" {
			// 这些原因（源码构建、无法定位自身……）都是结论而非故障，包上哨兵
			return nil, fmt.Errorf("%s: %w", reason, ErrCannotApply)
		}
		mode = auto
	}

	switch mode {
	case "binary":
		return s.applyBinary(ctx)
	default:
		return nil, fmt.Errorf("%w: %q", ErrModeUnsupported, mode)
	}
}

// Normalized 保证可选的数组字段非 nil，然后返回自身。
//
// 存在的理由是一个很容易漏的细节：Go 里 nil 切片序列化成 JSON 的 `null`，
// 而前端期望数组 —— `task.logs.length` 会在 null 上抛错，
// 表现成「面板打开就白屏」，而根因只是某个返回路径忘了初始化这个字段。
//
// 与其在六处构造 Task 的地方各记一次，不如让**出口**统一过一道。
// 所有返回 Task 给 HTTP 层的地方都必须调用它。
func (t *Task) Normalized() *Task {
	if t.Logs == nil {
		t.Logs = []string{}
	}
	if t.cancel != nil {
		// 内部字段不该随响应出去（没有 json tag 本来就不会，
		// 但取消函数被带出去意味着调用方能中断任务，这里显式清掉）
		t.cancel = nil
	}
	return t
}

// applyBinary 下载发布产物并原子替换自身。
//
// 并发保护在这里：全局只允许一个任务。两个人同时点「更新」时，
// 第二个会拿到明确错误而不是两个人一起去改同一批文件。
func (s *Service) applyBinary(parent context.Context) (*Task, error) {
	// 从父 context 剥离取消信号再套超时。
	//
	// 直接用 c.Request.Context() 会让「用户关掉浏览器标签页」变成
	// 「更新中断」—— 一个已经下载了一半的归档被丢弃，下次还得重来。
	// 更新一旦开始就该跑完，它的生命周期不该与某一次 HTTP 请求绑定。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), updateTimeout)

	task := &Task{
		ID:      fmt.Sprintf("upd-%d", time.Now().UnixNano()),
		Kind:    "update",
		Target:  "latest",
		Phase:   "prepare",
		Percent: 0,
		Message: "准备中",
		Started: time.Now().UTC(),
		cancel:  cancel,
		mu:      sync.RWMutex{},
	}
	if err := s.claimTask(task); err != nil {
		cancel()
		return nil, err
	}

	go func() {
		defer cancel()
		s.runBinaryUpdate(ctx, task)
	}()

	return task.Snapshot().Normalized(), nil
}

// claimTask 占住全局任务槽：没有进行中的任务时把 t 记为当前任务并返回
// nil；已有任务在跑时返回 ErrTaskRunning（带上进行中任务的阶段信息，
// 让第二个人知道它跑到哪了）。
func (s *Service) claimTask(t *Task) error {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	if s.task != nil && !s.task.Snapshot().Done {
		snap := s.task.Snapshot()
		return fmt.Errorf("%w（%s，%s）", ErrTaskRunning, snap.Phase, snap.Message)
	}
	s.task = t
	return nil
}

// failTask 把任务置为失败并记一条服务端日志。
//
// 失败原因必须落日志：任务面板会被关掉，而排障的人手里只有日志。
func (s *Service) failTask(t *Task, format string, args ...any) {
	s.setTask(t, "failed", 100, fmt.Sprintf(format, args...))
	t.mu.Lock()
	t.Failed = true
	t.mu.Unlock()
	s.logger.Warn("更新任务失败", "task", t.ID, "kind", t.Kind, "reason", fmt.Sprintf(format, args...))
}

// runBinaryUpdate 是 binary 更新的实际流程。
//
// 分四步，每步都更新任务状态：prepare → checking → downloading →
// verifying → installing → done。之所以把阶段分这么细，是因为
// 用户在这个界面上的唯一问题是「它卡住了还是在干活」，
// 而阶段名就是答案。
func (s *Service) runBinaryUpdate(ctx context.Context, t *Task) {
	defer s.finishTask(t)

	// ---- 1. 定位自身 ----
	exePath, err := SelfPath()
	if err != nil {
		s.failTask(t, "无法定位当前可执行文件: %v", err)
		return
	}
	s.setTask(t, "checking", 5, "正在检测最新版本")

	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		s.failTask(t, "更新客户端不可用，请检查系统设置里的更新配置")
		return
	}

	// ---- 2. 取最新版本 ----
	// 这里强制不走缓存：用户点「更新」的意图就是「现在装最新的」，
	// 20 分钟前的缓存可能指向一个已经不是最新的版本
	rel, err := client.FetchLatestRelease(ctx)
	if err != nil {
		s.failTask(t, "获取最新版本失败: %v", err)
		return
	}
	target := strings.TrimPrefix(rel.TagName, "v")

	if !version.Newer(target, version.Version) {
		// 已经是最新：这不是错误，任务成功结束。
		// 报成失败会让用户以为出了问题，而实际情况是什么都不用做
		s.setTask(t, "done", 100, fmt.Sprintf("当前已是最新版本（v%s）", version.Version))
		return
	}

	t.mu.Lock()
	t.Target = target
	t.mu.Unlock()

	// ---- 3. 下载、校验并替换 ----
	if !s.installRelease(ctx, client, rel, target, exePath, t, 20) {
		return
	}

	s.finishAfterInstall(ctx, t, fmt.Sprintf("已更新到 v%s（上一版本已备份，可回滚）", target))
	s.logger.Info("更新完成", "from", version.Version, "to", target, "exe", exePath)
}

// finishAfterInstall 在可执行文件替换成功后收尾：
//
//   - 装配层注入了自动交接钩子（Linux + systemd Type=notify）→ 尝试无感交接：
//     新进程接手监听套接字并开始 accept 后，老进程才进入排空；
//   - 未注入（Windows / 非 systemd / 测试）→ 保持「重启服务后生效」的手动路径。
//
// 自动交接失败时任务仍算完成（文件已落盘），但 handoff=failed 并如实说明：
// 当前进程继续服务，用户可稍后手动重启 —— 自动流程里没有人在盯，
// 一次失败的交接不能把正在服务的进程退掉。
func (s *Service) finishAfterInstall(ctx context.Context, t *Task, okMsg string) {
	fn := s.autoHandoff()
	if fn == nil {
		s.setTaskWithHandoff(t, "done", 100, okMsg+"，重启服务后生效", "")
		s.finishTask(t)
		return
	}
	// 先落 pending 再交接：新进程接手后老进程立刻关闭监听，前端下一次轮询
	// 可能已经落到新进程（内存里没有这个任务）；看到 pending 就转入「等新进程」。
	s.setTaskWithHandoff(t, "switching", 95, okMsg+"，正在无感切换（服务不中断）", "pending")
	if err := fn(ctx); err == nil {
		s.setTaskWithHandoff(t, "done", 100, okMsg+"，新进程已接手（无感切换完成，服务未中断）", "ok")
		s.logger.Info("更新后无感交接成功", "task", t.ID)
	} else {
		s.setTaskWithHandoff(t, "done", 100,
			okMsg+"，但自动无感切换未完成（"+err.Error()+"）；当前进程继续服务，可稍后手动重启生效", "failed")
		s.logger.Warn("更新后自动无感交接失败，当前进程继续服务", "task", t.ID, "err", err)
	}
	// 置 Done 让任务在轮询里呈现为已结束（调用方的 defer s.finishTask 幂等）。
	s.finishTask(t)
}

// setTaskWithHandoff 与 setTask 相同，但额外记录自动交接状态。
func (s *Service) setTaskWithHandoff(t *Task, phase string, percent int, message, handoff string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Phase = phase
	t.Percent = percent
	t.Message = message
	t.Handoff = handoff
	t.logs = append(t.logs, fmt.Sprintf("[%s] %s", phase, message))
	if len(t.logs) > 100 {
		t.logs = t.logs[len(t.logs)-100:]
	}
}

// installRelease 完成「找平台产物 → 下载 → 校验 → 解压 → 替换」的安装尾巴。
//
// update 与 rollback 两条流程共用这一段：两边各写一份时，安全检查
// （大小上限、校验和强制）很容易在某一次改动中只被其中一侧继承。
// downloadingPercent 让两条流程保持各自的进度节奏。失败时把任务置为
// 失败并返回 false，成功返回 true。
func (s *Service) installRelease(ctx context.Context, client *Client, rel *Release, target, exePath string, t *Task, downloadingPercent int) bool {
	archiveName := ArchiveName(target, runtime.GOOS, runtime.GOARCH)
	asset, ok := FindAsset(rel.Assets, archiveName)
	if !ok {
		// 这条错误几乎总是发布流水线的问题，所以把期望的文件名写出来
		s.failTask(t, "本次发布里没有找到当前平台的产物 %s（%s/%s）", archiveName, runtime.GOOS, runtime.GOARCH)
		return false
	}
	checksumURL := ChecksumURL(rel.Assets)

	// 临时目录建在可执行文件同目录：保证后面的 rename 是同文件系统的原子操作
	tmpDir, err := TempDir(exePath)
	if err != nil {
		s.failTask(t, "%v", err)
		return false
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	archivePath := filepath.Join(tmpDir, archiveName)
	s.setTask(t, "downloading", downloadingPercent,
		fmt.Sprintf("正在下载 %s（%.1f MB）", archiveName, float64(asset.Size)/(1<<20)))
	if err := client.Download(ctx, asset.BrowserDownloadURL, archivePath, maxArchiveSize); err != nil {
		s.failTask(t, "下载失败: %v", err)
		return false
	}

	// 校验和缺失时**拒绝安装**。
	//
	// sub2api 在这里是「有就校验、没有就跳过」，我们选择更严的一侧：
	// 这个功能的本质是「从网络上下载一个可执行文件并让它以服务身份运行」，
	// 而这是我们能做的最后一道、也是唯一一道完整性检查。
	// 一个没有校验和的发布要么是流水线配错了（那就该修），
	// 要么是有人在上游做了手脚（那更不能装）。
	//
	// 代价是「发布时必须上传 checksums.txt」，而 goreleaser 默认就生成它。
	if checksumURL == "" {
		s.failTask(t, "本次发布没有提供 %s，出于安全考虑拒绝在无校验的情况下安装。"+
			"请检查发布流水线是否上传了校验和文件", ChecksumAssetName)
		return false
	}
	s.setTask(t, "verifying", 70, "正在校验文件完整性")

	sums, err := client.FetchChecksums(ctx, checksumURL)
	if err != nil {
		s.failTask(t, "获取校验和失败: %v", err)
		return false
	}
	if err := verifyChecksum(archivePath, sums); err != nil {
		s.failTask(t, "%v", err)
		return false
	}

	s.setTask(t, "installing", 85, "正在解压并替换程序文件")
	newBinary := filepath.Join(tmpDir, BinaryName(runtime.GOOS))
	if err := ExtractBinary(archivePath, newBinary, maxBinarySize); err != nil {
		s.failTask(t, "%v", err)
		return false
	}
	if err := ReplaceSelf(exePath, newBinary); err != nil {
		s.failTask(t, "替换程序文件失败: %v", err)
		return false
	}
	return true
}

// setTask 更新任务进度（线程安全）。
func (s *Service) setTask(t *Task, phase string, percent int, message string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Phase = phase
	t.Percent = percent
	t.Message = message
	t.logs = append(t.logs, fmt.Sprintf("[%s] %s", phase, message))
	if len(t.logs) > 100 {
		t.logs = t.logs[len(t.logs)-100:]
	}
}

// finishTask 标记任务结束。
func (s *Service) finishTask(t *Task) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now().UTC()
	t.Ended = &now
	t.Done = true
	if t.Percent < 100 {
		t.Percent = 100
	}
}

// Progress 查询更新进度。
//
// id 为空时返回当前/最近一次任务 —— 这解决的是「刷新页面后手上没有 id」
// 的问题：用户 F5 之后仍该看到刚才那次更新跑到哪了。
func (s *Service) Progress(id string) (*Task, error) {
	s.taskMu.Lock()
	task := s.task
	s.taskMu.Unlock()

	if task != nil && (id == "" || task.Snapshot().ID == id) {
		return task.Snapshot().Normalized(), nil
	}

	if id == "" {
		// 没有任务时返回一个结构完整的空任务：前端拿到它就知道
		// 「当前没有在跑的东西」，而不是去处理 null
		return (&Task{Phase: "idle"}).Normalized(), nil
	}
	return nil, fmt.Errorf("找不到更新任务 %s", id)
}

// ---------------------------------------------------------------------------
// 回滚
// ---------------------------------------------------------------------------

// RollbackCandidates 列出可回滚到的版本（比当前版本旧的最近几个）。
func (s *Service) RollbackCandidates(ctx context.Context) ([]RollbackCandidate, error) {
	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		return nil, errors.New("更新客户端不可用")
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	releases, err := client.FetchReleases(ctx, rollbackScanLimit)
	if err != nil {
		return nil, err
	}
	return filterRollbackCandidates(releases), nil
}

// filterRollbackCandidates 是回滚白名单规则本体。
//
// 抽成纯函数是因为这份规则有两个使用方：列表接口（展示）与
// 下载式回滚（校验目标合法）。两侧必须是同一条规则 —— 分开写的话，
// 「列表里看得到」与「允许回滚到」总有一天会给出不同答案。
func filterRollbackCandidates(releases []Release) []RollbackCandidate {
	seen := make(map[string]bool, len(releases))
	out := make([]RollbackCandidate, 0, maxRollbackVersions)
	for _, r := range releases {
		// 草稿与预发布不进入候选：回滚到一个 rc 版本比不回滚更糟
		if r.Draft || r.Prerelease {
			continue
		}
		v := strings.TrimPrefix(strings.TrimSpace(r.TagName), "v")
		if v == "" || seen[v] {
			continue
		}
		// 只列**严格早于**当前版本的。含当前版本会让列表里出现
		// 一个「回滚到自己」的选项，那没有任何意义
		if !version.Newer(version.Version, v) {
			continue
		}
		seen[v] = true
		out = append(out, RollbackCandidate{Version: v, PublishedAt: r.PublishedAt, HTMLURL: r.HTMLURL})
	}

	// 新的在前
	sort.SliceStable(out, func(i, j int) bool {
		return version.Newer(out[i].Version, out[j].Version)
	})
	if len(out) > maxRollbackVersions {
		out = out[:maxRollbackVersions]
	}
	return out
}

// Rollback 回滚。
//
// 两种方式：
//
//	version == ""  → 本地回滚：把 .backup 换回来。不需要网络，
//	                 所以它是**唯一在网络不通时还能用**的救援手段。
//	version != ""  → 下载指定版本并安装。目标必须出现在
//	                 RollbackCandidates 里 —— 否则用户可以指定任意
//	                 tag，包括那些根本没通过发布验证的。
func (s *Service) Rollback(ctx context.Context, targetVersion string) (*Task, error) {
	targetVersion = strings.TrimSpace(targetVersion)

	if version.BuildType != version.BuildBinary {
		return nil, fmt.Errorf("%w：当前构建类型不支持在线回滚", ErrBuildTypeUnsupported)
	}

	exePath, err := SelfPath()
	if err != nil {
		return nil, err
	}

	// 本地回滚（不指定版本）。
	//
	// 这条路径**完全不联网**，因此不需要 context 超时控制 ——
	// 它只是两次 rename，毫秒级完成。这也正是它值得单独存在的原因：
	// 网络不通、GitHub 被墙、发布产物被删，这些情况下它依然可用，
	// 是唯一还能把服务救回来的手段。
	if targetVersion == "" {
		if !HasBackup(exePath) {
			return nil, ErrNoBackup
		}
		t := &Task{
			ID:      fmt.Sprintf("rbk-%d", time.Now().UnixNano()),
			Kind:    "rollback",
			Target:  "local-backup",
			Phase:   "installing",
			Percent: 50,
			Message: "正在恢复上一版本",
			Started: time.Now().UTC(),
		}
		if err := s.claimTask(t); err != nil {
			return nil, err
		}

		go func() {
			if err := RestoreBackup(exePath); err != nil {
				s.failTask(t, "回滚失败: %v", err)
			} else {
				// 本地回滚只是 rename，毫秒级；给自动交接一个独立的上限，
				// 不让它无限期挂着（交接本身最多等新进程 30 秒）。
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				s.finishAfterInstall(ctx, t, "已恢复到上一版本")
			}
			s.finishTask(t)
		}()
		return t.Snapshot().Normalized(), nil
	}

	// 下载指定版本
	return s.startDownloadRollback(ctx, exePath, targetVersion)
}

// startDownloadRollback 下载并安装一个指定的历史版本。
func (s *Service) startDownloadRollback(ctx context.Context, exePath, targetVersion string) (*Task, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), updateTimeout)
	t := &Task{
		ID:      fmt.Sprintf("rbk-%d", time.Now().UnixNano()),
		Kind:    "rollback",
		Target:  targetVersion,
		Phase:   "checking",
		Percent: 5,
		Message: fmt.Sprintf("正在准备回滚到 v%s", targetVersion),
		Started: time.Now().UTC(),
		cancel:  cancel,
		mu:      sync.RWMutex{},
	}
	if err := s.claimTask(t); err != nil {
		cancel()
		return nil, err
	}

	go func() {
		defer cancel()
		s.runDownloadRollback(rctx, t, exePath, targetVersion)
	}()
	return t.Snapshot().Normalized(), nil
}

// runDownloadRollback 是「下载指定版本并安装」的实际流程。
func (s *Service) runDownloadRollback(ctx context.Context, t *Task, exePath, targetVersion string) {
	defer s.finishTask(t)

	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		s.failTask(t, "更新客户端不可用")
		return
	}

	s.setTask(t, "checking", 10, fmt.Sprintf("正在查找 v%s 的发布产物", targetVersion))
	// 只拉一次版本列表：白名单校验与目标定位用的是同一份数据，
	// 拉两次只是多烧一次本就稀缺的 GitHub 匿名限额
	releases, err := client.FetchReleases(ctx, rollbackScanLimit)
	if err != nil {
		s.failTask(t, "获取版本列表失败: %v", err)
		return
	}

	// 先确认目标在允许列表里。这一步是安全边界：没有它，
	// 调用方可以传任意 tag，把一个未经发布流程的产物装到服务器上
	target := strings.TrimPrefix(targetVersion, "v")
	allowed := false
	for _, c := range filterRollbackCandidates(releases) {
		if c.Version == target {
			allowed = true
			break
		}
	}
	if !allowed {
		s.failTask(t, "版本 %s 不在可回滚列表里（只允许回滚到比当前版本旧的、且非预发布的正式版本）", targetVersion)
		return
	}

	var rel *Release
	for i := range releases {
		if strings.TrimPrefix(releases[i].TagName, "v") == target {
			rel = &releases[i]
			break
		}
	}
	if rel == nil {
		s.failTask(t, "没有找到 v%s 的发布记录", target)
		return
	}

	// 注意：安装走的是与更新同一个 installRelease（因此同一个 ReplaceSelf），
	// 所以回滚同样会留下 .backup ——「回滚」这个动作本身也是可回滚的
	if !s.installRelease(ctx, client, rel, target, exePath, t, 30) {
		return
	}

	s.finishAfterInstall(ctx, t, fmt.Sprintf("已回滚到 v%s", target))
}

// Cancel 取消当前任务（目前只在 binary 形态有意义）。
func (s *Service) Cancel() error {
	s.taskMu.Lock()
	task := s.task
	s.taskMu.Unlock()
	if task == nil || task.Snapshot().Done {
		return errors.New("没有正在进行的任务")
	}
	task.mu.RLock()
	cancel := task.cancel
	task.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// LocalBackupAvailable 报告是否存在可本地回滚的备份。
//
// 只有 binary 形态才谈得上本地备份 —— 源码构建没有「上一版官方二进制」
// 的概念。其它形态一律返回 false，而不是去探测一个在该形态下
// 根本没有含义的文件。
func (s *Service) LocalBackupAvailable() bool {
	if version.BuildType != version.BuildBinary {
		return false
	}
	exe, err := SelfPath()
	if err != nil {
		return false
	}
	return HasBackup(exe)
}
