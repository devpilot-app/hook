package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"golang.org/x/crypto/ssh"
)

// ReadSSHFingerprints 扫描本机 sshd 主机公钥（/etc/ssh/ssh_host_*_key.pub），
// 返回 OpenSSH 风格指纹列表（"SHA256:<base64>"，与 `ssh-keygen -lf` 输出一致）。
//
// 用途：P2P 直连的 answer 信令携带指纹，手机端拿它与 KnownHostsStore 里已
// 信任的指纹匹配，把 HostRecord 自动绑定到这台 daemon——绑定依据是「这台
// 机器的 sshd 我连过且信任过」，mac.json/名字猜测一概不掺和。
//
// 容错：目录/文件缺失（Remote Login 未开过、Linux 无 openssh-server）、
// 单文件损坏，都只影响该文件，不产生错误——返回实际读到的指纹（可能为空）。
// 排序保证输出稳定（同一台机器多次上报顺序一致，手机端 diff 友好）。
func ReadSSHFingerprints() []string {
	return ReadSSHFingerprintsFrom("/etc/ssh")
}

// ReadSSHFingerprintsFrom 是 ReadSSHFingerprints 的可注入目录版本（测试用）。
func ReadSSHFingerprintsFrom(dir string) []string {
	files, err := filepath.Glob(filepath.Join(dir, "ssh_host_*_key.pub"))
	if err != nil || len(files) == 0 {
		return nil
	}
	sort.Strings(files)
	seen := make(map[string]bool, len(files))
	out := make([]string, 0, len(files))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fp, err := fingerprintFromAuthorizedLine(string(data))
		if err != nil || fp == "" {
			continue
		}
		if seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, fp)
	}
	return out
}

// fingerprintFromAuthorizedLine 解析 authorized_keys 形态的一行
//（"ssh-ed25519 AAAA... 可选注释"），返回其 SHA256 指纹。
func fingerprintFromAuthorizedLine(line string) (string, error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", nil
	}
	// authorized_keys 行即单条公钥：类型 + base64 blob + 注释
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", fmt.Errorf("malformed public key line")
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return "", fmt.Errorf("bad base64: %w", err)
	}
	// 结构校验交给 ssh 包：能解析出公钥才认定有效（防碰运气字符串）
	pub, err := ssh.ParsePublicKey(blob)
	if err != nil {
		return "", fmt.Errorf("bad public key: %w", err)
	}
	digest := sha256.Sum256(pub.Marshal())
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(digest[:]), nil
}
