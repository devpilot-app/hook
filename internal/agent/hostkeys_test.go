package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// TestReadSSHFingerprintsFrom 写入真实生成的 ed25519 主机公钥，断言指纹与
// ssh 包独立计算的值逐字节一致（格式锚点：与 ssh-keygen -lf 同形）。
func TestReadSSHFingerprintsFrom(t *testing.T) {
	dir := t.TempDir()
	writeKey := func(name string) string {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen key: %v", err)
		}
		pub, err := ssh.NewPublicKey(priv.Public())
		if err != nil {
			t.Fatalf("new public: %v", err)
		}
		line := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(pub.Marshal()) + " host\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(line), 0o644); err != nil {
			t.Fatalf("write key: %v", err)
		}
		digest := sha256.Sum256(pub.Marshal())
		return "SHA256:" + base64.RawStdEncoding.EncodeToString(digest[:])
	}
	want1 := writeKey("ssh_host_ed25519_key.pub")
	want2 := writeKey("ssh_host_rsa_key.pub")
	// 垃圾文件：损坏行只被跳过，不影响其余
	if err := os.WriteFile(filepath.Join(dir, "ssh_host_broken_key.pub"), []byte("garbage"), 0o644); err != nil {
		t.Fatalf("write broken: %v", err)
	}

	got := ReadSSHFingerprintsFrom(dir)
	if len(got) != 2 {
		t.Fatalf("got %d fingerprints (%v), want 2 (broken file skipped)", len(got), got)
	}
	for _, fp := range got {
		if fp != want1 && fp != want2 {
			t.Fatalf("unexpected fingerprint %s", fp)
		}
	}

	// 无目录 → 空（Remote Login 未开过的机器形态）
	if got := ReadSSHFingerprintsFrom(filepath.Join(dir, "missing")); len(got) != 0 {
		t.Fatalf("missing dir should yield none, got %v", got)
	}

	// authorized_keys 形态锚点：与 SSH wire 公钥的指纹同源
	if !strings.HasPrefix(want1, "SHA256:") {
		t.Fatalf("fingerprint format: %s", want1)
	}
}
