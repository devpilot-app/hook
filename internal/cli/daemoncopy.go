// daemon 稳定真实路径机制(2026-12-16,本地网络授权重弹的根修)。
//
// macOS 本地网络隐私授权按可执行文件真实路径记账;Homebrew 的 bin 链接
// 指向 Caskroom 版本目录,nehelper 一律解析符号链接,导致每次 brew 升级
// 换路径 → 授权重弹(spike C/D 轮)。修法:install 把二进制**复制**到状态
// 目录下的固定真实路径(Paths.DaemonPath),服务管理器指向它;serve 的
// watcher 监视「安装源」(PATH/homebrew 前缀里的最新二进制),源变化时把
// 新字节原子覆写到稳定路径再退出,launchd 同路径重启——授权跟路径走,
// 不再弹(spike E1–E3)。
//
// 与 binaryheal(brew 升级只换文件不重跑 install 的旧修复)的关系:
// binaryheal 监视 serve 进程自身可执行文件——plist 改指稳定路径后它永远
// 不变(没人动它),升级无法触发;它继续保留以照顾存量安装(plist 还指向
// ~/.local/bin 真实文件的 install.sh 用户,原地覆写会被它捕捉)。
// watchDaemonSource 才是 plist 指向稳定路径后的换代通道。
//
// 一致性判定用**内容哈希**而非 (dev,ino,mtime):复制进稳定路径会刷新
// mtime,身份比较会恒「有变化」造成重启循环;哈希在 22MB 量级上每 30s
// 两次是毫秒级开销,且对 rename/覆写/inode 变化全部免疫。
package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/devpilot-app/hook/internal/config"
)

// 测试缝。
var (
	lookPath = exec.LookPath
	fileSHA  = func(path string) ([]byte, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return nil, err
		}
		return h.Sum(nil), nil
	}
)

// daemonSourcePrefixes 是固定前缀候选(launchd 环境 PATH 很窄,LookPath
// 往往落空;brew arm/intel 前缀 + install.sh 的 ~/.local/bin)。包级变量
// 供测试隔离真实机器(开发机上这些路径真实存在)。
var daemonSourcePrefixes = []string{
	"/opt/homebrew/bin/devpilot-hook",
	"/usr/local/bin/devpilot-hook",
}

// daemonSourceCandidates 返回「安装源」探测路径:config 里记录的上次安装
// 源(首选——brew 与 install.sh 并存的机器上,固定前缀会互相劫持对方当源,
// 2026-12-16 本机实测踩中)+ PATH 命中 + 固定前缀 + ~/.local/bin 兜底,
// 全部解析符号链接到真实路径并去重、剔除目录。
func daemonSourceCandidates(preferred string) []string {
	var out []string
	if preferred != "" {
		out = append(out, preferred)
	}
	if p, err := lookPath("devpilot-hook"); err == nil {
		out = append(out, p)
	}
	home, _ := os.UserHomeDir()
	out = append(out, daemonSourcePrefixes...)
	if home != "" {
		out = append(out, filepath.Join(home, ".local", "bin", "devpilot-hook"))
	}
	resolved := make([]string, 0, len(out))
	seen := map[string]bool{}
	for _, p := range out {
		if p == "" {
			continue
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			continue
		}
		if !seen[p] {
			seen[p] = true
			resolved = append(resolved, p)
		}
	}
	return resolved
}

// ensureStableDaemonCopy 把 sourceExe 的真实内容复制到 paths.DaemonPath()
// (内容已一致则原地返回,幂等)。返回服务管理器应指向的路径。
//
// 复制走「临时文件 + rename」保证原子性(读者永不看到半截二进制),权限
// 0755 与 Homebrew 落盘一致。
func ensureStableDaemonCopy(sourceExe string, paths config.Paths) (string, error) {
	stable := paths.DaemonPath()
	source := sourceExe
	if r, err := filepath.EvalSymlinks(source); err == nil {
		source = r
	}
	if source == stable {
		return stable, nil // install.sh 布局下的自我指涉:源就是稳定文件
	}
	srcHash, err := fileSHA(source)
	if err != nil {
		return "", fmt.Errorf("cli: hash daemon source %s: %w", source, err)
	}
	if curHash, err := fileSHA(stable); err == nil && bytes.Equal(srcHash, curHash) {
		return stable, nil // 已一致
	}
	if err := os.MkdirAll(paths.DaemonBinDir(), 0o755); err != nil {
		return "", fmt.Errorf("cli: create daemon bin dir: %w", err)
	}
	src, err := os.Open(source)
	if err != nil {
		return "", fmt.Errorf("cli: open daemon source %s: %w", source, err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(paths.DaemonBinDir(), "devpilot-hook-*")
	if err != nil {
		return "", fmt.Errorf("cli: create temp copy: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // rename 成功后只是清理已不存在路径
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return "", fmt.Errorf("cli: chmod temp copy: %w", err)
	}
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return "", fmt.Errorf("cli: write temp copy: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(name, stable); err != nil {
		return "", fmt.Errorf("cli: rename into %s: %w", stable, err)
	}
	return stable, nil
}

// daemonSourceChanged 判断稳定副本是否需要(重)建/换代:
//   - 副本缺失而存在可用源 → true(重建;无论何种原因丢失,daemon 都该自愈);
//   - 记录源(preferred)存在 → **只与它比较**:brew 与 install.sh 并存的机器
//     上,固定前缀候选会互相劫持对方当源,造成 30 秒一次的空转重启循环
//     (2026-12-16 本机实测:首选与副本同字节、/opt/homebrew 字节不同 →
//     changed 恒真 → 刷新却因首选一致而空转 → exit 3 循环);
//   - 记录源缺席(老版本 install 写的配置)→ 回退全候选扫描;
//   - 副本与源都读不到 → false,宁可跑旧版也不误换代。
func daemonSourceChanged(paths config.Paths, preferredSource string) bool {
	stable := paths.DaemonPath()
	curHash, err := fileSHA(stable)
	if err != nil {
		return len(daemonSourceCandidates(preferredSource)) > 0
	}
	candidates := daemonSourceCandidates(preferredSource)
	if preferredSource != "" {
		if r, err := filepath.EvalSymlinks(preferredSource); err == nil {
			preferredSource = r
		}
		if st, serr := os.Stat(preferredSource); serr == nil && !st.IsDir() {
			// 记录源在场:唯一真相源,别被其他安装形态带跑
			if srcHash, err := fileSHA(preferredSource); err == nil {
				return !bytes.Equal(srcHash, curHash)
			}
		}
	}
	for _, src := range candidates {
		if src == stable {
			continue
		}
		srcHash, err := fileSHA(src)
		if err != nil {
			continue
		}
		if !bytes.Equal(srcHash, curHash) {
			return true
		}
	}
	return false
}

// refreshStableDaemon 把安装源的最新字节覆写到稳定路径(原子)。首选源与
// 副本一致时**继续尝试其余候选**——把「已一致」当成功会让真正的新字节
// (如 brew 升级)被陈旧首选掩盖。全部一致且副本在 → nil(无事可做);副本
// 缺失且无源可复制 → 报错——调用方留在旧版本继续跑,绝不退出到未知状态。
func refreshStableDaemon(paths config.Paths, preferredSource string) error {
	stable := paths.DaemonPath()
	var lastErr error
	for _, src := range daemonSourceCandidates(preferredSource) {
		if src == stable {
			continue
		}
		_, err := ensureStableDaemonCopy(src, paths)
		if err == nil {
			return nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return lastErr
	}
	if _, err := os.Stat(stable); err == nil {
		return nil // 副本在且所有源都一致:无事可做
	}
	return fmt.Errorf("cli: no daemon source found (looked in PATH and common bin dirs)")
}

// watchDaemonSource 周期对比安装源与稳定副本的内容,发现新字节时先原子
// 覆写副本、成功后才触发一次 healed(与 binaryheal 同款语义:退出码 3 交
// 给 launchd 的 KeepAlive 拉起,ProgramArguments 指向的稳定路径不变,本地
// 网络授权跟路径走,不会重弹)。覆写失败则留在旧版本继续跑并告警——
// 宁可旧版也不退出到未知状态。
//
// 形态闸:自身可执行文件不是稳定副本(存量安装,plist 仍指向安装源)时
// 直接不启用——那时的换代归 binaryheal 管,擅自建副本只会白重启一次且
// plist 不指过去,毫无收益;重跑 `install` 即迁入新形态。
func watchDaemonSource(ctx context.Context, paths config.Paths, preferredSource, ownExe string, log *slog.Logger, healed chan<- struct{}) {
	if ownExe != paths.DaemonPath() {
		log.Info("daemon stable copy not in use yet; source watcher disabled", "running", ownExe, "stable", paths.DaemonPath())
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(binaryHealPoll):
		}
		if !daemonSourceChanged(paths, preferredSource) {
			continue
		}
		if err := refreshStableDaemon(paths, preferredSource); err != nil {
			log.Warn("daemon source refresh failed; staying on current binary", "err", err)
			continue
		}
		log.Info("daemon source updated — refreshing stable copy and restarting",
			"stable", paths.DaemonPath())
		select {
		case healed <- struct{}{}:
		case <-ctx.Done():
		}
		return
	}
}
