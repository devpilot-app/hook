package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	adapterspkg "github.com/devpilot-app/hook/internal/adapters"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
	directengine "github.com/devpilot-app/hook/internal/direct"
	"github.com/devpilot-app/hook/internal/event"
	"github.com/devpilot-app/hook/internal/gateway"
	"github.com/devpilot-app/hook/internal/localnet"
	"github.com/devpilot-app/hook/internal/queue"
	"github.com/devpilot-app/hook/internal/relayclient"
)

func runServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir string
	var foreground bool
	pathsFlag(fs, &dir)
	fs.BoolVar(&foreground, "foreground", false, "run in the foreground (used by the service manager; currently always foreground)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	_ = foreground

	paths, err := resolvePaths(dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cfg, err := config.Load(paths)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if cfg.EnsureIdentity() {
		if err := cfg.Save(paths); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	token, err := config.LoadOrCreateToken(paths)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	wal, err := queue.Open(paths.WALPath(), queue.Options{})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer wal.Close()

	reg := event.NewRegistry()
	// tool_use_id ↔ 审批的关联索引：gateway 记账、janitor 清扫，同一实例。
	calls := event.NewCallIndex(0)
	callsTTL := time.Duration(cfg.ApprovalTimeout)*time.Second + 10*time.Minute
	adapters := adapterspkg.All()
	adapters[wire.AgentOpenCode] = adapterspkg.OpenCode()
	adapters[wire.AgentPi] = adapterspkg.Pi()
	logger := slog.New(slog.NewTextHandler(stderr, nil))

	// brew 升级只换二进制、不重跑 install:hooks 文件里旧的超时(300s)会
	// 让 30 分钟等待窗失效。启动时幂等重写自愈;失败只警告,不阻塞 serve。
	selfHealHooks(cfg, stderr)

	hostInfo := agent.NewHostInfoProvider()

	var publisher gateway.Publisher
	var relay *relayclient.Client
	// directEngine 是 P2P 直连引擎（Stage 3）：已配对且未显式关闭时启用。
	// 生命周期：Start 挂在 ctx 上，进程退出经 ctx.Done/Stop 收敛。
	var engine *directengine.Engine
	if cfg.RelayURL != "" && cfg.DaemonCredential != "" {
		if !cfg.DisableDirect {
			engine = directengine.NewEngine(directengine.Options{
				DaemonID:        cfg.DaemonID,
				SSHPort:         cfg.SSHPort,
				Logger:          logger,
				SSHFingerprints: agent.ReadSSHFingerprints,
			})
		}
		relayCfg := relayclient.Config{
			RelayURL:   cfg.RelayURL,
			Credential: cfg.DaemonCredential,
			DaemonID:   cfg.DaemonID,
			WAL:        wal,
			Registry:   reg,
		}
		if engine != nil {
			relayCfg.OnP2PSignal = engine.HandleOffer
			relayCfg.OnFeatures = engine.SetSTUNServers
		}
		relay, err = relayclient.New(relayCfg)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		publisher = relay
		// answer 出站线（引擎 HandleOffer 经此回 answer）——Stage 3 漏接，
		// 真机首验实证 answer 静默丢弃（direct: no signal sender wired）
		if engine != nil {
			engine.SetSendSignal(relay.SendSignal)
		}
	}

	timeout := time.Duration(cfg.ApprovalTimeout) * time.Second
	gw, err := gateway.New(gateway.Params{
		Addr:                   fmt.Sprintf("127.0.0.1:%d", cfg.GatewayPort),
		Token:                  token,
		DaemonID:               cfg.DaemonID,
		ApprovalTimeout:        timeout,
		ToolEventInterval:      time.Duration(cfg.ToolEventInterval) * time.Second,
		ApprovalMode:           config.ApprovalMode(cfg.ApprovalMode),
		DisableAnswerQuestions: cfg.DisableAnswerQuestions,
		Adapters:               adapters,
		Registry:               reg,
		Calls:                  calls,
		WAL:                    wal,
		Publisher:              publisher,
		HostInfo:               hostInfo.Get,
		ExtraStatus: func() map[string]any {
			if relay == nil {
				return map[string]any{"relay_configured": false}
			}
			out := map[string]any{"relay_configured": true, "relay": relay.Status()}
			if engine != nil {
				out["direct"] = engine.Status()
			}
			return out
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// macOS 本地网络隐私授权:serve 是长驻进程,启动时主动触发系统弹窗
	// (TN3179 手法:对链路本地地址 UDP connect,不产生流量)。install 收尾
	// 会自动拉起 serve,弹窗因此出现在安装现场而不是第一次打洞时;已允许/
	// 已拒绝的身份系统不弹,等价于每身份最多一次。DisableDirect 时 daemon
	// 永不做局域网操作,不打扰用户。
	if !cfg.DisableDirect {
		go localnet.RequestOnStart(ctx, logger)
	}

	go janitor(ctx, reg, gw, callsTTL)

	// 二进制自愈:磁盘上的可执行文件被升级替换时主动退出(非零码),交给
	// launchd/systemd 拉起新二进制。brew 升级只换文件不重跑 install,没有
	// 这道自愈 daemon 会一直跑旧版本。
	healed := make(chan struct{}, 1)
	go watchBinaryChange(ctx, serveExecutablePath(), logger, healed)

	// daemon 稳定副本的换代通道:plist 指向 Paths.DaemonPath() 后,自身
	// 文件无人改写(binaryheal 退化为保险),升级检测改盯「安装源」
	// (config 记录的上次源路径优先,候选探测兜底),有新字节先原子覆写
	// 稳定副本再退出——launchd 同路径重启,本地网络授权跟路径走不重弹
	// (2026-12-16 spike E1–E3)。
	go watchDaemonSource(ctx, paths, cfg.DaemonSourcePath, serveExecutablePath(), logger, healed)

	// 云元数据公网 IP 探测(仅云服务器;darwin 平台闸直接返回)。后台跑:
	// 审批路径的 HostInfo.Get 只读缓存,永不等待网络。
	go hostInfo.RefreshPublicIP(ctx, logger)

	if engine != nil {
		if err := engine.Start(ctx); err != nil {
			fmt.Fprintf(stderr, "warning: direct engine failed to start: %v\n", err)
		}
		defer engine.Stop()
	}

	errCh := make(chan error, 2)
	go func() { errCh <- gw.ListenAndServe(ctx) }()
	if relay != nil {
		go func() { errCh <- relay.Run(ctx) }()
	}

	select {
	case <-ctx.Done():
		fmt.Fprintln(stdout, "shutting down...")
		return 0
	case <-healed:
		fmt.Fprintln(stdout, "binary changed on disk — exiting for upgrade restart...")
		// 先停 ctx 让 gateway/relay/engine 走各自的收尾路径,再以非零码退出
		// (launchd KeepAlive SuccessfulExit=false 只重启非零退出)。
		stop()
		time.Sleep(200 * time.Millisecond) // 给监听/上行一拍收尾窗口
		return exitBinaryChanged
	case err := <-errCh:
		if err == nil {
			return 0
		}
		// 端口被占用时退回随机端口，并把实际端口写回配置。
		if isAddrInUse(err) {
			fmt.Fprintf(stderr, "port %d in use, falling back to a random port\n", cfg.GatewayPort)
			return serveOnRandomPort(ctx, cfg, paths, token, wal, reg, calls, adapters, publisher, hostInfo, timeout, stdout, stderr, stop, healed)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
}

// serveOnRandomPort 是端口冲突时的退化路径。stop 与 healed 由调用方传入:
// 退化路径同样是长驻服务,二进制自愈必须在这里也生效(2026-12-11 goroutine
// dump 实证:端口被占的 daemon 收到自愈信号后无人监听,永远跑旧二进制)。
func serveOnRandomPort(
	ctx context.Context, cfg *config.Config, paths config.Paths, token string,
	wal *queue.WAL, reg *event.Registry, calls *event.CallIndex,
	adapters map[wire.Agent]agent.Adapter,
	publisher gateway.Publisher, hostInfo *agent.HostInfoProvider,
	timeout time.Duration, stdout, stderr io.Writer,
	stop context.CancelFunc, healed <-chan struct{},
) int {
	gw, err := gateway.New(gateway.Params{
		Addr:                   "127.0.0.1:0",
		Token:                  token,
		DaemonID:               cfg.DaemonID,
		ApprovalTimeout:        timeout,
		ToolEventInterval:      time.Duration(cfg.ToolEventInterval) * time.Second,
		ApprovalMode:           config.ApprovalMode(cfg.ApprovalMode),
		DisableAnswerQuestions: cfg.DisableAnswerQuestions,
		Adapters:               adapters,
		Registry:               reg,
		Calls:                  calls,
		WAL:                    wal,
		Publisher:              publisher,
		HostInfo:               hostInfo.Get,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	errCh := make(chan error, 1)
	go func() { errCh <- gw.ListenAndServe(ctx) }()

	// 等待监听完成，把实际端口写回配置，hook 子命令才能找到网关。
	deadline := time.Now().Add(2 * time.Second)
	for gw.Addr() == "127.0.0.1:0" || gw.Addr() == "" {
		if time.Now().After(deadline) {
			fmt.Fprintln(stderr, "timed out waiting for a random port to listen")
			return 1
		}
		select {
		case err := <-errCh:
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			return 0
		case <-time.After(20 * time.Millisecond):
		}
	}
	if _, portStr, err := net.SplitHostPort(gw.Addr()); err == nil {
		if port, err := strconv.Atoi(portStr); err == nil {
			cfg.GatewayPort = port
			if err := cfg.Save(paths); err != nil {
				fmt.Fprintf(stderr, "failed to write back gateway port: %v\n", err)
			} else {
				fmt.Fprintf(stdout, "gateway moved to 127.0.0.1:%d\n", port)
			}
		}
	}

	select {
	case <-ctx.Done():
		return 0
	case err := <-errCh:
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case <-healed:
		fmt.Fprintln(stdout, "binary changed on disk — exiting for upgrade restart...")
		stop()
		time.Sleep(200 * time.Millisecond)
		return exitBinaryChanged
	}
}

// selfHealHooks 启动时幂等重写 hooks 条目(brew 升级不重跑 install 的保险):
// 内容与 install 产物一致,无变化时不落盘。找不到稳定可执行文件
// (从版本目录直接运行)或目标文件损坏时只警告,不阻塞 serve。
func selfHealHooks(cfg *config.Config, stderr io.Writer) {
	exe, err := findStableExecutable()
	if err != nil {
		fmt.Fprintf(stderr, "warning: skipping hooks self-heal: %v\n", err)
		return
	}
	mode := config.ApprovalMode(cfg.ApprovalMode)
	for _, name := range cfg.Agents {
		switch name {
		case "opencode", "pi":
			// 扩展文件形态(无 hooks 配置文件):opencode 按本机版本选择
			// 目录/API(升级 opencode 后自动迁代际);pi 固定单文件,内容
			// 随安装模式(闸门旗标)变化,同样幂等重写。
			var changed bool
			var err error
			var detail string
			if name == "opencode" {
				var variant openCodeVariant
				var path string
				changed, variant, path, err = installOpenCodePlugin(exe)
				detail = fmt.Sprintf("%s -> %s", variant, path)
			} else {
				changed, err = installPiExtension(exe, mode)
				if path, perr := piExtensionPath(); perr == nil {
					detail = " -> " + path
				}
			}
			switch {
			case err != nil:
				fmt.Fprintf(stderr, "warning: %s extension self-heal failed: %v\n", name, err)
			case changed:
				fmt.Fprintf(stderr, "refreshed %s extension (%s)\n", name, detail)
			}
		default:
			changed, err := installAgentHooks(name, exe, mode)
			if err != nil {
				fmt.Fprintf(stderr, "warning: hooks self-heal failed for %s: %v\n", name, err)
				continue
			}
			if changed {
				path, pathErr := agentConfigPath(name)
				if pathErr != nil {
					continue
				}
				fmt.Fprintf(stderr, "refreshed %s hooks (timeout %ds) -> %s\n",
					name, config.DefaultApprovalTimeoutSeconds+60, path)
			}
		}
	}
}

// janitor 周期清理：Registry 过期翻转 + CallIndex TTL/失联清扫（与
// Registry.Cleanup 同车次，300 tick 一次即可——索引稳态只有进行中的调用）。
func janitor(ctx context.Context, reg *event.Registry, gw *gateway.Server, callsTTL time.Duration) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	cleanup := 0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			reg.Expire(now)
			gw.SweepCalls(now, callsTTL)
			cleanup++
			if cleanup%300 == 0 {
				reg.Cleanup(now, 10*time.Minute)
			}
		}
	}
}

// isAddrInUse 用错误文本判断端口冲突，避免依赖各平台不同的 errno 常量。
func isAddrInUse(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "address already in use") ||
		strings.Contains(s, "only one usage of each socket address")
}

// statusURL 返回本机网关地址。
func statusURL(cfg *config.Config) string {
	return "http://127.0.0.1:" + strconv.Itoa(cfg.GatewayPort)
}
