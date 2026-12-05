package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// imdsFixture 起一个可编程假 IMDS,返回服务器与「元数据 GET 收到的最后一个
// token 头」记录(钉 v2 token 确实随 GET 走、v1 回落确实不带 token)。
func imdsFixture(t *testing.T, v2 bool, publicStatus int, publicBody, localBody string) (*httptest.Server, *string) {
	t.Helper()
	var seenToken string
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /latest/api/token", func(w http.ResponseWriter, _ *http.Request) {
		if !v2 {
			w.WriteHeader(http.StatusForbidden) // v1 旧实现:token 端点不存在/拒绝
			return
		}
		seenToken = "tok-" + t.Name()
		_, _ = w.Write([]byte(seenToken))
	})
	serve := func(body string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			seenToken = r.Header.Get("X-aws-ec2-metadata-token")
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(body))
		}
	}
	mux.HandleFunc("GET /latest/meta-data/public-ipv4", serve(publicBody, publicStatus))
	mux.HandleFunc("GET /latest/meta-data/local-ipv4", serve(localBody, http.StatusOK))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &seenToken
}

// withIMDS 把 imdsBaseURL/interfaceIPv4s 指向测试夹具,返回还原函数。
func withIMDS(t *testing.T, baseURL string, localIP string) {
	t.Helper()
	origURL, origTimeout, origIfaces := imdsBaseURL, imdsTimeout, interfaceIPv4s
	t.Cleanup(func() {
		imdsBaseURL, imdsTimeout, interfaceIPv4s = origURL, origTimeout, origIfaces
	})
	imdsBaseURL = baseURL
	imdsTimeout = time.Second
	if localIP == "" {
		interfaceIPv4s = func() []net.IP { return nil }
	} else {
		interfaceIPv4s = func() []net.IP { return []net.IP{net.ParseIP(localIP)} }
	}
}

// TestProbePublicIPV2 v2 全通:GET 带上 token,公网值通过双闸校验。
func TestProbePublicIPV2(t *testing.T) {
	srv, token := imdsFixture(t, true, http.StatusOK, "52.95.10.7\n", "10.10.0.5")
	withIMDS(t, srv.URL, "10.10.0.5")

	got := probePublicIP(context.Background(), imdsClient())
	if got != "52.95.10.7" {
		t.Fatalf("probe = %q, want 52.95.10.7(响应体带换行应被 trim)", got)
	}
	if *token == "" {
		t.Fatal("v2 模式下元数据 GET 必须携带 token")
	}
}

// TestProbePublicIPV1Fallback token 端点拒绝(旧元数据实现)回落 v1 裸路径。
func TestProbePublicIPV1Fallback(t *testing.T) {
	srv, token := imdsFixture(t, false, http.StatusOK, "52.95.10.7", "10.10.0.5")
	withIMDS(t, srv.URL, "10.10.0.5")

	if got := probePublicIP(context.Background(), imdsClient()); got != "52.95.10.7" {
		t.Fatalf("v1 回落失败: %q", got)
	}
	if *token != "" {
		t.Fatalf("v1 回落不应携带 token,实际 %q", *token)
	}
}

// TestProbePublicIPRejections 校验双闸:public-ipv4 404 / 值非公网 / 垃圾体 /
// local-ipv4 与网卡不符,一律空串——宁可不上报,不报一个连不到的地址。
func TestProbePublicIPRejections(t *testing.T) {
	cases := []struct {
		name         string
		publicStatus int
		publicBody   string
		localBody    string
	}{
		{"public-ipv4 404(无公网 IP 的实例)", http.StatusNotFound, "", "10.10.0.5"},
		{"public 值是私有地址(伪造/错配)", http.StatusOK, "172.31.42.119", "10.10.0.5"},
		{"public 值是链路本地", http.StatusOK, "169.254.169.254", "10.10.0.5"},
		{"public 值是垃圾体", http.StatusOK, "not-an-ip", "10.10.0.5"},
		{"local-ipv4 与网卡不符(别家云/伪造应答)", http.StatusOK, "52.95.10.7", "10.99.0.9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := imdsFixture(t, true, c.publicStatus, c.publicBody, c.localBody)
			withIMDS(t, srv.URL, "10.10.0.5")
			if got := probePublicIP(context.Background(), imdsClient()); got != "" {
				t.Fatalf("应拒绝并返回空串,得到 %q", got)
			}
		})
	}
}

// TestProbePublicIgnoresProxyEnv 元数据客户端不吃 http_proxy 环境变量:
// 默认传输会被代理环境变量把链路本地请求送进代理(客户端 Proxy 必须 nil)。
func TestProbePublicIgnoresProxyEnv(t *testing.T) {
	srv, _ := imdsFixture(t, true, http.StatusOK, "52.95.10.7", "10.10.0.5")
	withIMDS(t, srv.URL, "10.10.0.5")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")

	if got := probePublicIP(context.Background(), imdsClient()); got != "52.95.10.7" {
		t.Fatalf("代理环境变量不得影响元数据探测,得到 %q", got)
	}
}

// TestRefreshPublicIP 常驻协程:平台闸关死直接返回;闸开时首个成功探测落缓存,
// 失败窗口走完静默放弃。
func TestRefreshPublicIP(t *testing.T) {
	origProbe, origIfaces, origBackoffs := publicProbeEnabled, interfaceIPv4s, metaRetryBackoffs
	defer func() { publicProbeEnabled, interfaceIPv4s, metaRetryBackoffs = origProbe, origIfaces, origBackoffs }()

	logger := discardLogger()
	t.Run("平台闸关死不探测", func(t *testing.T) {
		srv, _ := imdsFixture(t, true, http.StatusOK, "52.95.10.7", "10.10.0.5")
		withIMDS(t, srv.URL, "10.10.0.5")
		publicProbeEnabled = func() bool { return false }
		metaRetryBackoffs = []time.Duration{0}

		p := &HostInfoProvider{}
		p.RefreshPublicIP(context.Background(), logger)
		if p.snapshotMetaIP() != "" {
			t.Fatalf("darwin 平台闸下不得探测,缓存 %q", p.snapshotMetaIP())
		}
	})

	t.Run("首个成功落缓存后随 ctx 退出", func(t *testing.T) {
		srv, _ := imdsFixture(t, true, http.StatusOK, "52.95.10.7", "10.10.0.5")
		withIMDS(t, srv.URL, "10.10.0.5")
		publicProbeEnabled = func() bool { return true }
		metaRetryBackoffs = []time.Duration{0}

		p := &HostInfoProvider{}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.RefreshPublicIP(ctx, logger)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for p.snapshotMetaIP() == "" && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ctx 取消后 RefreshPublicIP 未退出")
		}
		if p.snapshotMetaIP() != "52.95.10.7" {
			t.Fatalf("首个成功探测应落缓存,得到 %q", p.snapshotMetaIP())
		}
	})

	t.Run("启动窗走完仍无元数据即放弃", func(t *testing.T) {
		srv, _ := imdsFixture(t, true, http.StatusNotFound, "", "10.10.0.5")
		withIMDS(t, srv.URL, "10.10.0.5")
		publicProbeEnabled = func() bool { return true }
		metaRetryBackoffs = []time.Duration{0, time.Millisecond, time.Millisecond}

		p := &HostInfoProvider{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.RefreshPublicIP(context.Background(), logger)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("非云机器应在有限重试后退出")
		}
		if p.snapshotMetaIP() != "" {
			t.Fatalf("全失败不得落缓存,得到 %q", p.snapshotMetaIP())
		}
	})
}

// discardLogger 静音 slog(测试不刷 stderr)。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
