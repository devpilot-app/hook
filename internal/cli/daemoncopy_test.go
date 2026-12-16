package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devpilot-app/hook/internal/config"
)

// stubSourceCandidate 把安装源候选收窄为测试写入的单一文件——开发机上
// /opt/homebrew 等前缀真实存在,固定候选必须隔离。
func stubSourceCandidate(t *testing.T, paths []string) {
	t.Helper()
	old := daemonSourcePrefixes
	daemonSourcePrefixes = nil
	oldLook := lookPath
	lookPath = func(string) (string, error) {
		if len(paths) > 0 {
			return paths[0], nil
		}
		return "", errors.New("not found")
	}
	// lookPath 命中会与 ~/.local/bin 重复,直接把家目录也指到不存在的
	// 位置不可行(UserHomeDir 影响 config);改为候选全量替换缝。
	t.Cleanup(func() { daemonSourcePrefixes, lookPath = old, oldLook })
}

// writeSource 在受控目录写一个「安装源」二进制替身(内容任意,哈希比较
// 只关心字节差异)。
func writeSource(t *testing.T, dir, content string) string {
	t.Helper()
	p := filepath.Join(dir, "devpilot-hook")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnsureStableDaemonCopyCreatesAndUpdates(t *testing.T) {
	home := inHome(t)
	paths, err := config.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	src := writeSource(t, filepath.Join(home, ".local", "bin"), "v1-bytes")
	stubSourceCandidate(t, []string{src})

	stable, err := ensureStableDaemonCopy(src, paths)
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if stable != paths.DaemonPath() {
		t.Fatalf("stable = %s, want %s", stable, paths.DaemonPath())
	}
	got, err := os.ReadFile(stable)
	if err != nil || string(got) != "v1-bytes" {
		t.Fatalf("copy content mismatch: err=%v len=%d", err, len(got))
	}
	fi, err := os.Stat(stable)
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("perm = %v err=%v, want 0755", fi.Mode().Perm(), err)
	}

	// 内容一致:幂等返回,不改 mtime
	fi1, _ := os.Stat(stable)
	if _, err := ensureStableDaemonCopy(src, paths); err != nil {
		t.Fatalf("second copy: %v", err)
	}
	fi2, _ := os.Stat(stable)
	if !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Fatal("内容一致时不应重写稳定副本")
	}

	// 源更新:稳定副本跟着更新
	writeSource(t, filepath.Join(home, ".local", "bin"), "v2-bytes")
	if _, err := ensureStableDaemonCopy(src, paths); err != nil {
		t.Fatalf("update copy: %v", err)
	}
	got, _ = os.ReadFile(stable)
	if string(got) != "v2-bytes" {
		t.Fatal("稳定副本未跟到新字节")
	}
}

func TestEnsureStableDaemonCopySelfReference(t *testing.T) {
	paths := config.NewPaths(filepath.Join(t.TempDir(), "state"))
	stable := paths.DaemonPath()
	// 源路径 == 稳定路径:直接返回,不要求文件存在
	got, err := ensureStableDaemonCopy(stable, paths)
	if err != nil || got != stable {
		t.Fatalf("got %s err %v, want %s nil", got, err, stable)
	}
}

func TestDaemonSourceChanged(t *testing.T) {
	home := inHome(t)
	paths, _ := config.DefaultPaths()
	stable := paths.DaemonPath()
	if err := os.MkdirAll(filepath.Dir(stable), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stable, []byte("stable-bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := writeSource(t, filepath.Join(home, ".local", "bin"), "stable-bytes")
	stubSourceCandidate(t, []string{src})

	if daemonSourceChanged(paths, src) {
		t.Fatal("同字节源不应报告变化")
	}
	writeSource(t, filepath.Join(home, ".local", "bin"), "new-bytes")
	if !daemonSourceChanged(paths, src) {
		t.Fatal("新字节源应报告变化")
	}
	// 稳定副本缺失 + 有源:报变化(自愈重建,无论丢失原因)
	if err := os.Remove(stable); err != nil {
		t.Fatal(err)
	}
	if !daemonSourceChanged(paths, src) {
		t.Fatal("副本缺失且有源应报告变化(重建)")
	}
	// 稳定副本缺失 + 无任何源:不误报
	if err := os.Remove(filepath.Join(home, ".local", "bin", "devpilot-hook")); err != nil {
		t.Fatal(err)
	}
	if daemonSourceChanged(paths, src) {
		t.Fatal("副本与源皆缺失时不应报告变化")
	}
}

// TestDaemonSourceChangedPreferredIsolation 记录源在场时只与它比较:
// brew(/opt/homebrew)与 install.sh 并存的机器上,其他安装形态的新字节
// 不得触发换代(2026-12-16 空转重启循环实锤)。
func TestDaemonSourceChangedPreferredIsolation(t *testing.T) {
	home := inHome(t)
	paths, _ := config.DefaultPaths()
	stable := paths.DaemonPath()
	if err := os.MkdirAll(filepath.Dir(stable), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stable, []byte("preferred-bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := writeSource(t, filepath.Join(home, ".local", "bin"), "preferred-bytes")
	stubSourceCandidate(t, []string{src})

	// 一个「别的安装形态」的字节不同的候选(借用临时目录模拟 brew 前缀)
	other := writeSource(t, filepath.Join(t.TempDir(), "brew", "bin"), "brew-bytes")
	oldPrefixes := daemonSourcePrefixes
	daemonSourcePrefixes = []string{other}
	t.Cleanup(func() { daemonSourcePrefixes = oldPrefixes })

	if daemonSourceChanged(paths, src) {
		t.Fatal("记录源一致时,其他安装形态的字节差异不应触发变化")
	}
	// 记录源缺席(legacy 配置):回退扫描,才轮到其他候选
	if !daemonSourceChanged(paths, "") {
		t.Fatal("无记录源时应回退扫描并发现差异")
	}
}

func TestRefreshStableDaemon(t *testing.T) {
	home := inHome(t)
	paths, _ := config.DefaultPaths()
	src := writeSource(t, filepath.Join(home, ".local", "bin"), "refreshed-bytes")
	stubSourceCandidate(t, []string{src})

	if err := refreshStableDaemon(paths, src); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	got, _ := os.ReadFile(paths.DaemonPath())
	if string(got) != "refreshed-bytes" {
		t.Fatal("稳定副本未刷新到源字节")
	}
}

func TestRefreshStableDaemonNoSource(t *testing.T) {
	inHome(t)
	paths, _ := config.DefaultPaths()
	stubSourceCandidate(t, nil) // 无任何候选
	if err := refreshStableDaemon(paths, ""); err == nil {
		t.Fatal("无源时 refresh 应报错")
	}
}

func TestWatchDaemonSourceHealsOnce(t *testing.T) {
	home := inHome(t)
	paths, _ := config.DefaultPaths()
	// 先让稳定副本与源一致
	src := writeSource(t, filepath.Join(home, ".local", "bin"), "gen1")
	stubSourceCandidate(t, []string{src})
	if _, err := ensureStableDaemonCopy(src, paths); err != nil {
		t.Fatal(err)
	}

	oldPoll := binaryHealPoll
	binaryHealPoll = 5 * time.Millisecond
	t.Cleanup(func() { binaryHealPoll = oldPoll })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	healed := make(chan struct{}, 1)
	var logBuf bytes.Buffer
	go watchDaemonSource(ctx, paths, src, paths.DaemonPath(), slog.New(slog.NewTextHandler(&logBuf, nil)), healed)

	// 升级:源换新字节 → watcher 应覆写副本并触发 healed
	writeSource(t, filepath.Join(home, ".local", "bin"), "gen2")
	select {
	case <-healed:
	case <-time.After(2 * time.Second):
		t.Fatalf("watcher 未触发 healed; log=%s", logBuf.String())
	}
	got, _ := os.ReadFile(paths.DaemonPath())
	if string(got) != "gen2" {
		t.Fatal("stable content 未跟到新字节")
	}
}
