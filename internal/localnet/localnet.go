// Package localnet 处理 macOS 本地网络隐私授权（Local Network privacy,
// macOS 15+）对 Direct Link 的影响。
//
// 背景（2026-12-16 spike 实证,案例见 DevPilot 仓 Docs/bugs/2026-12-16-打洞时Mac弹本地网络授权.md）:
//   - hook 是 launchd agent,不在 TN3179 的自动豁免名单里(daemon 才豁免,
//     Terminal/SSH 里的命令行工具及其子进程也豁免——所以手跑 `serve` 永远
//     测不到这条权限路径,只有 launchd 拉起的 daemon 会撞上);
//   - daemon 启动期只做 relay HTTPS/公网 STUN/DNS,首个**局域网**操作发生在
//     第一次打洞(向手机的局域网候选外发 UDP),授权弹窗因此在打洞现场才弹,
//     用户正盯着手机等结果,Mac 屏幕上冒出的系统弹窗极易被忽略;
//   - 被拦的外发包在内核被静默丢弃,write 以 EHOSTUNREACH 浮出,没有专门的
//     errno,daemon 侧无法从错误语义归因;
//   - 授权按可执行文件**真实路径**记账(策略库 NEPathRule),uuidcache 只存
//     每个签名标识最新一个字节的 UUID——「新路径 + 新字节」必重弹,签名与
//     内嵌 Info.plist 都救不了裸二进制;「同一路径原地升级」则授权跟路径走,
//     不再弹(E1–E3)。
//
// 本包做两件事:serve 启动时主动触发系统弹窗(TN3179 官方手法:对链路本地
// 地址 UDP connect,不产生任何流量——install 收尾会自动拉起 serve,弹窗因此
// 出现在安装现场);以及 best-effort 读取系统策略库供 doctor 报告
// allowed/denied/undecided。策略库是私有格式(NSKeyedArchiver bplist),
// 解析失败一律降级 Unknown,绝不阻塞任何流程。
package localnet

import (
	"context"
	"log/slog"
)

// State 是本进程对本地网络权限的判定结果。
type State string

const (
	// StateUnknown 策略库读取/解析失败,或平台不支持——doctor 不报告该行。
	StateUnknown State = "unknown"
	// StateUndecided 还没有该身份的规则(或规则存在但用户尚未决定)。
	// 注意:未决定时系统**已经在拦截**(TN3179:弹窗待答期间先行拒绝)。
	StateUndecided State = "undecided"
	// StateAllowed 用户已允许。
	StateAllowed State = "allowed"
	// StateDenied 用户已拒绝。
	StateDenied State = "denied"
)

// RequestOnStart 在 serve 启动时触发一次本地网络授权弹窗(darwin 专属,
// 其余平台空操作)。找不到可触发的局域网地址(登录早期网卡未就绪)时按
// 预设节奏重试;已允许/已拒绝的身份系统不弹,等价于每身份最多弹一次,
// 因此这里刻意不加本地「已问过」标记,与系统语义保持一致。
func RequestOnStart(ctx context.Context, log *slog.Logger) { requestOnStart(ctx, log) }

// Supported 报告当前平台/系统版本是否受本地网络隐私管辖(darwin && >= 15)。
func Supported() bool { return supported() }

// CurrentState best-effort 判定本进程(按自身真实路径)的本地网络授权状态;
// 平台不支持或解析失败返回 StateUnknown。
func CurrentState() State { return currentState() }

// StateOf best-effort 判定**指定可执行文件**的授权状态。授权按真实路径
// 记账,诊断 daemon 时传 daemon 的稳定路径(daemon 在打洞,doctor 只是
// 命令行——两者在策略库里是两条身份)。不支持/解析失败返回 StateUnknown。
func StateOf(exe string) State { return stateOf(exe) }
