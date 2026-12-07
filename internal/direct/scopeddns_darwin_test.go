//go:build darwin

package direct

import "testing"

// TestParseScopedDNS scutil 输出解析：按 if_index 匹配 nameserver；无
// if_index 的块（global resolver）不泄漏进任何接口查询；双匹配块合并。
func TestParseScopedDNS(t *testing.T) {
	fixture := `DNS configuration (for scopes)
resolver #1
  nameserver[0] : 192.168.1.1
  if_index : 11 (en0)
  flags    : Request A records, Request AAAA records
  reach    : 0x00000002 (Reachable)

resolver #2
  domain : local
  flags    : Request A records, Request AAAA records

resolver #3
  nameserver[0] : 10.10.10.82
  if_index : 25 (utun7)
  flags    : Request A records
  reach    : 0x00000000 (Not Reachable)

resolver #1
  nameserver[0] : 192.168.1.1
  nameserver[1] : fe80::1%en0
  if_index : 11 (en0)
  flags    : Scoped, Request A records
`
	got := parseScopedDNS(fixture, 11)
	if len(got) == 0 {
		t.Fatal("en0(11) 应解析出 nameserver")
	}
	for _, s := range got {
		if s != "192.168.1.1" {
			t.Fatalf("混入非 en0 nameserver: %v", got)
		}
	}
	if got2 := parseScopedDNS(fixture, 25); len(got2) != 1 || got2[0] != "10.10.10.82" {
		t.Fatalf("utun7(25) 应为 10.10.10.82: %v", got2)
	}
	if got3 := parseScopedDNS(fixture, 99); len(got3) != 0 {
		t.Fatalf("不存在的 if_index 应为空: %v", got3)
	}
}

// TestResolveSTUNSpecIPLiteral IP 字面量免解析（DNS 与 fake-ip 无关路径）。
func TestResolveSTUNSpecIPLiteral(t *testing.T) {
	if got := resolveSTUNSpec("34.200.151.168:443", 99); got != "34.200.151.168:443" {
		t.Fatalf("IP 字面量应原样返回: %q", got)
	}
	if got := resolveSTUNSpec("no-port", 11); got != "" {
		t.Fatalf("无端口形态应返回空: %q", got)
	}
}
