package agent

import (
	"net"
	"testing"
	"time"
)

// TestHostInfoProviderTTL 未过期返回缓存,过期后重探。
func TestHostInfoProviderTTL(t *testing.T) {
	// 注入固定内核名,重探结果确定化(真机上内核 hostname 可能是 bogon
	// 伪值,被 RoutableHostname 滤成空,原「重探必非空」断言会误炸)。
	origKernel := kernelHostname
	kernelHostname = func() string { return "fresh-host" }
	defer func() { kernelHostname = origKernel }()

	base := time.Unix(1_700_000_000, 0)
	now := base
	p := &HostInfoProvider{interval: time.Minute, now: func() time.Time { return now }}
	p.info = HostInfo{Hostname: "stale-host"}
	p.stamp = base

	// 未到刷新周期:原样返回缓存。
	if got := p.Get(); got.Hostname != "stale-host" {
		t.Fatalf("TTL 内应返回缓存,得到 %q", got.Hostname)
	}

	// 推进时钟越过周期:触发重探,拿到注入的新名字。
	now = base.Add(2 * time.Minute)
	got := p.Get()
	if got.Hostname != "fresh-host" {
		t.Fatalf("过期后应重探,得到 %q", got.Hostname)
	}
	// 重探后回到 TTL 内,再次 Get 不应改变时间戳语义(仍是新快照)。
	if again := p.Get(); again != got {
		t.Fatalf("同周期内两次 Get 应一致: %+v vs %+v", again, got)
	}
}

// TestPrimaryIPv4PrivateOrEmpty 锁死不变量:要么探测失败为空,
// 要么必须是内网 IPv4(绝不回填公网/环回地址)。
func TestPrimaryIPv4PrivateOrEmpty(t *testing.T) {
	ipStr := primaryIPv4()
	if ipStr == "" {
		return // 容器/无内网环境合法
	}
	ip := net.ParseIP(ipStr)
	if ip == nil || ip.To4() == nil {
		t.Fatalf("primaryIPv4 返回非 IPv4: %q", ipStr)
	}
	if ip.IsLoopback() {
		t.Fatalf("不得返回环回地址: %q", ipStr)
	}
	for _, n := range privateIPv4Nets {
		if n.Contains(ip.To4()) {
			return
		}
	}
	t.Fatalf("返回了非内网地址: %q", ipStr)
}

// TestIsPublicIPv4 表驱动:非公网段(含 CGNAT、198.18/15 代理 fake-ip、
// 文档段)一律否决;真公网放行。IsGlobalUnicast 会把前两类当公网,不适用。
func TestIsPublicIPv4(t *testing.T) {
	cases := []struct {
		ip     string
		public bool
	}{
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"172.31.42.119", false}, // EC2 VPC 私有地址(用户截图实证的形态)
		{"192.168.1.1", false},
		{"100.64.0.1", false},  // CGNAT(Tailscale 覆盖网同段)
		{"169.254.1.1", false}, // 链路本地(IMDS 网段)
		{"127.0.0.1", false},
		{"0.0.0.0", false},
		{"198.18.0.1", false},  // 代理 TUN fake-ip
		{"203.0.113.9", false}, // 文档段 TEST-NET-3
		{"192.0.2.9", false},   // 文档段 TEST-NET-1
		{"224.0.0.1", false},   // 组播
		{"240.0.0.1", false},   // 保留
		{"52.95.10.7", true},
		{"1.2.3.4", true},
		{"8.8.8.8", true},
	}
	for _, c := range cases {
		if got := isPublicIPv4(net.ParseIP(c.ip)); got != c.public {
			t.Errorf("isPublicIPv4(%s) = %v, want %v", c.ip, got, c.public)
		}
	}
	if isPublicIPv4(net.ParseIP("::1")) {
		t.Error("IPv6 一律否决(本字段只收 IPv4)")
	}
	if isPublicIPv4(nil) {
		t.Error("nil 否决")
	}
}

// TestBoundPublicIPv4PlatformGate 平台闸(2026-12-05 拍板:只有云服务器报
// 公网,Mac 恒空)与注入接口下的取值:闸关死返回空;闸开时取首个公网地址,
// 纯内网机器(AWS 私有子网形态)返回空。
func TestBoundPublicIPv4PlatformGate(t *testing.T) {
	pub := net.ParseIP("52.95.10.7")
	priv := net.ParseIP("172.31.42.119")
	origProbe, origIfaces := publicProbeEnabled, interfaceIPv4s
	defer func() { publicProbeEnabled, interfaceIPv4s = origProbe, origIfaces }()

	publicProbeEnabled = func() bool { return false }
	interfaceIPv4s = func() []net.IP { return []net.IP{pub} }
	if got := boundPublicIPv4(); got != "" {
		t.Fatalf("平台闸关死必须恒空(Mac 只报内网),得到 %q", got)
	}

	publicProbeEnabled = func() bool { return true }
	interfaceIPv4s = func() []net.IP { return []net.IP{priv, pub} }
	if got := boundPublicIPv4(); got != "52.95.10.7" {
		t.Fatalf("闸开时应取网卡直绑公网地址,得到 %q", got)
	}
	interfaceIPv4s = func() []net.IP { return []net.IP{priv, net.ParseIP("192.168.1.1")} }
	if got := boundPublicIPv4(); got != "" {
		t.Fatalf("纯内网机器应返回空,得到 %q", got)
	}
}

// TestHostInfoGetMergesMetaIP Get 合并云元数据缓存:直绑优先,直绑为空时
// 回落 metaIP;TTL 重探整体覆盖 info 也不丢 metaIP;collectHostInfo 不做
// 网络 I/O(公网值全部来自注入/后台缓存)。
func TestHostInfoGetMergesMetaIP(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	now := base
	p := &HostInfoProvider{interval: time.Minute, now: func() time.Time { return now }}
	origIfaces, origProbe := interfaceIPv4s, publicProbeEnabled
	defer func() { interfaceIPv4s, publicProbeEnabled = origIfaces, origProbe }()
	interfaceIPv4s = func() []net.IP { return []net.IP{net.ParseIP("10.0.0.5")} } // 纯内网
	publicProbeEnabled = func() bool { return true } // 开发机是 darwin:注入开闸驱动直绑路径

	p.info = collectHostInfo()
	p.stamp = base
	p.setMetaIP("52.95.10.7")
	if got := p.Get(); got.PublicIP != "52.95.10.7" || got.PrimaryIP != "10.0.0.5" {
		t.Fatalf("Get 应回落云元数据缓存: %+v", got)
	}
	// TTL 过期重探:info 被整体覆盖,metaIP 仍在(这是 metaIP 独立字段的理由)。
	now = base.Add(2 * time.Minute)
	if got := p.Get(); got.PublicIP != "52.95.10.7" {
		t.Fatalf("TTL 重探不得丢云元数据缓存: %+v", got)
	}
	// 直绑公网优先于元数据缓存。
	p.setMetaIP("8.8.8.8")
	interfaceIPv4s = func() []net.IP { return []net.IP{net.ParseIP("52.44.10.2")} }
	p.info = collectHostInfo()
	if got := p.Get(); got.PublicIP != "52.44.10.2" {
		t.Fatalf("网卡直绑公网应优先于云元数据缓存: %+v", got)
	}
}
