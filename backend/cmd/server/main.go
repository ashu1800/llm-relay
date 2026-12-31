package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	// 内嵌 IANA 时区库。
	//
	// 这一行解决的是 Windows 上一个静默的错误：Go 在 Windows 上**忽略 TZ
	// 环境变量**（实测 time.Local 恒为 "Local"），而 statsZoneName 的
	// /etc/timezone、/etc/localtime 探测在 Windows 全部落空 —— 于是统计
	// 分桶退化成「按当前 UTC 偏移的固定区间」，跨夏令时的时区会在切换日
	// 附近算错，而且只有一条告警。内嵌 tzdata 后 time.LoadLocation 在
	// 任何平台都能解析 IANA 名，安装器只要把时区名写进 statsZoneName
	// 认识的位置（TZ 或配置）即可。代价是二进制大约 +450KB。
	_ "time/tzdata"

	"github.com/gin-gonic/gin"

	"llm-relay/internal/api"
	"llm-relay/internal/config"
	"llm-relay/internal/model"
	"llm-relay/internal/pricing"
	"llm-relay/internal/proxy"
	"llm-relay/internal/relay"
	relaycache "llm-relay/internal/relay/cache"
	"llm-relay/internal/secure"
	"llm-relay/internal/service"
	"llm-relay/internal/update"
	"llm-relay/internal/upgrade"
	"llm-relay/internal/version"
)

// defaultConfigPath 决定没有 -config / CONFIG_PATH 时去哪个位置读配置。
//
// 原来写死 "config.yaml"（相对**当前工作目录**）。这在 Linux 上没问题
// （systemd 单元里写了 WorkingDirectory），在 Windows 服务形态下必然失败：
// SCM 启动的进程 CWD 是 C:\Windows\System32，那里当然没有 config.yaml，
// 而 config.Load 对「文件不存在」是静默忽略的 —— 表现为「服务起来了但
// 连不上数据库」，日志里没有任何关于配置的线索。
//
// 所以：先看 CWD（保持原有行为，本地开发不受影响），再看**可执行文件同目录**
// （安装器把 config.yaml 放在那里，与服务自身的生命周期绑定）。
// 两处都没有时返回 CWD 下的默认名，让后续行为与改动前一致。
func defaultConfigPath() string {
	const name = "config.yaml"
	if _, err := os.Stat(name); err == nil {
		return name
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		beside := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(beside); err == nil {
			return beside
		}
	}
	return name
}

// 退出预算。三个数加起来必须小于停机宽限，否则进程会被强杀 ——
// 那时连日志都来不及落库，比多停机几秒更糟。改这几个值时要一起看。
//
// 两边的宽限差别很大，所以按平台取不同的预算（见下方 shutdownBudget）：
//   - systemd 默认给 90 秒（官方部署单元还配了 Restart=always），
//     但真实停机时间直接等于用户感知的不可用时长，所以仍按秒级收紧；
//   - Windows 只有约 5 秒：SCM 的 WaitToKillServiceTimeout 默认 5000ms，
//     控制台关窗口也是同一量级。原来的 3s+1.5s+0.5s=5.0s 正好踩线、
//     零余量 —— 在 Windows 上会把「刚好来得及的优雅关闭」变成
//     「收到 Stop 后超时被 TerminateProcess」，日志队列丢一部分。
const (
	// 等在途请求收尾的上限
	shutdownHTTPTimeout = 3 * time.Second
	// 等日志队列写完的上限（见 relay.LogWriter.Close）
	shutdownFlushTimeout = 1500 * time.Millisecond
	// 给「请求头还没收完」的连接留的时间，见下面的 connState 说明
	shutdownHeaderGrace = 500 * time.Millisecond
)

// windowsShutdownBudget 是 Windows 下的对应三项。
//
// 留出 1.2 秒余量给进程退出本身（SCM 从收到 Stopped 到真正回收还要时间）。
// 3.8s 的总账：http 2.2s + flush 1.3s + header grace 0.3s。
// 数字不是拍的：Windows 上 WaitToKillServiceTimeout 默认 5000ms，
// 拿满 5.0s 就等于每次都踩在边界上。
const (
	windowsShutdownHTTPTimeout  = 2200 * time.Millisecond
	windowsShutdownFlushTimeout = 1300 * time.Millisecond
	windowsShutdownHeaderGrace  = 300 * time.Millisecond
)

// shutdownBudget 返回当前平台的三项退出预算。
func shutdownBudget() (httpTimeout, flushTimeout, headerGrace time.Duration) {
	if runtime.GOOS == "windows" {
		return windowsShutdownHTTPTimeout, windowsShutdownFlushTimeout, windowsShutdownHeaderGrace
	}
	return shutdownHTTPTimeout, shutdownFlushTimeout, shutdownHeaderGrace
}

func main() {
	// 由 service 包决定托管形态：Linux 走信号（systemd / 终端），
	// Windows 由 SCM 启动时走服务协议，否则走控制台信号。
	// 上层只看到「ctx 被取消 = 该收尾了」这一件事。
	if err := service.Run(serviceName, run); err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
}

// serviceName 必须与 SCM 里注册的服务名一致（deploy/install.ps1 用同一个）。
// 不一致时 svc.Run 会在启动阶段返回 ERROR_SERVICE_NOT_IN_EXE / 1060，
// 表现为「服务装上了但一启动就停」。
const serviceName = "llm-relay"

// run 是进程主体。ctx 由托管方提供：取消即表示托管方要求停止。
func run(ctx context.Context) error {
	explicitConfig := envOr("CONFIG_PATH", "")
	defaultCfg := defaultConfigPath()
	configPath := flag.String("config", defaultCfg, "配置文件路径")
	flag.Parse()
	if *configPath != defaultCfg {
		explicitConfig = *configPath
	}

	// 显式指定的配置文件不存在时要**报错**，不能沿用 config.Load 的
	// 「不存在就用默认值」—— 那是为「没打算用配置文件」的场景准备的。
	// 用户写了 -config D:\x\config.yaml 却拼错路径时，静默回落会让
	// 服务用内置默认值连一个不存在的数据库，排查方向完全错。
	if explicitConfig != "" {
		if _, err := os.Stat(explicitConfig); err != nil {
			return fmt.Errorf("配置文件不可用: %w", err)
		}
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	logger, logOut, err := newLogger(cfg.Log)
	if err != nil {
		return err
	}
	// 日志输出跟着进程走：正常退出时关掉它（Windows 上文件句柄不放，
	// 下一次更新替换/删日志文件就会被拒）。
	defer logOut.Close()
	slog.SetDefault(logger)

	// 清理上一次更新/回滚留下的「挪开的备份」。
	//
	// 必须在启动早期做：那些文件在上一个进程还活着时是运行中的映像、
	// 删不掉，此刻已经可以删了。不清理的话它们会随每次更新累积。
	// 失败不影响启动 —— 它们是残留物，不是运行必需。
	if exe, err := update.SelfPath(); err == nil {
		if n := update.CleanupStaleBackups(exe); n > 0 {
			logger.Info("已清理上一次更新留下的残留备份", "count", n)
		}
	}

	// ---- 加密主密钥 ----
	cipher, err := secure.NewCipher(cfg.Security.Secret)
	if err != nil {
		return startupFailure(logger, fmt.Errorf("初始化加密模块失败: %w", err))
	}
	if api.UsingDefaultSecret(cfg.Security.Secret) {
		logger.Warn("正在使用默认加密密钥，渠道密钥的加密形同虚设；请通过 RELAY_SECRET 环境变量覆盖。" +
			"管理后台首页也会持续提示这一点")
	}

	// ---- 数据库 ----
	//
	// 连接 + 迁移 + 种子 + 外键放在带重试的包装里：Windows 服务与
	// PostgreSQL 都由 SCM 并行启动，开机时本进程可能先于数据库就绪
	// （实测 2026-10-23：开机 7 秒后以退出码 1 终止，SCM 7023）。
	// 判定与预算见 startup.go。
	//
	// ctx 传进去是为了「SCM 在等待期间要求停止」时能立刻放弃，
	// 而不是把 30 秒的重试窗口拖满。
	st, err := openStoreWithRetry(ctx, cfg, logger)
	if err != nil {
		return startupFailure(logger, err)
	}

	// ---- 转发内核 ----
	// 渠道运行期状态（冷却与在途计数）由 Router 与 Service 共享，
	// 这样「选定渠道」和「转发出去」看到的是同一份事实。
	state := relay.NewChannelState()
	router := relay.NewRouter(st.DB(), cipher)
	router.SetLogger(logger)
	router.SetChannelState(state)
	svc := relay.NewService(st.DB(), router, relay.Options{
		MaxRetries:       cfg.Relay.MaxRetries,
		FirstByteTimeout: cfg.Relay.FirstByteTimeout,
		UpstreamTimeout:  cfg.Relay.UpstreamTimeout,
		// 故障转移到同一台上游时的等待（见 relay/backoff.go）
		RetrySameUpstreamDelay: cfg.Relay.RetrySameUpstreamDelay,
		InjectStreamUsage:      true,
	}, logger)
	svc.SetChannelState(state)
	// 出站代理：渠道（或某个模型）指定走哪个代理时，由它按 id 取配置。
	// 停用的代理在这里被判为不可用 —— 转发器收到「不可用」会直接让请求失败，
	// 而不是回退直连：用户配代理往往就是为了不让请求从本机 IP 出去。
	svc.SetProxyResolver(func(id uint) (proxy.Config, error) {
		var p model.Proxy
		if err := st.DB().First(&p, id).Error; err != nil {
			// 与「停用」「解不开」分开报：三种情况的下一步动作完全不同
			return proxy.Config{}, fmt.Errorf("不存在")
		}
		if !p.Enabled {
			return proxy.Config{}, fmt.Errorf("已被停用")
		}
		return proxy.FromEntity(p, cipher)
	})
	// 实时推送：看板数值与请求日志由 WebSocket 主动推给前端，
	// 前端只更新变化的那几个数字，不重绘整页
	live := api.NewLiveHub(logger)
	gate := relay.NewConcurrencyGate(cfg.Relay.MaxConcurrency)
	rateLimiter := relay.NewRateLimiter()
	logs := relay.NewLogWriterWithClientMap(st.DB(), 2048, logger, relay.ClientMapOptions{
		Limit: cfg.Relay.ClientMapLimit,
		TTL:   cfg.Relay.ClientMapTTL,
	})
	// 注意这里**没有** defer logs.Close()：关闭要等队列写完，而 defer 是在
	// run() 返回时才跑，那时已经过了优雅关闭的预算。收尾统一放在下面
	// logs.CloseAndFlush(...)，给它一个明确的上限。

	// 价格目录只取编译期内嵌快照，不读取旧 settings 副本或运行时更新。
	priceCatalog := pricing.NewCatalogStore(nil)
	priceEngine := pricing.NewEngine(st.DB(), 5*time.Minute)

	// ---- 响应缓存（2026-11 P3）----
	//
	// 全局开关关闭时不装配（Deps.Cache 为 nil，缓存相关路径全部空转）：
	// 「功能存在但关闭」与「功能开启但没有条目」是两种状态，nil 让前者
	// 在装配层就可见。生效还要密钥自己勾「参与缓存」—— 总闸 + 密钥开关
	// 双层确认，误伤面最小。
	var respCache *relaycache.Cache
	if cfg.Relay.Cache.Enabled {
		respCache = relaycache.New(
			cfg.Relay.Cache.TTL,
			cfg.Relay.Cache.MaxEntries,
			int64(cfg.Relay.Cache.MaxTotalMB)<<20,
		)
		logger.Info("响应缓存已启用",
			"ttl", cfg.Relay.Cache.TTL.String(),
			"max_entries", cfg.Relay.Cache.MaxEntries,
			"max_total_mb", cfg.Relay.Cache.MaxTotalMB,
			"max_response_kb", cfg.Relay.Cache.MaxResponseKB,
		)
	}

	// ---- 版本更新 ----
	//
	// binary 形态（install.sh 安装的官方产物）由进程原子替换自身可执行文件，
	// systemd 的 Restart=always 负责拉起新版本；source 形态只提示、不能自更新。
	// cipher 传给更新服务：代理管理里勾选「用于自动更新」的代理，密码由它解开。
	updateSvc := update.NewService(st.DB(), logger, cipher)
	logger.Info("版本更新功能已就绪",
		"version", version.Version,
		"build_type", version.BuildType,
		"can_apply", version.IsRelease(),
	)

	gin.SetMode(ginMode(cfg.Server.Mode))
	engine := gin.New()
	engine.Use(gin.Recovery(), requestLogger(logger))
	// 可信反向代理：管理台登录限流按客户端 IP 计数，而经反代部署时
	// 请求的远端地址是代理本身 —— Gin 只有对可信来源才会采信
	// X-Forwarded-For，否则攻击者伪造该头部就能让每个请求都像新 IP，
	// 把限流绕成摆设（默认值与校验见 config.ServerConfig.TrustedProxies）
	if err := engine.SetTrustedProxies(cfg.Server.TrustedProxies); err != nil {
		return fmt.Errorf("配置可信代理失败: %w", err)
	}

	// 「重启以应用更新」的触发点：API 层只置位（非阻塞），
	// 具体走无感交接还是退出让 systemd 拉起，由下面的主循环决定 ——
	// 那需要监听套接字和进程生命周期，API 层两样都没有。
	// 用 sync.Once 包一层：连点两次「立即重启」不该触发两次交接。
	restartCh := make(chan struct{})
	var restartOnce sync.Once
	requestRestart := func() { restartOnce.Do(func() { close(restartCh) }) }

	// 自动无感交接（2026-12-30）：更新/回滚替换完可执行文件后，由更新服务
	// 回调这里发起与「立即重启」同一套交接，用户不必再手动点一次。
	//
	// 为什么单独一条通道、而不是复用 restartCh：手动重启失败时按老路退出
	// （更新必须落地，宁可中断一次）；自动交接失败时必须让老进程**继续服务**
	// （没人盯着，不能因为一次失败的切换把正在服务的进程退掉），所以结果要回传。
	autoHandoffCh := make(chan chan error, 1)
	autoHandoff := func(ctx context.Context) error {
		res := make(chan error, 1)
		select {
		case autoHandoffCh <- res:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-res:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// 只在支持无感交接的环境注入：Windows / 非 systemd 下没有自动交接可言，
	// 保持「更新完提示手动重启」（退出重启会中断业务，且新版本启动即崩会成崩溃循环）。
	if upgrade.Supported() {
		updateSvc.SetAutoHandoff(autoHandoff)
	}

	// SIGUSR2：供 deploy/install.sh 升级部署时触发无感交接（没有管理台凭据
	// 也能用）。只在支持无感交接的环境响应 —— 其它情况（终端直接运行）
	// 收到 SIGUSR2 如果跟着走「退出让托管方拉起」会把进程直接退掉。
	stopReload := watchReloadSignal(func() {
		if !upgrade.Supported() {
			logger.Info("收到 SIGUSR2，但当前环境不支持无感交接，已忽略", "reason", upgrade.UnsupportedReason())
			return
		}
		logger.Info("收到 SIGUSR2（部署升级触发），开始无感交接")
		requestRestart()
	})
	defer stopReload()

	srv := api.New(&api.Deps{
		Config:  cfg,
		Store:   st,
		Cipher:  cipher,
		Router:  router,
		Service: svc,
		Logs:    logs,
		Pricing: priceEngine,

		RateLimiter: rateLimiter,
		Gate:        gate,
		Live:        live,
		Logger:      logger,

		// 版本更新：Update 提供检测 / 应用 / 回滚的全套服务
		Update: updateSvc,
		// 重启触发点：只置位，切换方式由主循环决定（见上面 restartCh）
		RequestRestart: requestRestart,
		// 参考价库：定价页「从参考价库填充」的建议价源。下载走 Update 的
		// 代理与目标校验（FetchFile），内嵌快照兜底 —— 管理台离线也能搜
		Catalog: priceCatalog,
		// 响应缓存：全局总闸关闭时为 nil（合法形态，全部路径 nil 安全）
		Cache: respCache,
		// State 之前被清出过 Deps（「没有读取方，是路由分析页的残留」）。
		// 现在读它的地方回来了：渠道列表把运行期状态（冷却剩余/连击/在途）
		// 并进响应，让「熔断早已生效但谁也看不见」变成看得见 ——
		// 与 Router、Service 持有的是同一份实例，不存在第二份事实
		State: state,
	})
	srv.Register(engine)

	// connState 记录「已连接但请求头还没收完」的连接，退出时用来避免白等 5 秒。
	//
	// 为什么需要它：Go 的 http.Server.Shutdown 会等所有非空闲连接结束，而它对
	// StateNew（连上了、请求头还没读完）的连接有一条特判（golang/go#22682）：
	// 只有连接存在超过 **5 秒**才把它当作空闲关掉。浏览器的预连接（preconnect）
	// 恰好就是这种连接 —— TCP 握手完成、一个字节都没发。于是每次重新部署
	// （更新替换二进制后重启服务），Shutdown 都被它拖满 5 秒才能退干净。
	//
	// 实测（.shots/exp-shutdown.sh，五种连接各测一次）：
	//   空闲          → 进程退出 1565ms
	//   新建连接(1s)  → 5414ms   ← 就是这条
	//   同样的连接但存在 8s → 522ms（过了那 5 秒特判，Go 直接关掉它）
	//   WebSocket     → 741ms（握手后连接被 hijack，Shutdown 本来就不等它）
	// 注意最后一条：锅不在实时推送的长连接上，虽然它是最像嫌疑犯的那个。
	conns := &newConnTracker{conns: make(map[net.Conn]struct{})}

	httpSrv := &http.Server{
		Addr:              cfg.Server.Addr(),
		Handler:           engine,
		ReadHeaderTimeout: 20 * time.Second,
		ConnState: func(c net.Conn, st http.ConnState) {
			switch st {
			case http.StateNew:
				conns.track(c)
			default:
				// Active（请求已进处理器）/ Idle（等下一个请求）/
				// Hijacked（WebSocket）/ Closed 都不再是「占着不放的新连接」
				conns.untrack(c)
			}
		},
	}

	// ctx 由托管方提供（service.Run）：Linux 上来自 SIGTERM/Ctrl-C，
	// Windows 服务形态下来自 SCM 的 Stop/Shutdown 请求。
	// 这里不再自己 signal.NotifyContext —— 两处各接一次的话，
	// Windows 服务下 SCM 的请求会没人理，进程只能被 TerminateProcess。

	// 后台循环挂在 bgCtx 上，而不是 ctx：无感交接时只停循环、不停 HTTP ——
	// 排空期间老进程还要把手上的对话跑完（见下面 restartCh 分支）。
	// 托管方要求停止时两者一起取消，行为与以前一致。
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()

	// 推送循环跟着进程生命周期走：退出时 bgCtx 结束，两个 goroutine 自行收尾
	srv.StartLive(bgCtx)

	// 密钥限流窗口的定期回收 + 日志保留期的自动清理，都跟着进程生命周期走；
	// 渠道状态（冷却条目）同样挂上回收 —— 它的 map 只在被动访问时清理，
	// 删除的渠道会留永久残余
	rateLimiter.StartSweeper(bgCtx, 10*time.Minute)
	state.StartSweeper(bgCtx, 10*time.Minute)
	srv.StartRetentionLoop(bgCtx)

	// 版本检测同理：服务端每 5 分钟自己查一次发布源，结果写进更新服务的缓存。
	// 原先只在打开版本面板时检测，于是「有没有新版本」在没人打开面板时
	// 永远没有答案（见 update.BackgroundCheckInterval 的说明）。
	updateSvc.StartCheckLoop(bgCtx, update.BackgroundCheckInterval)

	// 监听套接字：无感交接时由老进程交过来（见 internal/upgrade）。
	// 拿到继承的套接字就**不能**再 bind —— 端口正在老进程手里，
	// 重复 bind 会 EADDRINUSE，交接当场失败。
	ln, inherited, err := openListener(cfg.Server.Addr(), logger)
	if err != nil {
		return err
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("LLM Relay 已启动",
			"addr", cfg.Server.Addr(),
			"version", version.Version,
			"mode", cfg.Server.Mode,
		)
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// 就绪上报，两件事一起做：
	//   · systemd 的 Type=notify 单元要收到 READY=1 才把服务标成 active，
	//     否则启动超时会被判失败；
	//   · 交接出来的子进程要告诉父进程「我已经能服务了，你可以放手」。
	// 子进程跳过 READY=1：它此刻还不是 systemd 的主进程，报了也会被忽略
	// （NotifyAccess=main），MAINPID= 那条由父进程发。
	if !inherited {
		upgrade.NotifyReady()
	}
	if err := upgrade.NotifyChildReady(); err != nil {
		logger.Warn("通知老进程就绪失败", "err", err)
	}

	for {
		select {
		case err := <-errCh:
			return err
		case <-ctx.Done():
			logger.Info("收到停止请求，开始优雅关闭", "os", runtime.GOOS)
			bgCancel()
			// 退出预算按平台取：Windows 的停机宽限只有约 5 秒，
			// 用 Linux 的 5.0s 会踩线被强杀（见常量处的说明）。
			httpTimeout, flushTimeout, headerGrace := shutdownBudget()
			stopServing(httpSrv, conns, logs, headerGrace, httpTimeout, flushTimeout, logger)
			logger.Info("已退出")
			return nil
		case <-restartCh:
			bgCancel()
			if err := handoff(ln, logger); err == nil {
				// 新进程已经接手新连接：这里只负责把手上的请求跑完。
				// 排空上限是分钟级（一次对话本来就可能跑几分钟），而这段时间
				// 服务由新进程提供，老进程多留一会儿不影响任何人。
				stopServing(httpSrv, conns, logs, shutdownHeaderGrace, cfg.Update.DrainTimeout, 5*time.Second, logger)
				logger.Info("排空完成，老进程退出（服务由新进程继续提供）")
				return nil
			}
			// 退回老路：立刻退出，由 systemd 的 Restart=always 用新二进制拉起。
			// 这里**不排空** —— 老进程还占着端口，多等一秒就多一秒没人服务。
			code := api.RestartExitCode()
			logger.Info("按传统方式重启以应用更新", "exit_code", code)
			time.Sleep(200 * time.Millisecond)
			os.Exit(code)
			return nil
		case resCh := <-autoHandoffCh:
			err := handoff(ln, logger)
			resCh <- err
			if err != nil {
				// 交接未完成：老进程继续服务（后台循环不取消），
				// 更新任务会提示「可稍后手动重启生效」。
				logger.Warn("自动无感交接未完成，老进程继续服务", "err", err)
				continue
			}
			bgCancel()
			stopServing(httpSrv, conns, logs, shutdownHeaderGrace, cfg.Update.DrainTimeout, 5*time.Second, logger)
			logger.Info("排空完成，老进程退出（服务由新进程继续提供）")
			return nil
		}
	}
}

// handoffTimeout 是等新进程就绪的上限。
//
// 新进程要重连数据库、跑迁移，正常在一秒内完成；30 秒是留给
// 「数据库正好慢一下」的余量。超过这个时间说明它大概率起不来，
// 继续等只会让用户点了更新之后长时间看不到任何反应。
const handoffTimeout = 30 * time.Second

// openListener 返回要服务的监听器。
//
// 第二个返回值表示「这是老进程交接过来的套接字」：调用方据此跳过 READY=1
// （它还不是 systemd 的主进程，见调用处）。
func openListener(addr string, logger *slog.Logger) (net.Listener, bool, error) {
	if ln, ok := upgrade.InheritedListener(); ok {
		logger.Info("接续老进程交过来的监听套接字，开始服务", "addr", addr)
		return ln, true, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, false, err
	}
	return ln, false, nil
}

// handoff 尝试无感交接：新进程接手监听套接字并开始服务。
//
// 返回 nil 表示新进程已接手，调用方可以开始排空（之后只负责把在途请求
// 跑完再退出）。任何一步失败都返回原因：手动重启路径据此退回「退出让
// systemd 拉起」的老路（更新必须落地）；自动交接路径据此让老进程继续
// 服务并把原因告诉更新任务（自动流程失败不能退掉正在服务的进程）。
func handoff(ln net.Listener, logger *slog.Logger) error {
	if reason := upgrade.UnsupportedReason(); reason != "" {
		logger.Info("本次更新无法无感交接，将按传统方式重启", "reason", reason)
		return errors.New(reason)
	}
	exe, err := update.SelfPath()
	if err != nil {
		logger.Warn("无法定位可执行文件，按传统方式重启", "err", err)
		return err
	}
	child, err := upgrade.Spawn(exe, ln, os.Args[1:], handoffTimeout)
	if err != nil {
		logger.Warn("新进程没有起来，老进程继续服务（本次更新未应用）", "err", err)
		return err
	}
	// 先把 systemd 的主进程身份交出去，再让老进程退出。
	// 顺序不能反：老进程一退，systemd 就按 cgroup 清理，
	// 那时还没换主进程的话新进程会被一起杀掉。
	if err := upgrade.NotifyMainPID(child.Pid); err != nil {
		logger.Warn("移交 systemd 主进程身份失败，终止新进程并按传统方式重启", "err", err)
		_ = child.Kill()
		return err
	}
	logger.Info("新进程已接手，老进程开始排空在途请求", "child_pid", child.Pid)
	return nil
}

// stopServing 停止接受新连接、等在途请求收尾，然后冲刷日志队列。
//
// httpTimeout 是「等在途请求」的上限，两个调用方给的量级差很远：
//   - 托管方要求停止时是秒级预算：Windows 的停机宽限只有约 5 秒，
//     Linux 上真实停机时间就等于用户感知的不可用时长；
//   - 无感交接时是分钟级：对话流本来就长，且服务此时由新进程提供。
func stopServing(httpSrv *http.Server, conns *newConnTracker, logs *relay.LogWriter, headerGrace, httpTimeout, flushTimeout time.Duration, logger *slog.Logger) {
	// 先叫醒那些「连上了但一个字节都没发」的连接，再 Shutdown。
	//
	// Shutdown 内部会关掉所有空闲连接，但它对 StateNew 的连接有 5 秒特判
	// （见上面 connState 的说明），所以这里不等它：给这些连接一个很短的窗口，
	// 让「马上要发请求」的客户端把请求头写完（读完请求头的连接会变成 Active，
	// Shutdown 就会正常等它），然后把仍然一声不吭的全部主动关掉 ——
	// 浏览器预连接属于后者，本来就没有请求要发，关掉不会有任何损失。
	//
	// 这个 grace 之所以短到 500ms：它每一毫秒都直接算进部署的停机时间里，
	// 而真实的请求不会「连上之后先愣半秒」——那半秒本来就是网络往返的一部分，
	// 由客户端发起请求时才开始计时。宁可少等，也不要每次部署都白停半秒。
	//
	// 没有任何这种连接时**一秒都不等**：这是常态（本机 curl、脚本调用都不会
	// 留下预连接），不该为一种少见情况让每次部署都白停半秒。
	//
	// 清理要一直做到 Shutdown 返回，不能只做一次：检查的这一刻没有预连接，
	// 不代表 Shutdown 期间不会有 —— 浏览器完全可能正好在部署那一瞬新开一条，
	// 而那种情况恰恰就是原来的 bug（白等 5 秒）。所以先按需等一个 grace，
	// 之后每隔一小段再扫一遍，直到 Shutdown 结束。
	shutdownDone := make(chan struct{})
	go func() {
		if conns.count() > 0 {
			time.Sleep(headerGrace)
			if n := conns.closeAll(); n > 0 {
				logger.Info("关闭尚未发出请求的连接", "count", n)
			}
		}
		for {
			select {
			case <-shutdownDone:
				return
			case <-time.After(200 * time.Millisecond):
				conns.closeAll()
			}
		}
	}()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		// 超时也要往下走：日志队列里还有没落库的记录，直接返回会连它一起丢。
		logger.Warn("优雅关闭未在预算内完成，继续收尾", "err", err)
	}
	close(shutdownDone)

	// 把日志队列里还没落库的记录写完再退。这个 defer 原本注册在 logs 创建处，
	// 而它只 close 通道、不等写完 —— 进程一退出，队列里剩下的请求日志就没了。
	// 队列上限 2048，必须在宽限期内做完，所以给它一个明确的上限。
	logs.CloseAndFlush(flushTimeout, logger)
}

// newConnTracker 记录「已连接但请求头还没收完」的连接。
//
// 这批连接是 Shutdown 里唯一会白等 5 秒的东西（见 main 里 connState 的说明），
// 所以单独盯住它们、退出时主动关掉。
type newConnTracker struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func (t *newConnTracker) track(c net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.conns[c] = struct{}{}
}

func (t *newConnTracker) untrack(c net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.conns, c)
}

// count 返回当前仍在等待请求头的连接数。
func (t *newConnTracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

// closeAll 关掉所有仍在等待请求头的连接，返回关掉的数量。
func (t *newConnTracker) closeAll() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for c := range t.conns {
		// 关闭失败无需处理：连接可能刚好在关它之前自己断了，
		// 那种情况下它已经从 ConnState 里被 untrack 掉，目的已经达到
		_ = c.Close()
		delete(t.conns, c)
		n++
	}
	return n
}

// newLogger 按配置构造日志器，并交回它写死的输出以便退出时关闭。
//
// 输出位置由 config.Log.File 决定：空 = stdout（Linux/systemd 形态，日志
// 由 journald 收），非空 = 直接写文件（Windows 服务形态，SCM 不接管 stdout）。
//
// 返回 error 而不是吞掉：日志文件打不开时服务**不该假装正常启动** ——
// 一个没有日志的服务在出事时等于瞎的，还不如启动就失败、让安装器报出来。
func newLogger(cfg config.LogConfig) (*slog.Logger, io.WriteCloser, error) {
	level := slog.LevelInfo
	switch cfg.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	out, err := config.OpenLogWriter(cfg.File, cfg.MaxSizeMB)
	if err != nil {
		return nil, nil, err
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Format == "json" {
		return slog.New(slog.NewJSONHandler(out, opts)), out, nil
	}
	return slog.New(slog.NewTextHandler(out, opts)), out, nil
}

func requestLogger(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		logger.Debug("http",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"cost", time.Since(start).Round(time.Millisecond).String(),
		)
	}
}

func ginMode(mode string) string {
	if mode == "debug" {
		return gin.DebugMode
	}
	return gin.ReleaseMode
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
