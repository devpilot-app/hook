// 云实例元数据公网 IP 探测:只有云服务器上报 public_ip(2026-12-05 拍板,
// darwin 平台闸在 RefreshPublicIP 入口收口)。v1 只做 AWS IMDS——IMDSv2
// 优先、v1 回落。
//
// 口径是「可入站到达本机」的公网 IPv4,来源只有权威渠道(云元数据)。
// 不问 relay 观测 IP / STUN 映射:那是出口地址——NAT 网关 EIP、路由器
// WAN 口、代理出口都不是这台机器,拿去预填 SSH 目标会连到别人。
package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

// imdsBaseURL / imdsTimeout / metaRetryBackoffs 独立成变量供测试注入
// (同 interfaceIPv4s / publicProbeEnabled 惯例)。
var (
	imdsBaseURL = "http://169.254.169.254"
	imdsTimeout = 2 * time.Second
)

// metaRetryBackoffs 是启动期有限重试的间隔序列:盖住「开机晚于网络就绪」
// 的机器(约 15 分钟窗口)。窗口走完仍无元数据(非云机器的常态)即放弃,
// 不再无限期打扰链路本地地址——部分 EDR 会对反复探测 169.254.169.254 告警。
var metaRetryBackoffs = []time.Duration{
	0, 5 * time.Second, 15 * time.Second, 30 * time.Second,
	70 * time.Second, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
}

// imdsClient 元数据专用 HTTP 客户端。Proxy 必须显式 nil:默认传输吃
// http_proxy 环境变量,会把链路本地请求送进代理;DisableKeepAlives 不留
// 链路本地长连接。整次请求由 Timeout 兜底。
func imdsClient() *http.Client {
	return &http.Client{
		Timeout: imdsTimeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
}

// RefreshPublicIP 常驻协程(serve 以 `go` 启动):启动期按 metaRetryBackoffs
// 有限重试,拿到首个公网 IP 后按 hostInfoRefreshInterval 周期重探,追踪 EIP
// 换绑;启动窗走完仍无元数据即静默退出(非云机器)。darwin 直接返回。
// 只写 provider 缓存,审批路径的 Get 永不等待本协程。
func (p *HostInfoProvider) RefreshPublicIP(ctx context.Context, logger *slog.Logger) {
	if !publicProbeEnabled() {
		return
	}
	client := imdsClient()
	detected := false
	for _, wait := range metaRetryBackoffs {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if ip := probePublicIP(ctx, client); ip != "" {
			p.setMetaIP(ip)
			logger.Info("cloud metadata public ip detected", "ip", ip)
			detected = true
			break
		}
	}
	if !detected {
		logger.Debug("no cloud metadata public ip (not a cloud instance?)")
		return
	}
	t := time.NewTicker(hostInfoRefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ip := probePublicIP(ctx, client); ip != "" && ip != p.snapshotMetaIP() {
				p.setMetaIP(ip)
				logger.Info("cloud metadata public ip changed", "ip", ip)
			}
		}
	}
}

// probePublicIP 探测一次 AWS IMDS,返回校验通过的公网 IPv4;任何一步失败
// 返回空串。v2(PUT token)失败回落 v1(无 token 头)。
//
// 校验双闸:public-ipv4 必须通过 isPublicIPv4;local-ipv4 必须等于本机某张
// 网卡的地址——自证应答方就是本机所在 hypervisor,挡掉代理 TUN 把链路本地
// 请求送进别家云、以及链路本地的伪造应答。
func probePublicIP(ctx context.Context, client *http.Client) string {
	token := imdsToken(ctx, client)
	publicIP, err := imdsGet(ctx, client, token, "/latest/meta-data/public-ipv4")
	if err != nil {
		return ""
	}
	ip := net.ParseIP(publicIP)
	if ip == nil || !isPublicIPv4(ip) {
		return ""
	}
	localIP, err := imdsGet(ctx, client, token, "/latest/meta-data/local-ipv4")
	if err != nil {
		return ""
	}
	loc := net.ParseIP(localIP)
	if loc == nil {
		return ""
	}
	for _, cand := range interfaceIPv4s() {
		if cand.Equal(loc) {
			return publicIP
		}
	}
	return ""
}

// imdsToken 取 IMDSv2 会话 token;失败(旧元数据实现/容器 hop 限制)返回
// 空串走 v1 裸路径。
func imdsToken(ctx context.Context, client *http.Client) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, imdsBaseURL+"/latest/api/token", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "300")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// imdsGet 一次 GET 元数据路径,返回 trim 后的响应体(限 64 字节,防异常应答)。
func imdsGet(ctx context.Context, client *http.Client, token, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imdsBaseURL+path, nil)
	if err != nil {
		return "", err
	}
	if token != "" {
		req.Header.Set("X-aws-ec2-metadata-token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("imds %s: HTTP %d", path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// SnapshotHostInfo 是一次性进程(pair / doctor)取主机身份快照的导出入口:
// 纯系统调用,不做网络 I/O,随取随得。常驻 daemon 走带 TTL 的
// HostInfoProvider;这里每次都现探——pair 一辈子只跑一次,没有缓存的价值。
func SnapshotHostInfo() HostInfo {
	return collectHostInfo()
}

// ProbeCloudPublicIP 是一次性进程探测云元数据公网 IP 的导出入口(pair 用):
// 现探一次,预算 timeout,失败/超时/非云机器一律空串,绝不阻塞调用方。
//
// 受 publicProbeEnabled 平台闸约束(darwin 直接返回空):Mac 一律不探测,
// 与常驻 daemon 的 RefreshPublicIP 同一条口径。pair 不能依赖常驻 daemon 的
// 缓存——pair 可以在 install 之前执行,容器里服务注册也可能失败。
func ProbeCloudPublicIP(ctx context.Context, timeout time.Duration) string {
	if !publicProbeEnabled() {
		return ""
	}
	if timeout <= 0 {
		timeout = imdsTimeout
	}
	// 独立 client:pair 的预算比常驻 daemon 的单次探测可能更短,不能共用 Timeout。
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return probePublicIP(ctx, client)
}
