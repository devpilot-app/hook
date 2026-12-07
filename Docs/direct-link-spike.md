# Direct Link 可行性尖刺台账（原 spike-direct/README.md）

一次性验证代码（方案 Stage 0）。方案全文见
`~/.claude/plans/apple-acs-5-4-tailscale-tailscale-app-p-generic-cosmos.md`。

> 本文件是原 `DevPilot_App/spike-direct/README.md` 的保留副本（2026-12-03
> 尖刺目录随产品验收删除，代码未入库、台账留档于此）。文中的路径、构建
> 命令均属当时的一次性尖刺，产品实现见 `pkg/direct` 与 mobile 仓
> `Scripts/P2PBridge`。

## 已验证（macOS 本机，2026-11-30）

| 假设 | 结论 |
|---|---|
| 1. QUIC 拨号复用监听 socket | ✅ macOS：`reuseport available: true`；拨号 local 端口 == 监听端口（v4 与 v6 双路径确认）→ STUN 从同一 socket（`SharedNonQUICPacketConn`）测得的映射对打洞有效 |
| 1b. STUN 共用 socket | ✅ google/cloudflare 双服务器均返回映射；本机 NAT 为锥形（映射端口 == 本地端口 57131→57131）；`nonQUICPacketConn` 支持 `SetReadDeadline`（context deadline 实现），超时用 deadline 不用 goroutine 竞速——并发探测会互相抢包，STUN 探测必须串行 |
| libp2p v0.52.0 过 gomobile | ✅ `gomobile bind -target=ios` 成功；未 strip 146MB，`-s -w` strip 后 **真机 slice 26MB**（sim slice 50MB，含 x86_64） |
| 打洞链路 + echo | ✅ loopback：直连 14ms，echo 16MB 往返 575ms（27.8 MB/s） |
| 3. Citadel UDS | ✅ `swift-udstest/`：Go 桥 UDS → 本机 sshd（真 Remote Login），SSH 握手全链路走通，错密码按预期被拒（`allAuthenticationOptionsFailed`） |
| 2. DNS64 | 待真机 IPv6-only 网络 |

**⚠️ Citadel 集成陷阱（产品化 Stage 5 必须遵守）**：四参重载
`SSHClient.connect(on:authenticationMethod:hostKeyValidator:)` 的
`SSHClientSession.init` 同步立即构造 `NIOLoopBoundBox`
（`preconditionInEventLoop`），从普通 async 上下文调用必 SIGTRAP
（崩溃报告栈实证）。**必须用 `connect(on:settings:)`**——它把 session 构造
放进 `authenticated` future 回调（future 回调天然在 event loop 执行）。
`makeFutureWithTask` 的 body 不在 loop 上跑（同样实证），救不了。

## 用法

```bash
# 假设 1（单进程，本机即可）
GOWORK=off go build -o bin/spike-direct . && ./bin/spike-direct probe-h1

# 两机打洞（文件手工交换当信令）
# A 机:
./bin/spike-direct listen -out a.json
# 把 a.json 拷到 B 机后:
./bin/spike-direct dial -peer a.json -out b.json -mb 16

# 假设 3（UDS → 本机 sshd + Swift Citadel 真握手）
./bin/spike-direct serve-uds
cd swift-udstest && swift run -c release spike-udstest /tmp/spike-ssh.sock

# iOS xcframework（构建脚本产品化时入 DevPilot/Scripts/）
GOWORK=off PATH="/Users/eric/go/1.24.4/bin:$PATH" GOTOOLCHAIN=auto \
  gomobile bind -target=ios -iosversion=18.0 -ldflags="-s -w" -o build/P2PSpike.xcframework ./bridge
```

构建注意（全部踩过）：
- `GOWORK=off` 必须设——`~/Desktop/go.work` 指向已改名的旧仓库目录；
- 先 `go get github.com/libp2p/go-libp2p@v0.52.0` 再 `go mod tidy`——注册表里残留历史独立
  模块 `go-libp2p/core`（最新 v0.43.0-rc2），空 go.mod 直接 tidy 会走最长前缀发现把它
  拉进构建列表造成 ambiguous import；
- 新版 gomobile 要求 `go get -tool golang.org/x/mobile/cmd/gobind`（tool 指令入 go.mod）；
- go-libp2p 的 quic 包与 quic-go 包名冲突，import 需显式别名 `libp2pquic`；
- pion/stun v3 的成功应答常量是 `stun.BindingSuccess`（不是 BindingResponse）。

## iOS 测试壳（2026-11-30 起并入 DevPilot 工程）

**现位置：DevPilot 仓的 `DevPilotSpike` target**（`DevPilot/Spike/SpikeApp.swift` +
`Scripts/P2PSpike.xcframework`，.gitignore 已收录；独立壳 ios-shell/ 已删除——用户
拍板不放独立 app，并入主工程隔离为第二 target，主 target 零 libp2p 污染）。
Xcode 选 `DevPilotSpike` scheme 真机 Run 即用；本机无 provisioning profile，CLI
签名不可用，必须 GUI（同主 App 签名团队，自动挡）。

gomobile 桥是 C 自由函数 + 位置参数 + NSErrorPointer（**未**桥接成 throws，编译
探针实证）；target 模块名 `DevPilotSpike` ≠ 桥模块名 `P2PSpike`（同名 self-import
会让桥符号全部不可见，实锤过）。

框架重建（产物落 `DevPilot/Scripts/P2PSpike.xcframework`）：
```bash
cd spike-direct && GOWORK=off PATH="/Users/eric/go/1.24.4/bin:$PATH" GOTOOLCHAIN=auto \
  gomobile bind -target=ios -iosversion=18.0 -ldflags="-s -w" \
  -o ../DevPilot/Scripts/P2PSpike.xcframework ./bridge
```

**模拟器端到端已验证**（iPhone 17 sim ↔ 本机 pair，同 LAN 格）：
iPhone 第 1 拍 947ms 直连、16MB echo 614ms（26 MB/s）、`local_port == 监听端口`
（假设 1 在 gomobile 运行时同样成立）；Mac 第 1 拍 25ms。STUN 观察：sim 侧映射
端口被改写（59821→58973），Mac 直跑则保持（57131→57131）——NAT 行为按 socket
有差异，真机蜂窝格更有意义。

真机操作流：
1. Xcode 打开 `DevPilot.xcodeproj`，scheme 选 **DevPilotSpike**，真机 Run；
2. Mac：`./bin/spike-direct pair -peer phone.json -out mac.json -wait 180s`（先起等 iPhone 候选）；
3. App：Prepare → `Copy for the Mac`（AirDrop 传 phone.json 给 Mac）→
   Mac 起 pair 后把 mac.json 内容粘进 `Mac candidates` → 点 Punch
   （pair 在重试窗内自动对拍）；
4. 记录 Result（attempts / connect_ms / local-remote addr / echo_mbps）。

自动模式（尖刺自动化专用，产品化删除）：`-autoPrepare` / `-autoPunch` /
`-autoFull`（候选经沙盒 tmp 文件 `spike_self.json`/`spike_peer.json` 交换，结果落
`spike_result.json`——模拟器端到端就是这么驱动的）。

## 真机矩阵台账（2026-11-30/12-01，已收官 → GO）

| 格 | 结果 | 备注 |
|---|---|---|
| 同 LAN（模拟器桥验证） | ✅ | 947ms 直连 / 26 MB/s echo |
| 同 LAN（真机，手机连家宽 Wi-Fi） | ✅ | 第 2 拍 96ms；重跑第 1 拍 134ms；v6 同前缀本地直达 |
| **蜂窝↔家宽** | **✅ 多轮成功（IPv6 直连）** | 0.25–1.6s 建连；手机蜂窝 v6 ↔ 家宽原生 v6，零 NAT |
| macOS 防火墙开 + 隐身模式 | ✅ | 用户实测通过 |
| v4 打洞（蜂窝↔家宽） | ❌ 物理不可解 | 移动蜂窝 CGNAT 按目的地改写端口（6339/10840/8338+61811 多轮实证）× 家宽过滤严格；Tailscale 同场景也转中继 |
| 家宽原生 v6 | ⚠️ 代理 TUN 会遮蔽 | fake-ip TUN（198.18.0.1）把家宽原生 v6 藏掉；关代理即恢复。开代理的用户如实报不可达 |

**首拍失败≈路由收敛**：同 LAN 首拍出现 `sendmsg: no route to host`（手机刚入网 ND 未收敛），第 2 拍即通——重试窗设计正确覆盖。

**踩坑记录（重测必读）**：
1. **代理 TUN 是头号污染源**——两端都必须彻底关（手机含 设置→VPN 开关），判定标准：Prepare 后候选里不得再出现 `198.18.0.1`。
   **⚠️ 阶段②（hook v0.13.0 起）Mac 侧语义更新**：fake-ip TUN 在场时引擎自动重建并把 QUIC/STUN 的 UDP 绑到物理接口（`IP_BOUND_IF`），打洞与 STUN 直出物理网卡、候选不再有假地址——**Mac 开代理不再要求关掉**（kill switch / 全局捕获类仍会如实报不可达）。手机侧仍需关（阶段③）。实现：`pkg/direct` 的 `BindIfaceIndex` + `ProbeBindIface`（绑接口 + UDP connect 探默认路由，尖刺验证）；引擎 bypass 监视见 `internal/direct/engine.go`（fake-ip 接口地址翻转触发重建，身份/端口复用）；STUN 域名经 `scutil` scoped resolver 绑接口解析（`internal/direct/scopeddns_darwin.go`，fake-ip DNS 会答假地址）。
2. **go-libp2p UDP 黑洞探测器**：连续 100 拨零响应会锁死后续 UDP 拨号（重试窗打洞天然触发）——尖刺已用巨大 N 关闭；产品化同样要关或按网络切换重建 host。
3. **glare**：双方同时互拨必须带 `WithSimultaneousConnect`（swarm 对入站优先仲裁）；裸互拨两侧互关全灭。
4. **iOS 后台挂起引擎**：App 切后台几分钟后 socket 被杀/冻结，且可能**伴随网络迁移**（蜂窝↔Wi-Fi 跳变、CGNAT 重绑、v6 地址轮换）。尖刺桥的处理：Punch 前 STUN 验活（探不通/映射变了=重建引擎），重建后等 3s 网络收敛再拍；传输层死亡（`transport closed`/`socket is not connected`，Darwin 接口掉线的典型报错）触发自愈重试。产品语义（前台按需起引擎 + relay 信令每次刷新双向候选）天然覆盖此类。
5. **echo 是测量手段不是目标**：蜂窝上大 echo 容易被切后台打断，失败不推翻打洞成功（桥已改为 best-effort，`echo_error` 单独标注）；默认样本 4MB。

## 待测（按优先级）

1. 蜂窝↔家宽 ×3-5 次复测（成功率/时延统计）
2. 同 LAN 真机一轮（流程完整性）
3. macOS 应用防火墙开 + 隐身模式（`sudo /usr/libexec/ApplicationFirewall/socketfilterfw --setglobalstate on --setblockall off`；先 `--getglobalstate` 看现状）→ 重测 LAN 与蜂窝格
4. （可选）双 NAT：手机蜂窝 ↔ Mac 挂别的 Wi-Fi
5. 后台 2 分钟回前台重打洞（产品已有重连链，验证即可）
