// 二进制自愈:brew 升级只换文件不重跑 install,daemon 会一直跑旧二进制
// (2026-12-10 真机实证:upgrade 后 PID 不变,钩子里的新逻辑永不生效)。
// 旧方案是 cask postflight 里重注册服务,但 Homebrew 7 起 install steps 跑在
// seatbelt 沙箱里:$HOME 被换成沙箱假路径(守卫恒 false 静默跳过)、launchctl
// bootstrap 被拒(exit 5)——绕过守卫实测会把 daemon 杀死且起不来,postflight
// 已废(2026-12-11 起 cask 不再生成)。新方案:daemon 周期比对自身可执行文件
// 的身份(dev/ino/mtime),发现磁盘上换成了新文件就主动退出,交给 launchd 的
// KeepAlive(SuccessfulExit=false:非零退出即重启)拉起新二进制。plist 的
// ProgramArguments 是稳定 bin 链接,升级后链接指向新版本目录,launchd 重新
// 解析即得新文件,无 codesigning 陈旧问题(真机 bootout+bootstrap 实证)。
package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// exitBinaryChanged 是二进制自愈的退出码。KeepAlive SuccessfulExit=false 下
// 非零退出才会被 launchd 重启;选个不与常规错误(1/2)混淆的值,日志里一眼可辨。
const exitBinaryChanged = 3

// binaryHealPoll 是身份比对的周期:升级后至多这么久换到新二进制。
var binaryHealPoll = 30 * time.Second

// binaryIdentity 是一次可执行文件身份快照。dev+ino 唯一确定文件实体,
// mtime 兜住「同 inode 原地覆写」的升级方式(如 install.sh 的 curl 覆写;
// brew/go build 走 rename 换 inode,两种形态都盖住)。
type binaryIdentity struct {
	dev   uint64
	ino   uint64
	mtime time.Time
}

// sameAs 报告两次快照是否同一文件实体。
func (id binaryIdentity) sameAs(other binaryIdentity) bool {
	return id.dev == other.dev && id.ino == other.ino && id.mtime.Equal(other.mtime)
}

// statBinaryIdentity 取 path(跟随符号链接)的身份。launchd 的
// ProgramArguments 是稳定 bin 链接,brew 升级换链接目标即换身份。
func statBinaryIdentity(path string) (binaryIdentity, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return binaryIdentity{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return binaryIdentity{}, fmt.Errorf("cli: unsupported stat layout for %s", path)
	}
	return binaryIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), mtime: fi.ModTime()}, nil
}

// watchBinaryChange 周期比对可执行文件身份,发现变更时触发一次 healed 并返回。
// 身份取不到(裸二进制被删/非常规运行形态)时不武装监视:宁可跑旧版也不误退。
// DEPILOT_HOOK_NO_BINARY_HEAL=1 为开发者逃生门(前台重建二进制时不想被杀)。
func watchBinaryChange(ctx context.Context, exe string, log *slog.Logger, healed chan<- struct{}) {
	if os.Getenv("DEPILOT_HOOK_NO_BINARY_HEAL") != "" {
		log.Info("binary self-heal disabled by env", "env", "DEPILOT_HOOK_NO_BINARY_HEAL")
		return
	}
	start, err := statBinaryIdentity(exe)
	if err != nil {
		log.Warn("binary self-heal not armed: cannot stat executable", "path", exe, "err", err)
		return
	}
	ticker := time.NewTicker(binaryHealPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now, err := statBinaryIdentity(exe)
			if err != nil {
				// 瞬时 stat 失败(EACCES/EBUSY)不触发;文件消失通常意味着
				// 升级窗口的中间态,等下一拍自然收敛。
				continue
			}
			if now.sameAs(start) {
				continue
			}
			log.Info("binary changed on disk — exiting for upgrade restart",
				"path", exe, "old_ino", start.ino, "new_ino", now.ino)
			select {
			case healed <- struct{}{}:
			case <-ctx.Done():
			}
			return
		}
	}
}

// serveExecutablePath 返回 serve 进程自身可执行文件的稳定路径(os.Executable
// 跟随 launchd 传入的 bin 链接;取不到再退 argv[0])。
func serveExecutablePath() string {
	if exe, err := os.Executable(); err == nil {
		if _, err := filepath.Abs(exe); err == nil {
			return exe
		}
	}
	return os.Args[0]
}
