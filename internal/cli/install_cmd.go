package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/localnet"
	"github.com/devpilot-app/hook/internal/service"
)

// 测试缝：install 会真实触碰 launchd / systemd，单测里替换成桩。
var (
	installService = service.Install
	lingerHint     = service.LingerHint
)

// detectCandidates 是自动探测的候选路径表(PATH 之外;launchd/systemd
// 拉起的进程与裸 zsh 环境 PATH 很窄)。键 = 二进制名(binaryName 的产出),
// 值 = 候选可执行路径。官方安装器落 ~/.local/bin 的(cagy/hermes)与
// Homebrew 默认前缀都收录。
var detectCandidates = map[string][]string{}

// binaryName 返回该 agent 的 CLI 二进制名(探测与展示用)。
// antigravity 的二进制是 agy(cask 装法),其余与 agent 名一致。
func binaryName(name string) string {
	if name == "antigravity" {
		return "agy"
	}
	return name
}

// detectInstalledAgents 探测本机已装的 CLI(PATH + 常见安装路径)。
// install 不带 --agent 时以此为安装面——装了哪个接哪个,一个都没装
// 回落 claude,codex(历史默认,README 的起步口径)。提成变量供测试替换。
var detectInstalledAgents = func() []string {
	var found []string
	for _, name := range agent.Names() {
		bin := binaryName(name)
		if _, err := exec.LookPath(bin); err == nil {
			found = append(found, name)
			continue
		}
		hit := false
		for _, p := range detectCandidates[bin] {
			if p == "" {
				continue
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				hit = true
				break
			}
		}
		if hit {
			found = append(found, name)
		}
	}
	return found
}

// autoRegisterService 尽力注册开机自启（launchd agent / systemd user
// unit）。App 配对卡片只教用户跑三条命令，`service install` 单独一步
// 会被漏掉（EC2 实锤），所以收编进 install：
//   - 成功：打一行确认，返回 nil；
//   - 失败且注册前有在跑的守护进程被打断未恢复
//     （RegisterError.WasLoaded=true）：向 stderr 显著报错并给出恢复
//     命令，返回非 nil 让 install 以非零退出——守护进程死了绝不能
//     装作无事发生继续打印「next: pair」；
//   - 其余失败（容器 / CI 等无服务管理器环境）：不算失败，只把提示
//     打到 stderr，返回 nil——`service install` 仍是逃生通道。
func autoRegisterService(exe, dir string, stdout, stderr io.Writer) error {
	err := installService(exe, dir)
	if err == nil {
		fmt.Fprintf(stdout, "registered auto-start service: %s\n", service.Path())
		if hint := lingerHint(); hint != "" {
			fmt.Fprintf(stdout, "note: %s\n", hint)
		}
		return nil
	}
	var regErr *service.RegisterError
	if errors.As(err, &regErr) && regErr.WasLoaded {
		fmt.Fprintf(stderr,
			"error: auto-start service registration failed (%v) — the daemon that was running before install is not restored; recover with `devpilot-hook service install`\n",
			regErr.Err)
		return err
	}
	fmt.Fprintf(stderr,
		"note: auto-start service not registered (%v) — run `devpilot-hook service install` later\n", err)
	return nil
}

// goos 是运行平台(测试缝:install 的本地网络说明行只在 darwin 打印)。
var goos = runtime.GOOS

// localnetSupported 与 doctor 的 localnet 行共用 localnet 包,测试可替换。
var localnetSupported = localnet.Supported

func runInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir, agentsFlag, modeFlag string
	pathsFlag(fs, &dir)
	// --agent 缺省 = 探测本机已装 CLI(装了哪个接哪个);全没装回落
	// claude,codex。显式列表仍完全支持。
	fs.StringVar(&agentsFlag, "agent", "", "agents to install (comma-separated: claude, codex, opencode, gemini, grok, antigravity, hermes, pi; default: auto-detect installed CLIs)")
	fs.StringVar(&modeFlag, "approval-mode", string(config.ApprovalModePermissionRequest), "approval mode: permission-request or pre-tool-use")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var agents []string
	if agentsFlag != "" {
		list, err := parseAgents(agentsFlag)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		agents = list
	} else {
		agents = detectInstalledAgents()
		if len(agents) == 0 {
			agents = []string{"claude", "codex"}
			fmt.Fprintln(stderr, "note: no supported agent CLI detected; installing hooks for claude, codex (use --agent to override)")
		} else {
			fmt.Fprintf(stdout, "detected agents: %s\n", strings.Join(agents, ", "))
		}
	}
	mode := config.ApprovalMode(modeFlag)
	if !mode.Valid() {
		fmt.Fprintf(stderr, "unknown approval mode: %s\n", modeFlag)
		return 2
	}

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
	cfg.EnsureIdentity()
	cfg.ApprovalMode = string(mode)
	cfg.Agents = agents
	if err := cfg.Save(paths); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if _, err := config.LoadOrCreateToken(paths); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	exe, err := findStableExecutable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	// 服务管理器必须指向状态目录下的**稳定真实文件**:macOS 本地网络授权
	// 按真实路径记账,Homebrew 符号链接会被解析到 Caskroom 版本目录,每次
	// 升级换路径必重弹(2026-12-16 spike E1–E3)。hooks 配置仍用 exe
	// (终端子进程自动放行,无隐私问题)。
	daemonExe, err := ensureStableDaemonCopy(exe, paths)
	if err != nil {
		// 复制失败不阻塞安装:回退到旧形态(安装源路径),只是升级会重弹
		fmt.Fprintf(stderr, "note: daemon stable copy failed (%v) — the service will track the install path directly\n", err)
		daemonExe = exe
	} else {
		// 记录本次安装的真实源路径:serve 的换代 watcher 只盯它,
		// 防止并存的其他安装形态(brew / install.sh)互相劫持当源。
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			cfg.DaemonSourcePath = resolved
		} else {
			cfg.DaemonSourcePath = exe
		}
	}
	// 上面补了 daemon_source_path,这里补一次落盘(与首次 Save 幂等)
	if err := cfg.Save(paths); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	// 弹窗说明必须打在注册服务**之前**:daemon 重启后 1–3 秒内系统弹窗就
	// 会出现,说明要先在屏幕上。为何弹/为何需要 Direct Link,一句话说清。
	if goos == "darwin" && !cfg.DisableDirect && localnetSupported() {
		fmt.Fprintf(stdout, "note: macOS will show a Local Network permission prompt for the devpilot-hook daemon — choose \"Allow\".\n"+
			"  Direct Link uses it to reach this Mac from your iPhone when both are on the same Wi-Fi.\n"+
			"  If missed: System Settings > Privacy & Security > Local Network.\n")
	}

	for _, name := range agents {
		if name == "opencode" || name == "pi" {
			// 扩展文件形态(无 hooks 配置文件):opencode 按本机版本选择
			// 目录与 API 形态(0.x 与 2.x 不兼容);pi 固定单文件。
			var changed bool
			var detail string
			var err error
			if name == "opencode" {
				var variant openCodeVariant
				var path string
				changed, variant, path, err = installOpenCodePlugin(exe)
				if err == nil {
					detail = fmt.Sprintf("%s%s -> %s", variant, openCodeVariantNote(variant), path)
				}
			} else {
				var path string
				changed, err = installPiExtension(exe, mode)
				if err == nil {
					path, _ = piExtensionPath()
					detail = "extension -> " + path
				}
			}
			if err != nil {
				fmt.Fprintf(stderr, "failed to install %s extension: %v\n", name, err)
				return 1
			}
			switch {
			case changed:
				fmt.Fprintf(stdout, "installed %s %s\n", name, detail)
			default:
				fmt.Fprintf(stdout, "%s extension already up to date %s\n", name, detail)
			}
			continue
		}
		changed, err := installAgentHooks(name, exe, mode)
		if err != nil {
			fmt.Fprintf(stderr, "failed to install %s hooks: %v\n", name, err)
			return 1
		}
		path, err := agentConfigPath(name)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		switch {
		case changed:
			fmt.Fprintf(stdout, "installed %s hooks -> %s\n", name, path)
		default:
			fmt.Fprintf(stdout, "%s hooks already up to date -> %s\n", name, path)
		}
		// 闸门型 agent(gemini/grok/hermes)的 pre-tool-use 模式要求以免确认
		// 参数启动,安装时把这句话说清楚——不说,用户会以为拦截没生效。
		// folder-trust 型(grok)补一句信任提示:未信任目录自家 hooks 静默
		// 跳过,不说用户只会看到「手机没反应」。
		if prof, ok := agent.Lookup(name); ok {
			if wantsGate(prof, mode) && prof.LaunchHint != "" {
				fmt.Fprintf(stdout, "gate mode: launch %s with `%s` so DevPilot is the only gate\n", name, prof.LaunchHint)
			}
			if name == "grok" {
				fmt.Fprintf(stdout, "grok folder trust: run `/hooks-trust` (or launch with `--trust`) in each project folder, or its hooks are silently skipped\n")
			}
		}
	}

	if err := autoRegisterService(daemonExe, dir, stdout, stderr); err != nil {
		// 打断了在跑的守护进程且未恢复:上面已打印 error 与恢复命令,
		// 这里以非零退出,并跳过「state directory / next: pair」这类
		// 一切正常的收尾行。
		return 1
	}
	fmt.Fprintf(stdout, "state directory: %s\n", paths.Dir)
	fmt.Fprintln(stdout, "next: devpilot-hook pair --relay https://<your relay host>")
	return 0
}

func runUninstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir, agentsFlag string
	var purge bool
	pathsFlag(fs, &dir)
	// --agent 缺省 = config 里记录的安装面(即上次 install 装过的);
	// config 缺失回落 claude,codex,opencode。
	fs.StringVar(&agentsFlag, "agent", "", "agents to uninstall (comma-separated; default: the recorded agent set)")
	fs.BoolVar(&purge, "purge", false, "also remove the state directory (credentials, queue, token)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var agents []string
	if agentsFlag != "" {
		list, err := parseAgents(agentsFlag)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		agents = list
	} else {
		paths, err := resolvePaths(dir)
		if err == nil {
			if cfg, err := config.Load(paths); err == nil && len(cfg.Agents) > 0 {
				agents = cfg.Agents
			}
		}
		if len(agents) == 0 {
			agents = []string{"claude", "codex", "opencode"}
		}
	}

	for _, name := range agents {
		if name == "opencode" || name == "pi" {
			if name == "opencode" {
				changed, removed, err := uninstallOpenCodePlugin()
				if err != nil {
					fmt.Fprintf(stderr, "failed to uninstall %s extension: %v\n", name, err)
					return 1
				}
				if changed {
					for _, p := range removed {
						fmt.Fprintf(stdout, "removed %s extension from %s\n", name, p)
					}
				} else {
					fmt.Fprintf(stdout, "no devpilot-hook extension found for %s\n", name)
				}
			} else {
				changed, err := uninstallPiExtension()
				if err != nil {
					fmt.Fprintf(stderr, "failed to uninstall %s extension: %v\n", name, err)
					return 1
				}
				if changed {
					path, _ := piExtensionPath()
					fmt.Fprintf(stdout, "removed %s extension from %s\n", name, path)
				} else {
					fmt.Fprintf(stdout, "no devpilot-hook extension found for %s\n", name)
				}
			}
			continue
		}
		path, err := agentConfigPath(name)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		changed, err := uninstallAgentHooks(name)
		if err != nil {
			fmt.Fprintf(stderr, "failed to uninstall %s hooks: %v\n", name, err)
			return 1
		}
		if changed {
			fmt.Fprintf(stdout, "removed %s hooks from %s\n", name, path)
		} else {
			fmt.Fprintf(stdout, "no devpilot-hook entry found for %s\n", name)
		}
	}

	if purge {
		paths, err := resolvePaths(dir)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := os.RemoveAll(paths.Dir); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "purged state directory: %s\n", paths.Dir)
	}
	return 0
}
