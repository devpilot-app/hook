// Package service 管理三平台的开机自启。
package service

import "fmt"

// RegisterError 服务注册失败。WasLoaded=true 表示注册前该服务**已在运行**、
// 被本次安装打断且未能恢复——调用方必须显著报错并以非零退出,不能只留一行
// note(2026-12-06 实测:install 杀掉在跑的守护进程后重加载间歇失败)。
type RegisterError struct {
	Err       error
	WasLoaded bool
}

func (e *RegisterError) Error() string {
	if e.WasLoaded {
		return fmt.Sprintf(
			"service registration interrupted a running daemon and could not restore it: %v (recover with `devpilot-hook service install`)", e.Err)
	}
	return fmt.Sprintf("service registration failed: %v", e.Err)
}

func (e *RegisterError) Unwrap() error { return e.Err }

// serviceArgs 构造后台服务启动参数。
func serviceArgs(dir string) []string {
	args := []string{"serve", "--foreground"}
	if dir != "" {
		args = append(args, "--dir", dir)
	}
	return args
}
