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
//
// 传输自愈（2026-12-06 fake-ip TUN 案例，机制详见 transport.go）：每个连接
// 周期一个全新 HTTP 客户端（死连接不跨周期存活）+ TCP keepalive 5s/3s×3 +
// h2 PING 健康检查 + 链路本地地址消失即刻重建（errLocalAddrGone，不退避）。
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
	"net"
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
	DefaultWaitTimeout = 25 * time.Second
	DefaultBatchSize   = 100
	DefaultBackoffMin  = time.Second
	DefaultBackoffMax  = 30 * time.Second
	signalTimeout      = 10 * time.Second
	ackTimeout         = 10 * time.Second
	dialTimeout        = 15 * time.Second
	connectedWindow    = 35 * time.Second
	// minFeaturesInterval 两次主动拉取 /v1/features 的最小间隔。relay 限流
	// 30/min/daemon，429 计入 banGuard；5s 把上限钉在 12/min——比正常节奏
	// （25s 一拍）密 5 倍，仍留足裕量。
	minFeaturesInterval = 5 * time.Second
	errUnsupportedRelay = "relay does not support HTTP transport (needs relay >= v0.9)"
)

// Config 是客户端配置。OnP2PSignal 的回调纪律不变：不要阻塞——waiter 循环
// 里 off-loop 派发，回调体慢不拖累决策链路。
type Config struct {
	RelayURL   string
	Credential string
	DaemonID   string
	WAL        *queue.WAL
	Registry   *event.Registry
	Logger     *slog.Logger
	// OnP2PSignal 收到手机的直连信令（offer）时的回调（serve 接线到直连
	// 引擎）。nil = 信令静默丢弃。
	OnP2PSignal func(wire.P2PSignal)
	// OnFeatures 收到服务端能力位时的回调（serve 接线到直连引擎，提取
	// "stun=<host:port>" 注入 STUN 保活）。nil = 忽略。**每轮连接周期去重**：
	// wait 响应每轮随行 features，不去重会每 25s 重启一次 STUN 保活循环
	// （SetSTUNServers 的旧循环 Stop→重建）；去重窗 = 连接周期（与 WSS 时代
	// hello_ack 每次重连触发一次的节奏一致）。
	OnFeatures  func([]string)
	BackoffMin  time.Duration
	BackoffMax  time.Duration
	WaitTimeout time.Duration
	BatchSize   int
	// HTTPClient 便于测试注入假 relay 客户端。注入时不按周期回收（连接池
	// 归注入方管理），地址监视与内置传输自愈也不生效（无拨号捕获）。
	HTTPClient *http.Client
	Now        func() time.Time
	// —— 传输自愈缝（2026-12-06 fake-ip TUN 案例）。零值 = 生产行为。——
	// InterfaceAddrs 注入接口表读取（本地地址监视用）；nil = net.InterfaceAddrs。
	InterfaceAddrs func() ([]net.Addr, error)
	// NetWatchInterval 地址监视节拍；0 = 1s；负值关闭监视。
	NetWatchInterval time.Duration
	// DialTimeout 拨号超时；0 = 15s。
	DialTimeout time.Duration
	// NewHTTPClient 注入每周期客户端工厂；nil = 内置工厂（全新连接池 +
	// keepalive 5s/3s×3 + h2 PING 健康检查 + 拨号捕获，周期结束回收）。
	NewHTTPClient func() *http.Client
	// h2 健康检查定尺缝（同包测试覆盖短值）；0 = 15s 发 PING / 10s 判死。
	h2SendPingTimeout time.Duration
	h2PingTimeout     time.Duration
	// TLS 校验跳过缝（同包 h2 测试服的自签证书）；生产恒 false。
	tlsInsecureSkipVerify bool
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

	mu           sync.Mutex
	status       Status
	lastSeenOK   time.Time
	seenFeatures []string
	inFlight     map[string]bool

	// —— 连接周期态（beginCycle/endCycle 维护）——
	cli               *http.Client            // 当前周期的客户端（周期外为 nil）
	cycleCancel       context.CancelCauseFunc // 当前周期取消函数（errLocalAddrGone 走快速重建）
	cycleAddrs        []net.Addr              // 本周期拨号捕获的链路本地地址
	firstDialLogged   bool                    // 周期内 via= 诊断日志只打首拨
	lastFeaturesFetch time.Time               // 上次成功拉取 /v1/features 的时刻（节流闸）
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
	// HTTPClient 为 nil 时不再建进程级共享客户端——改由 beginCycle 每周期
	// 经内置工厂新建（死连接不跨周期存活，见 transport.go 包注释）。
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
// 逐字一致（排障手册 grep 锚点）。附带本地地址监视：链路本地地址从接口表
// 消失（fake-ip TUN 拆除 / DHCP 换址）时取消在飞周期、不退避立即重建。
func (c *Client) Run(ctx context.Context) error {
	backoff := c.cfg.BackoffMin
	addrGoneStreak := 0 // 连续「本地地址消失」重启次数；首次零等待，之后指数退避
	watchCtx, watchStop := context.WithCancel(ctx)
	defer watchStop()
	go c.watchLocalAddrs(watchCtx)
	for {
		started := c.cfg.Now()
		cycleCtx, cycleCancel := context.WithCancelCause(ctx)
		c.mu.Lock()
		c.cycleCancel = cycleCancel
		c.mu.Unlock()
		err := c.runOnce(cycleCtx)
		cycleCancel(nil)
		c.mu.Lock()
		c.cycleCancel = nil
		c.mu.Unlock()
		if ctx.Err() != nil {
			return nil
		}
		// 地址监视取消的周期：runOnce 返回的是包装后的 context.Canceled，
		// 对外（日志/LastError）统一换成哨兵错误便于辨认。
		if errors.Is(context.Cause(cycleCtx), errLocalAddrGone) {
			err = errLocalAddrGone
		}
		c.setDisconnected(err)

		// 连接稳定超过 30 秒才重置退避，避免「连上即断」时高频重试。
		if c.cfg.Now().Sub(started) > 30*time.Second {
			backoff = c.cfg.BackoffMin
			addrGoneStreak = 0
		}
		if errors.Is(err, errLocalAddrGone) {
			// 接口表已换，退避只会白等——**首次**立即重建（retry_in=0 进日志
			// 便于对账）。但连续发生必须退避（2026-12-08 review）：地址监视若
			// 被抖动反复触发（接口地址在表里闪进闪出），零等待重启会让周期
			// 以亚秒级轮回——每周期打一次 /v1/features（限流 30/min）→ 429，
			// 而 429 计入 relay 的 banGuard（100 次/300s）→ **IP 被封 24h**。
			// v0.12.2 的重连风暴（1700 次）若发生在 features 拉取上线后，
			// 后果就是这个。连击计数保证：真实换网一次即走，抖动则指数收敛。
			addrGoneStreak++
			if addrGoneStreak == 1 {
				c.log.Warn("relay connection lost, reconnecting soon", "err", err, "retry_in", time.Duration(0))
			} else {
				wait := jitter(backoff)
				c.log.Warn("relay connection lost, reconnecting soon", "err", err,
					"retry_in", wait, "addr_gone_streak", addrGoneStreak)
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(wait):
				}
			}
		} else {
			addrGoneStreak = 0
			wait := jitter(backoff)
			c.log.Warn("relay connection lost, reconnecting soon", "err", err, "retry_in", wait)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
		}
		backoff *= 2
		if backoff > c.cfg.BackoffMax {
			backoff = c.cfg.BackoffMax
		}
	}
}

// runOnce 是一个「连接周期」：发送者 + 等待者两条协程，任一失败整体退场
// 交还给 Run 的退避循环（与原 WSS 的 read/write 双协程收敛同构）。周期级
// HTTP 客户端在此创建与回收——死连接不跨周期存活。
func (c *Client) runOnce(ctx context.Context) error {
	cli := c.beginCycle()
	defer c.endCycle(cli)
	c.log.Info("connected to relay", "url", c.cfg.RelayURL)

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	go func() { errCh <- c.senderLoop(connCtx) }()
	go func() { errCh <- c.waiterLoop(connCtx) }()

	// 能力位主动拉取：relay 只在 wait 有内容（200）时随行 features，安静期
	// 全是 204——新起的 daemon 可能长期收不到 features，STUN 保活不启动、
	// 直连无公网映射（2026-12-07 真机：重启后立即打洞必败）。周期初主动
	// GET /v1/features；与 wait 随行的 features 走同一份去重。
	// 节流闸（2026-12-08 review）：限流 30/min，而 429 计入 relay banGuard
	// （100 次/300s → 封 IP 24h）。正常 25s 一拍合 2.4/min 很安全，但周期
	// 若被抖动反复重启就会打爆。距上次成功拉取不足 minFeaturesInterval
	// 的周期跳过——上限被钉死在 ~12/min，无论周期抖得多厉害。
	if c.cfg.OnFeatures != nil && c.featuresFetchDue() {
		go c.fetchFeatures(connCtx)
	}

	err := <-errCh
	cancel()
	<-errCh
	return err
}

// featuresFetchDue 节流闸：距上次**成功**拉取不足 minFeaturesInterval 则
// 本周期跳过（失败不计入——拉不到就该下周期重试）。调用方持锁外调用。
func (c *Client) featuresFetchDue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.lastFeaturesFetch.IsZero() && c.cfg.Now().Sub(c.lastFeaturesFetch) < minFeaturesInterval {
		return false
	}
	return true
}

// fetchFeatures 周期初主动拉取能力位并派发（带 per-cycle 去重，与 wait
// 随行的同源）。任何失败静默跳过——下一周期再试；wait 随行的 features
// 仍是兜底路径。
func (c *Client) fetchFeatures(ctx context.Context) {
	u, err := endpointURL(c.cfg.RelayURL, "/v1/features")
	if err != nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Credential)
	resp, err := c.currentClient().Do(req)
	if err != nil {
		return
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var fr wire.FeaturesResponse
	if err := json.Unmarshal(data, &fr); err != nil || len(fr.Features) == 0 {
		return
	}
	c.mu.Lock()
	c.lastFeaturesFetch = c.cfg.Now() // 成功才记时刻：失败不计入节流窗
	if slices.Equal(fr.Features, c.seenFeatures) {
		c.mu.Unlock()
		return
	}
	c.seenFeatures = fr.Features
	c.mu.Unlock()
	c.cfg.OnFeatures(fr.Features)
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
		reqCtx, cancel := context.WithTimeout(ctx, requestBudgetFor(c.cfg))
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

		resp, err := c.currentClient().Do(req)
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
	// 能力位去重：比较与赋值必须同在锁内——fetchFeatures 协程会并发写
	// seenFeatures（2026-12-08 review 实锤：锁外读是 data race，-race 可复现）。
	// OnFeatures 仍在锁外调用（回调纪律：不持锁调回调，回调体慢不拖累 waiter）。
	if c.cfg.OnFeatures != nil {
		changed := false
		var features []string
		c.mu.Lock()
		if !slices.Equal(resp.Features, c.seenFeatures) {
			c.seenFeatures = resp.Features
			changed, features = true, resp.Features
		}
		c.mu.Unlock()
		if changed {
			c.cfg.OnFeatures(features)
		}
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
	resp, err := c.currentClient().Do(req)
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
