//go:build !darwin

// scopeddns_other.go：非 darwin 平台无 bypass 场景（云主机没有 fake-ip
// TUN），解析恒失败 → 引擎沿用原 spec，keepalive 探测自行降级。
package direct

// resolveSTUNSpec 见 scopeddns_darwin.go 的契约注释。
func resolveSTUNSpec(spec string, ifaceIdx int) string { return "" }
