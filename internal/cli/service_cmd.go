package cli

import (
	"flag"
	"fmt"
	"io"

	"github.com/devpilot-app/hook/internal/service"
)

func runService(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir string
	pathsFlag(fs, &dir)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: devpilot-hook service install|uninstall|status")
		return 2
	}

	switch fs.Arg(0) {
	case "install":
		exe, err := findStableExecutable()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		// 与 install 同款:服务指向状态目录下的稳定真实文件(本地网络授权
		// 按真实路径记账;失败回退安装源路径并提示)。
		paths, perr := resolvePaths(dir)
		if perr != nil {
			fmt.Fprintln(stderr, perr)
			return 1
		}
		if daemonExe, derr := ensureStableDaemonCopy(exe, paths); derr == nil {
			exe = daemonExe
		} else {
			fmt.Fprintf(stderr, "note: daemon stable copy failed (%v) — the service will track the install path directly\n", derr)
		}
		if err := service.Install(exe, dir); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "registered auto-start service:", service.Path())
	case "uninstall":
		if err := service.Uninstall(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "removed auto-start service")
	case "status":
		status, err := service.Status()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, status)
	default:
		fmt.Fprintf(stderr, "unknown service subcommand: %s\n", fs.Arg(0))
		return 2
	}
	return 0
}
