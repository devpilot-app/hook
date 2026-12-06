package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/service"
)

// 测试缝：install 会真实触碰 launchd / systemd，单测里替换成桩。
var (
	installService = service.Install
	lingerHint     = service.LingerHint
)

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

func runInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir, agentsFlag, modeFlag string
	pathsFlag(fs, &dir)
	fs.StringVar(&agentsFlag, "agent", "claude,codex", "agents to install (comma-separated: claude, codex, opencode)")
	fs.StringVar(&modeFlag, "approval-mode", string(config.ApprovalModePermissionRequest), "approval mode: permission-request or pre-tool-use")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	agents, err := parseAgents(agentsFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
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

	for _, name := range agents {
		if name == "opencode" {
			// OpenCode 无 hooks 配置文件，安装的是全局插件文件；目录与
			// API 形态按本机 opencode 版本选择（0.x 与 2.x 不兼容）。
			changed, variant, path, err := installOpenCodePlugin(exe)
			if err != nil {
				fmt.Fprintf(stderr, "failed to install %s plugin: %v\n", name, err)
				return 1
			}
			note := openCodeVariantNote(variant)
			switch {
			case changed:
				fmt.Fprintf(stdout, "installed %s plugin (%s%s) -> %s\n", name, variant, note, path)
			default:
				fmt.Fprintf(stdout, "%s plugin already up to date (%s%s) -> %s\n", name, variant, note, path)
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
		// 闸门型 agent(Gemini/Grok)的 pre-tool-use 模式要求以免确认参数
		// 启动,安装时把这句话说清楚——不说,用户会以为拦截没生效。
		if prof, ok := agent.Lookup(name); ok && wantsGate(prof, mode) && prof.LaunchHint != "" {
			fmt.Fprintf(stdout, "gate mode: launch %s with `%s` so DevPilot is the only gate\n", name, prof.LaunchHint)
		}
	}

	if err := autoRegisterService(exe, dir, stdout, stderr); err != nil {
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
	fs.StringVar(&agentsFlag, "agent", "claude,codex,opencode", "agents to uninstall (comma-separated)")
	fs.BoolVar(&purge, "purge", false, "also remove the state directory (credentials, queue, token)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	agents, err := parseAgents(agentsFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	for _, name := range agents {
		if name == "opencode" {
			changed, removed, err := uninstallOpenCodePlugin()
			if err != nil {
				fmt.Fprintf(stderr, "failed to uninstall %s plugin: %v\n", name, err)
				return 1
			}
			if changed {
				for _, p := range removed {
					fmt.Fprintf(stdout, "removed %s plugin from %s\n", name, p)
				}
			} else {
				fmt.Fprintf(stdout, "no devpilot-hook plugin found for %s\n", name)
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
