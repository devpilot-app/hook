// Package relayclient 维护 daemon 到 relay 的 HTTP 传输（WSS 退役 Stage 2a）。
//
// 两条协程取代原 WSS 的 read/write 循环：
//   - sender：WAL 批量上报（POST /v1/events），逐条 ack 清账；
//   - waiter：长轮询下行（GET /v1/daemon/wait）——决策、直连信令、能力位。
//
// 退避语义与原 WSS 客户端逐字一致：1s 起 ×2 封顶 30s、jitter [0.8,1.2)、
// 稳定 30s 才重置。日志短语（connected to relay / relay connection lost,
// reconnecting soon / received decision from phone）是排障手册的 grep 锚点，
// 改造时不得改写。
package relayclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/event"
	"github.com/devpilot-app/hook/internal/id"
	"github.com/devpilot-app/hook/internal/queue"
)

// 心跳与退避默认值。Connected 的判定窗口要盖住一个 wait 挂起周期
// （WaitTimeout 25s）再加余量。
const (
	DefaultWaitTimeout  = 25 * time.Second
	DefaultBatchSize    = 100
	DefaultBackoffMin   = time.Second
	DefaultBackoffMax   = 30 * time.Second
	signalTimeout       = 10 * time.Second
	ackTimeout          = 10 * time.Second
	dialTimeout         = 15 * time.Second
	connectedWindow     = 35 * time.Second
	errUnsupportedRelay = "relay does not support HTTP transport (needs relay >= v0.9)"
)

// Config 是客户端配置。OnP2PSignal 的回调纪律不变：不要阻塞——waiter 循环
// 里 off-loop 派发，回调体慢不拖累决策链路。
type Config struct {
	RelayURL     string
	Credential   string
	DaemonID     string
	WAL          *queue.WAL
	Registry     *event.Registry
	Logger       *slog.Logger
	// OnP2PSignal 收到手机的直连信令（offer）时的回调（serve 接线到直连
	// 引擎）。nil = 信令静默丢弃。
	OnP2PSignal func(wire.P2PSignal)
	// OnFeatures 收到服务端能力位时的回调（serve 接线到直连引擎，提取
	// "stun=<host:port>" 注入 STUN 保活）。nil = 忽略。**每轮连接周期去重**：
	// wait 响应每轮随行 features，不去重会每 25s 重启一次 STUN 保活循环
	// （SetSTUNServers 的旧循环 Stop→重建）；去重窗 = 连接周期（与 WSS 时代
	// hello_ack 每次重连触发一次的节奏一致）。
	OnFeatures func([]string)
	BackoffMin   time.Duration
	BackoffMax   time.Duration
	WaitTimeout  time.Duration
	BatchSize    int
	// HTTPClient 便于测试注入假 relay 客户端。
	HTTPClient *http.Client
	Now        func() time.Time
}

// Status 是可观测状态。JSON 键不变——gateway /v1/status 与排障手册靠它。
type Status struct {
	Connected       bool   `json:"connected"`
	LastError       string `json:"last_error,omitempty"`
	LastConnectedAt int64  `json:"last_connected_at,omitempty"`
	LastAckAt       int64  `json:"last_ack_at,omitempty"`
	InFlight        int    `json:"in_flight"`
}

// Client 是单进程、自动重连的 HTTP 传输客户端。
type Client struct {
	cfg Config
	log *slog.Logger

	wake chan struct{}

	mu          sync.Mutex
	status      Status
	lastSeenOK  time.Time
	seenFeatures []string
	inFlight    map[string]bool
}

// New 校验配置并创建客户端。
func New(cfg Config) (*Client, error) {
	if cfg.RelayURL == "" || cfg.Credential == "" || cfg.DaemonID == "" {
		return nil, errors.New("relayclient: relay_url / credential / daemon_id must not be empty")
	}
	if cfg.WAL == nil || cfg.Registry == nil {
		return nil, errors.New("relayclient: missing WAL or Registry")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.BackoffMin <= 0 {
		cfg.BackoffMin = DefaultBackoffMin
	}
	if cfg.BackoffMax < cfg.BackoffMin {
		cfg.BackoffMax = DefaultBackoffMax
	}
	if cfg.WaitTimeout <= 0 {
		cfg.WaitTimeout = DefaultWaitTimeout
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if cfg.HTTPClient == nil {
		// Timeout 必须盖住服务端的挂起窗（WaitTimeout）再加余量——长轮询
		// 请求占用连接的最坏时长是服务端挂起窗；204 超时是正常路径不是错误。
		cfg.HTTPClient = &http.Client{
			Timeout: cfg.WaitTimeout + dialTimeout,
			Transport: &http.Transport{
				ForceAttemptHTTP2: true,
				IdleConnTimeout:   90 * time.Second,
			},
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Client{
		cfg:      cfg,
		log:      cfg.Logger,
		wake:     make(chan struct{}, 1),
		inFlight: make(map[string]bool),
	}, nil
}

// Publish 唤醒发送循环；事件已由调用方写入 WAL。
func (c *Client) Publish(_ context.Context, _ wire.Envelope) error {
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

// Status 返回当前连接状态。Connected = 最近一次成功往返在窗口内
// （HTTP 无常驻连接，「链路活着」的定义就是最近还打得通）。
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.status
	s.InFlight = len(c.inFlight)
	s.Connected = c.cfg.Now().Sub(c.lastSeenOK) < connectedWindow
	return s
}

// Run 阻塞运行重连循环，直到 ctx 取消。退避参数与日志短语与原 WSS 客户端
// 逐字一致（排障手册 grep 锚点）。
func (c *Client) Run(ctx context.Context) error {
	backoff := c.cfg.BackoffMin
	for {
		started := c.cfg.Now()
		err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		c.setDisconnected(err)

		// 连接稳定超过 30 秒才重置退避，避免「连上即断」时高频重试。
		if c.cfg.Now().Sub(started) > 30*time.Second {
			backoff = c.cfg.BackoffMin
		}
		wait := jitter(backoff)
		c.log.Warn("relay connection lost, reconnecting soon", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		backoff *= 2
		if backoff > c.cfg.BackoffMax {
			backoff = c.cfg.BackoffMax
		}
	}
}

// runOnce 是一个「连接周期」：发送者 + 等待者两条协程，任一失败整体退场
// 交还给 Run 的退避循环（与原 WSS 的 read/write 双协程收敛同构）。
func (c *Client) runOnce(ctx context.Context) error {
	c.log.Info("connected to relay", "url", c.cfg.RelayURL)
	c.mu.Lock()
	c.status.Connected = true
	c.status.LastError = ""
	c.status.LastConnectedAt = c.cfg.Now().Unix()
	c.seenFeatures = nil // 连接周期重置：能力位变化只在新周期首拍回调
	c.inFlight = make(map[string]bool) // 未确认的事件在新周期重发（原 WSS 同款）
	c.mu.Unlock()

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	go func() { errCh <- c.senderLoop(connCtx) }()
	go func() { errCh <- c.waiterLoop(connCtx) }()

	err := <-errCh
	cancel()
	<-errCh
	return err
}

// senderLoop 负责补发 WAL（连接建立即清一遍，之后随 wake 逐批上报）。
func (c *Client) senderLoop(ctx context.Context) error {
	if err := c.flushPending(ctx); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.wake:
			if err := c.flushPending(ctx); err != nil {
				return err
			}
		}
	}
}

// flushPending 按 WAL 顺序批量上报尚未在途的事件；ack（含 rejected）即
// 清账——与 WSS 时代语义一致：rejected 是终态，无重试风暴。
func (c *Client) flushPending(ctx context.Context) error {
	pending := c.cfg.WAL.Pending()
	for len(pending) > 0 {
		batch := pending
		if len(batch) > c.cfg.BatchSize {
			batch = batch[:c.cfg.BatchSize]
		}
		// 同一时刻同一条事件只允许一个在途副本（重连后 inFlight 清空重发）。
		var outbox []wire.Envelope
		for _, env := range batch {
			c.mu.Lock()
			if c.inFlight[env.EventID] {
				c.mu.Unlock()
				continue
			}
			c.inFlight[env.EventID] = true
			c.mu.Unlock()
			outbox = append(outbox, env)
		}
		if len(outbox) == 0 {
			break
		}
		if err := c.postEvents(ctx, outbox); err != nil {
			c.mu.Lock()
			for _, env := range outbox {
				delete(c.inFlight, env.EventID)
			}
			c.mu.Unlock()
			return err
		}
		pending = pending[len(batch):]
	}
	return nil
}

// postEvents 上报一批事件并逐条清账。
func (c *Client) postEvents(ctx context.Context, batch []wire.Envelope) error {
	body, err := json.Marshal(wire.EventsRequest{Events: batch})
	if err != nil {
		return err
	}
	data, err := c.post(ctx, "/v1/events", body)
	if err != nil {
		return err
	}
	var resp wire.EventsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("relayclient: bad events response: %w", err)
	}
	for _, ack := range resp.Acks {
		if ack.EventID == "" {
			continue
		}
		if err := c.cfg.WAL.Ack(ack.EventID); err != nil {
			c.log.Warn("failed to clean up WAL", "event_id", ack.EventID, "err", err)
		}
		c.mu.Lock()
		delete(c.inFlight, ack.EventID)
		c.status.LastAckAt = c.cfg.Now().Unix()
		c.mu.Unlock()
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

// waiterLoop 负责长轮询下行：决策补发、直连信令、能力位。404 = relay 太旧
// （Stage 2a 前的版本），LastError 固定话术便于 doctor 与排障辨认。
func (c *Client) waiterLoop(ctx context.Context) error {
	for {
		reqCtx, cancel := context.WithTimeout(ctx, c.cfg.WaitTimeout+dialTimeout)
		u, err := endpointURL(c.cfg.RelayURL, "/v1/daemon/wait")
		if err != nil {
			cancel()
			return err
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.Credential)
		req.URL.RawQuery = "timeout=" + strconv.FormatInt(int64(c.cfg.WaitTimeout/time.Second), 10)

		resp, err := c.cfg.HTTPClient.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("relayclient: wait failed: %w", err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		cancel()

		switch resp.StatusCode {
		case http.StatusNoContent:
			c.markSeenOK()
		case http.StatusOK:
			c.markSeenOK()
			if err := c.handleWaitResponse(data); err != nil {
				return err
			}
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			return errors.New(errUnsupportedRelay)
		case http.StatusUnauthorized:
			return fmt.Errorf("relayclient: wait unauthorized (HTTP 401) — credential rejected")
		default:
			return fmt.Errorf("relayclient: wait failed (HTTP %d)", resp.StatusCode)
		}
	}
}

// handleWaitResponse 处理一轮下行：能力位去重回调、决策落地并批量回执、
// 信令 off-loop 派发。
func (c *Client) handleWaitResponse(data []byte) error {
	var resp wire.WaitResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("relayclient: bad wait response: %w", err)
	}
	if c.cfg.OnFeatures != nil && !slices.Equal(resp.Features, c.seenFeatures) {
		c.mu.Lock()
		c.seenFeatures = resp.Features
		c.mu.Unlock()
		c.cfg.OnFeatures(resp.Features)
	}

	var acks []wire.DecisionAck
	for _, d := range resp.Decisions {
		res := c.cfg.Registry.Decide(d.ApprovalID, d.Decision, d.Choice, c.cfg.Now())
		acks = append(acks, wire.DecisionAck{ApprovalID: d.ApprovalID, Status: ackStatus(res.Status)})
		c.log.Info("received decision from phone", "approval_id", d.ApprovalID,
			"decision", d.Decision, "status", res.Status)
	}
	if len(acks) > 0 {
		body, err := json.Marshal(wire.AcksRequest{Acks: acks})
		if err == nil {
			// 回执失败只告警：relay 侧决策未标记送达会在下一轮 wait 重放，
			// Registry first-wins，重放无害（与 WSS 时代 ack 丢失同构）。
			if _, err := c.post(context.Background(), "/v1/daemon/acks", body); err != nil {
				c.log.Warn("failed to send decision acks", "err", err)
			}
		}
	}

	for _, sig := range resp.Signals {
		if c.cfg.OnP2PSignal != nil {
			// off-loop 派发：HandleOffer 内含互拨/组装，不能占着 waiter 循环
			// （决策链路不吃信令延迟——原 readLoop 的同一条纪律）。
			go c.cfg.OnP2PSignal(sig)
		}
	}
	return nil
}

// SendSignal 经 POST /v1/signal 发出直连 answer。未在场（relay 202）不算
// 错误——与 WSS 时代 answer 无回执、不重试的语义一致；错过的 offer 由
// 手机侧重试窗兜底。
func (c *Client) SendSignal(sig wire.P2PSignal) error {
	body, err := json.Marshal(sig)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), signalTimeout)
	defer cancel()
	code, err := c.postStatus(ctx, "/v1/signal", body)
	if err != nil {
		return err
	}
	switch code {
	case http.StatusNoContent, http.StatusAccepted:
		return nil
	case http.StatusForbidden:
		return errors.New("relayclient: signal rejected, device not bound")
	default:
		return fmt.Errorf("relayclient: signal failed (HTTP %d)", code)
	}
}

// post 是带鉴权的 JSON POST，返回 2xx 响应体（非 2xx 返回错误）。
func (c *Client) post(ctx context.Context, path string, body []byte) ([]byte, error) {
	code, data, err := c.doPost(ctx, path, body)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		return nil, errors.New(errUnsupportedRelay)
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("relayclient: POST %s failed (HTTP %d)", path, code)
	}
	return data, nil
}

// postStatus 只回状态码（/v1/signal 的 202 是正常路径）。
func (c *Client) postStatus(ctx context.Context, path string, body []byte) (int, error) {
	code, _, err := c.doPost(ctx, path, body)
	return code, err
}

func (c *Client) doPost(ctx context.Context, path string, body []byte) (int, []byte, error) {
	u, err := endpointURL(c.cfg.RelayURL, path)
	if err != nil {
		return 0, nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Credential)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, fmt.Errorf("relayclient: POST %s failed: %w", path, err)
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	return resp.StatusCode, data, nil
}

func (c *Client) markSeenOK() {
	c.mu.Lock()
	c.lastSeenOK = c.cfg.Now()
	c.mu.Unlock()
}

func (c *Client) setDisconnected(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil && !errors.Is(err, context.Canceled) {
		c.status.LastError = err.Error()
	}
}

func ackStatus(s event.Status) wire.AckStatus {
	switch s {
	case event.StatusApproved, event.StatusDenied:
		return wire.AckAccepted
	case event.StatusExpired:
		return wire.AckExpired
	case event.StatusUnknown:
		return wire.AckUnknown
	default:
		return wire.AckRejected
	}
}

// endpointURL 把 base 归一并接上 API 路径。旧配置里的 ws(s):// 折算成
// http(s)（传输层退役后 relayURL 的既定写法不报废）；路径前缀保留。
func endpointURL(base, path string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("relayclient: invalid relay_url: %w", err)
	}
	switch u.Scheme {
	case "https", "http":
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	default:
		return "", fmt.Errorf("relayclient: unsupported relay_url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("relayclient: relay_url missing host")
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, path) {
		p += path
	}
	u.Path = p
	return u.String(), nil
}

// jitter 在 [0.8, 1.2) 倍之间抖动，避免多台机器同时重连。
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(d) * factor)
}

func newMsgID() string { return id.New() }
