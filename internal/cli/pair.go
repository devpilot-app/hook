package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/id"
)

type pairSessionRequest struct {
	Code           string `json:"code"`
	DaemonID       string `json:"daemon_id"`
	DaemonCredHash string `json:"daemon_cred_hash"`
	DaemonName     string `json:"daemon_name"`
	ExpiresAt      int64  `json:"expires_at"`
	// 主机线索(v0.13 加性字段;relay 只验形状,App 兑换后据此判断「这台主机
	// 是否已建过」并预填新建主机表单)。此前握手里只有一个展示名,App 只能
	// 把它当地址填——云服务器上是不可路由的内部主机名。
	HostIP   string `json:"host_ip,omitempty"`
	PublicIP string `json:"public_ip,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	User     string `json:"user,omitempty"`
}

// pairPublicIPBudget 是 pair 进程内一次性云元数据探测的预算。pair 是交互式
// 命令,用户正盯着终端等二维码——预算盖住 IMDS 两三跳(实例内 <10ms)再加
// 余量,探不到就留空,绝不让人等。
const pairPublicIPBudget = 1500 * time.Millisecond

// 测试缝(同 agent 包的 privateIPv4Nets / kernelHostname 惯例):单测注入固定
// 快照与探测结果,不碰真实网卡、不发网络请求。
var (
	snapshotHostInfo   = agent.SnapshotHostInfo
	probeCloudPublicIP = agent.ProbeCloudPublicIP
)

func runPair(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir, relay string
	var noQR bool
	pathsFlag(fs, &dir)
	fs.StringVar(&relay, "relay", "", "relay URL (defaults to the official hosted relay)")
	fs.BoolVar(&noQR, "no-qr", false, "do not render the pairing QR code in the terminal")
	if err := fs.Parse(args); err != nil {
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
	relay = resolveRelay(relay, cfg.RelayURL)

	credential, secret := ensureCredential(cfg)
	code, err := pairingCode()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	expires := time.Now().Add(15 * time.Minute).Unix()
	// 主机线索:内网 IP / 主机名 / 用户名是纯系统调用,随取随得;公网 IP 在
	// 本进程内现探一次云元数据(不依赖常驻 daemon 在跑——pair 可以先于
	// install 执行,容器里服务注册也可能失败)。探测失败/超时一律留空,
	// 不影响配对。网卡直绑公网(VPS 形态)由快照直接给出,元数据补不上时用它。
	info := snapshotHostInfo()
	publicIP := probeCloudPublicIP(context.Background(), pairPublicIPBudget)
	if publicIP == "" {
		publicIP = info.PublicIP
	}
	reqBody := pairSessionRequest{
		Code:           code,
		DaemonID:       cfg.DaemonID,
		DaemonCredHash: hashSecret(secret),
		DaemonName:     agent.DisplayName(),
		ExpiresAt:      expires,
		HostIP:         info.PrimaryIP,
		PublicIP:       publicIP,
		Hostname:       info.Hostname,
		User:           info.User,
	}
	payload, _ := json.Marshal(reqBody)

	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodPost, relay+"/v1/pairing/sessions", bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintf(stderr, "failed to build pairing request: %v\n", err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	// 已注册的 daemon 轮换凭据时，relay 要求出示旧凭据；首次注册时该头会被忽略。
	req.Header.Set("Authorization", "Bearer "+credential)
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "failed to register pairing session: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(stderr, "relay rejected the pairing session (HTTP %d): %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}

	cfg.RelayURL = relay
	cfg.DaemonCredential = credential
	if err := cfg.Save(paths); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	fmt.Fprintln(stdout, "Pairing session created (valid for 15 minutes). Scan the QR code or enter the pairing code in the DevPilot app:")
	fmt.Fprintln(stdout)
	if !noQR {
		renderPairQR(stdout, pairQRPayload(relay, code))
	}
	fmt.Fprintf(stdout, "    %s\n\n", code)
	fmt.Fprintf(stdout, "daemon_id: %s\n", cfg.DaemonID)
	fmt.Fprintf(stdout, "relay:     %s\n", relay)
	return 0
}

// resolveRelay 回退链:--relay > config.json 的 relay_url > 官方托管中继。
func resolveRelay(flagVal, saved string) string {
	switch {
	case strings.TrimSpace(flagVal) != "":
		return strings.TrimRight(strings.TrimSpace(flagVal), "/")
	case strings.TrimSpace(saved) != "":
		return strings.TrimRight(strings.TrimSpace(saved), "/")
	default:
		return config.DefaultRelayURL
	}
}

// pairQRPayload 拼装自包含配对链接,App 扫码即可完成配对
// (自部署 relay 非默认地址也能扫,地址编在 payload 里)。
func pairQRPayload(relayURL, code string) string {
	q := url.Values{}
	q.Set("relay", relayURL)
	q.Set("code", code)
	return "devpilot://pair?v=1&" + q.Encode()
}

// renderPairQR 把 payload 渲染成终端半块字符画（ToSmallString：1 字符/模块、
// 2 模块/行——v6 码约 25 行 × 49 列，任何终端窗口都放得下；ToString 的全尺寸
// 变体是 2 字符/模块 × 1 行/模块，宽高翻倍直接糊满窗口）。
// payload 由本地拼装,渲染失败静默降级(配对码文本始终在下方)。
func renderPairQR(w io.Writer, payload string) {
	qr, err := qrcode.New(payload, qrcode.Low)
	if err != nil {
		return
	}
	for line := range strings.SplitSeq(strings.TrimRight(qr.ToSmallString(false), "\n"), "\n") {
		fmt.Fprintf(w, "    %s\n", line)
	}
	fmt.Fprintln(w)
}

func runUnpair(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unpair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir string
	pathsFlag(fs, &dir)
	if err := fs.Parse(args); err != nil {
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
	// 尽力吊销 relay 侧数据(级联删设备、收件箱、待审批等)。
	// 任何失败都静默忽略:relay 可能未升级出该端点(404),也可能本就离线——
	// 吊销不阻塞本地解绑,凭据本身即刻失效。
	if cfg.DaemonID != "" && cfg.DaemonCredential != "" && cfg.RelayURL != "" {
		if ok := revokeDaemon(cfg.RelayURL, cfg.DaemonCredential); ok {
			fmt.Fprintln(stdout, "relay-side data revoked")
		}
	}
	// 同时清空 daemon_id：relay 侧凭据轮换必须出示旧凭据，
	// 本地若保留旧 daemon_id 又丢掉凭据，将永远无法再次配对。
	cfg.DaemonID = ""
	cfg.DaemonCredential = ""
	if err := cfg.Save(paths); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, "unpaired from the relay; the next pair will generate a new daemon_id")
	return 0
}

// revokeDaemon best-effort 调 DELETE /v1/daemon;仅 2xx 视为成功。
func revokeDaemon(relayURL, credential string) bool {
	req, err := http.NewRequest(http.MethodDelete,
		strings.TrimRight(relayURL, "/")+"/v1/daemon", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode/100 == 2
}

// ensureCredential 生成或复用 daemon 凭据，返回完整凭据与 secret 部分。
func ensureCredential(cfg *config.Config) (credential, secret string) {
	prefix := "dpd_" + cfg.DaemonID + "_"
	if s, ok := strings.CutPrefix(cfg.DaemonCredential, prefix); ok && len(s) >= 32 {
		return cfg.DaemonCredential, s
	}
	secret = id.RandomHex(32)
	return prefix + secret, secret
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// pairingCode 生成 128 位、无易混字符的配对码。
func pairingCode() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("failed to generate pairing code: %w", err)
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])
	return enc, nil
}
