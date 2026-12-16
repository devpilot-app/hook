// Package config 管理 daemon 的状态目录与配置文件。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/id"
)

// 默认值。
const (
	DefaultGatewayPort = 24543
	// DefaultSSHPort 是本机 sshd 的默认端口（直连流管道的唯一转发目标）。
	// macOS「远程登录」与 Linux openssh-server 的出厂默认。
	DefaultSSHPort = 22
	// DefaultApprovalTimeoutSeconds 对齐 wire 的默认等待窗(30 分钟):
	// 审批「随时可批」,超时不消失而是转 Missed 留在收件箱。
	// 用户已自定义 approval_timeout_seconds 的配置不受影响(Normalize 只填 ≤0)。
	DefaultApprovalTimeoutSeconds = wire.DefaultApprovalWaitSeconds
	DefaultToolEventInterval      = 300
	DefaultApprovalMode           = string(ApprovalModePermissionRequest)

	// DefaultRelayURL 是官方托管中继;pair 未显式指定时使用,
	// 用户零配置。自部署仍可用 --relay 覆盖(双轨)。
	DefaultRelayURL = "https://relay.devpilot.app"
)

// ApprovalMode 决定审批走哪个 hook 事件。
type ApprovalMode string

const (
	// ApprovalModePermissionRequest 用 PermissionRequest 做主审批通道。
	ApprovalModePermissionRequest ApprovalMode = "permission-request"
	// ApprovalModePreToolUse 是旧版 Claude Code 的回退模式。
	ApprovalModePreToolUse ApprovalMode = "pre-tool-use"
)

// Valid 判断审批模式是否合法。
func (m ApprovalMode) Valid() bool {
	return m == ApprovalModePermissionRequest || m == ApprovalModePreToolUse
}

// Paths 是状态目录下的固定文件布局。
type Paths struct {
	Dir string
}

// DefaultPaths 返回用户配置目录下的默认布局。
func DefaultPaths() (Paths, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return Paths{}, fmt.Errorf("config: cannot locate user config directory: %w", err)
	}
	return Paths{Dir: filepath.Join(base, "devpilot-hook")}, nil
}

// NewPaths 用指定目录构造布局（测试用）。
func NewPaths(dir string) Paths { return Paths{Dir: dir} }

// ConfigPath 是主配置文件路径。
func (p Paths) ConfigPath() string { return filepath.Join(p.Dir, "config.json") }

// TokenPath 是本地网关 token 路径。
func (p Paths) TokenPath() string { return filepath.Join(p.Dir, "gateway.token") }

// WALPath 是离线队列路径。
func (p Paths) WALPath() string { return filepath.Join(p.Dir, "queue.wal") }

// DaemonBinDir 是 daemon 稳定副本所在目录。
//
// 刻意放在 ~/.local/share(无空格)而非 Application Support(带空格):
// 这个路径会被原样嵌进各 agent 的 hooks 命令,而多处安装判定靠 substring
// marker(grok 的 owned 文件认「devpilot-hook hook grok」整串)——路径带
// 空格时 JSON 转义成 devpilot-hook\" hook grok,marker 断裂,自家文件被
// 误判为外人而拒更新(2026-12-16 本机实测)。install.sh 选 ~/.local/bin
// 也是同一原因。
func (p Paths) DaemonBinDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		// 兜底回状态目录(带空格):宁可退化也不失败;上面的 marker 风险
		// 由调用方的回退提示兜住(复制失败 → 服务指向安装源路径)。
		return filepath.Join(p.Dir, "bin")
	}
	return filepath.Join(home, ".local", "share", "devpilot-hook", "bin")
}

// DaemonPath 是 daemon 二进制的**稳定真实路径**(状态目录 bin/devpilot-hook)。
//
// 为什么必须让 LaunchAgent/systemd 指向这里而不是 Homebrew 符号链接:
// macOS 本地网络隐私授权按可执行文件**真实路径**记账(2026-12-16 spike
// E1–E3 实证),而 nehelper 一律把符号链接解析到目标——Caskroom/Cellar
// 的版本目录每个版本都不同,授权必随 brew 升级重弹;指向真实文件的固定
// 路径原地升级(rename/覆写均验证)则授权跟路径走,不再弹。
func (p Paths) DaemonPath() string { return filepath.Join(p.DaemonBinDir(), "devpilot-hook") }

// Config 是 daemon 的可持久化配置。
type Config struct {
	DaemonID          string `json:"daemon_id"`
	DaemonCredential  string `json:"daemon_credential,omitempty"`
	RelayURL          string `json:"relay_url,omitempty"`
	GatewayPort       int    `json:"gateway_port"`
	ApprovalTimeout   int    `json:"approval_timeout_seconds"`
	ToolEventInterval int    `json:"tool_event_interval_seconds"`
	ApprovalMode      string `json:"approval_mode"`
	// DisableAnswerQuestions 关闭 AskUserQuestion 的手机作答拦截。缺省
	// false = 拦截开启（选项作答默认可用）；纯粹守在终端前的用户可显式
	// 置 true 回到「终端原生问答」行为。反向布尔：bool 零值语义天然兼容
	// 旧配置文件（缺键 = 开）。
	DisableAnswerQuestions bool `json:"disable_answer_questions,omitempty"`
	// SSHPort 是本机 sshd 的端口（P2P 直连流管道的唯一转发目标）。
	// 缺省 22；非标部署（改过 sshd_config 的 Port）才需要写。
	SSHPort int `json:"ssh_port,omitempty"`
	// DisableDirect 关闭 P2P 直连引擎（缺省 false = 配对后自动启用）。
	// 反向布尔：零值语义天然兼容旧配置文件（缺键 = 开）。直连只在已配对
	// （relay 可用）时才有意义，未配对时引擎本就不启动。
	DisableDirect bool `json:"disable_direct,omitempty"`
	// DaemonSourcePath 是上次 install 复制进稳定副本时用的**安装源真实
	// 路径**(brew 符号链接会被解析成 Caskroom 目标)。serve 的换代 watcher
	// 只盯这个路径——不记录的话,固定前缀候选(/opt/homebrew 等)会在
	// 「brew 与 install.sh 并存」的机器上互相劫持对方当源。空 = 老版本
	// install 写的配置,watcher 回退候选探测。
	DaemonSourcePath string   `json:"daemon_source_path,omitempty"`
	Agents           []string `json:"agents"`
	CreatedAt        int64    `json:"created_at"`
}

// Default 返回一份可直接使用的默认配置。
func Default() *Config {
	return &Config{
		GatewayPort:       DefaultGatewayPort,
		ApprovalTimeout:   DefaultApprovalTimeoutSeconds,
		ToolEventInterval: DefaultToolEventInterval,
		ApprovalMode:      DefaultApprovalMode,
		SSHPort:           DefaultSSHPort,
		Agents:            []string{"claude", "codex"},
		CreatedAt:         time.Now().Unix(),
	}
}

// Load 读取配置；文件不存在时返回默认配置（不落盘）。
func Load(p Paths) (*Config, error) {
	data, err := os.ReadFile(p.ConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: read failed: %w", err)
	}
	cfg := Default()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("config: parse failed (refusing to continue to avoid overwriting a corrupted config): %w", err)
	}
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Normalize 补齐缺失字段并校验。
func (c *Config) Normalize() error {
	d := Default()
	if c.GatewayPort == 0 {
		c.GatewayPort = d.GatewayPort
	}
	if c.ApprovalTimeout <= 0 {
		c.ApprovalTimeout = d.ApprovalTimeout
	}
	if c.ToolEventInterval <= 0 {
		c.ToolEventInterval = d.ToolEventInterval
	}
	if c.ApprovalMode == "" {
		c.ApprovalMode = d.ApprovalMode
	}
	if c.SSHPort == 0 {
		c.SSHPort = d.SSHPort
	}
	if !ApprovalMode(c.ApprovalMode).Valid() {
		return fmt.Errorf("config: unknown approval mode %q", c.ApprovalMode)
	}
	if len(c.Agents) == 0 {
		c.Agents = d.Agents
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = time.Now().Unix()
	}
	// 端口必须落在一个安全范围内；0 表示随机端口，由 serve 写回。
	if c.GatewayPort < 0 || c.GatewayPort > 65535 {
		return fmt.Errorf("config: port out of range %d", c.GatewayPort)
	}
	// sshd 端口必须是 1-65535 的有效值（0 已在上方补默认 22）。
	if c.SSHPort < 0 || c.SSHPort > 65535 {
		return fmt.Errorf("config: ssh_port out of range %d", c.SSHPort)
	}
	return nil
}

// EnsureIdentity 在缺失时生成 daemon_id，并返回是否发生了变更。
func (c *Config) EnsureIdentity() bool {
	if c.DaemonID != "" {
		return false
	}
	c.DaemonID = "dd_" + id.RandomHex(16)
	return true
}

// Save 原子写入配置文件（0600）。
func (c *Config) Save(p Paths) error {
	if err := c.Normalize(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return WriteAtomic(p.ConfigPath(), data, 0o600)
}

// LoadOrCreateToken 读取本地网关 token；不存在则生成并以 0600 落盘。
func LoadOrCreateToken(p Paths) (string, error) {
	data, err := os.ReadFile(p.TokenPath())
	if err == nil {
		token := string(data)
		if len(token) < 32 {
			return "", fmt.Errorf("config: local token too short, likely corrupted")
		}
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("config: failed to read local token: %w", err)
	}
	token := id.RandomHex(32)
	if err := WriteAtomic(p.TokenPath(), []byte(token), 0o600); err != nil {
		return "", err
	}
	return token, nil
}

// WriteAtomic 先写同目录临时文件并 fsync，再 rename 覆盖目标。
//
// macOS/Linux 的 rename(2) 在同一文件系统内是原子替换；
// 临时文件必须与目标同目录，避免跨文件系统导致 EXDEV。
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: failed to create directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("config: failed to create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("config: failed to set permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("config: failed to write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("config: fsync failed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: failed to close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: atomic replace failed: %w", err)
	}
	return nil
}
