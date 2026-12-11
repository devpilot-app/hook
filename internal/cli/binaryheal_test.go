package cli

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// rewriteBinary 用「写临时文件 + rename」替换目标文件,模拟 brew 升级的
// 换实体形态(新 inode);延迟几毫秒确保 mtime 可分。
func rewriteBinary(t *testing.T, path string) {
	t.Helper()
	time.Sleep(5 * time.Millisecond)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte("new binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// TestBinaryIdentitySameAs 身份等值:dev/ino/mtime 任一不同即不同。
func TestBinaryIdentitySameAs(t *testing.T) {
	base := binaryIdentity{dev: 1, ino: 2, mtime: time.Unix(50, 0)}
	cases := []struct {
		name  string
		other binaryIdentity
		want  bool
	}{
		{"全等", base, true},
		{"dev 不同", binaryIdentity{dev: 9, ino: 2, mtime: base.mtime}, false},
		{"ino 不同", binaryIdentity{dev: 1, ino: 9, mtime: base.mtime}, false},
		{"mtime 不同", binaryIdentity{dev: 1, ino: 2, mtime: base.mtime.Add(time.Second)}, false},
	}
	for _, tc := range cases {
		if got := base.sameAs(tc.other); got != tc.want {
			t.Fatalf("%s: sameAs = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestStatBinaryIdentity 真实文件身份:同一文件两次一致;换实体(rename)
// 后不同。符号链接跟随(brew 的 bin 链接形态)。
func TestStatBinaryIdentity(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "releases", "v1", "bin")
	link := filepath.Join(dir, "stable-link")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	id1, err := statBinaryIdentity(link)
	if err != nil {
		t.Fatal(err)
	}
	id1Again, err := statBinaryIdentity(link)
	if err != nil {
		t.Fatal(err)
	}
	if !id1.sameAs(id1Again) {
		t.Fatalf("同一文件两次身份不一致: %+v vs %+v", id1, id1Again)
	}

	// brew 升级形态:新版本目录 + 链接重定向。
	real2 := filepath.Join(dir, "releases", "v2", "bin")
	if err := os.MkdirAll(filepath.Dir(real2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real2, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real2, link); err != nil {
		t.Fatal(err)
	}
	id2, err := statBinaryIdentity(link)
	if err != nil {
		t.Fatal(err)
	}
	if id1.sameAs(id2) {
		t.Fatalf("换实体后身份应不同: %+v", id2)
	}

	// 原地覆写形态(同 inode 换 mtime):install.sh curl 覆写路径。
	if err := os.WriteFile(real2, []byte("v2-patched"), 0o755); err != nil {
		t.Fatal(err)
	}
	id3, err := statBinaryIdentity(link)
	if err != nil {
		t.Fatal(err)
	}
	if id2.sameAs(id3) {
		t.Fatalf("原地覆写后身份应不同(mtime): %+v", id3)
	}

	// 文件缺失报错。
	if _, err := statBinaryIdentity(filepath.Join(dir, "missing")); err == nil {
		t.Fatalf("缺失文件应报错")
	}
}

// TestWatchBinaryChange 监视器端到端:换实体触发 healed;不变不触发;
// stat 失败不误报;ctx 取消安静退出。
func TestWatchBinaryChange(t *testing.T) {
	oldPoll := binaryHealPoll
	binaryHealPoll = 20 * time.Millisecond
	t.Cleanup(func() { binaryHealPoll = oldPoll })

	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))

	t.Run("换实体触发", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "devpilot-hook")
		if err := os.WriteFile(bin, []byte("v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		healed := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go watchBinaryChange(ctx, bin, log, healed)
		rewriteBinary(t, bin)
		select {
		case <-healed:
		case <-time.After(2 * time.Second):
			t.Fatalf("换实体后应触发 healed")
		}
	})

	t.Run("无变化不触发", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "devpilot-hook")
		if err := os.WriteFile(bin, []byte("v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		healed := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go watchBinaryChange(ctx, bin, log, healed)
		select {
		case <-healed:
			t.Fatalf("无变化不应触发 healed")
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("stat 失败不误报", func(t *testing.T) {
		healed := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go watchBinaryChange(ctx, filepath.Join(t.TempDir(), "missing"), log, healed)
		select {
		case <-healed:
			t.Fatalf("身份取不到时不应武装监视")
		case <-time.After(100 * time.Millisecond):
		}
	})
}

// TestServeExecutablePath 稳定路径解析:非空且指向本测试自身的可执行文件。
func TestServeExecutablePath(t *testing.T) {
	exe := serveExecutablePath()
	if exe == "" {
		t.Fatalf("可执行路径不应为空")
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("可执行路径应存在: %v", err)
	}
}
