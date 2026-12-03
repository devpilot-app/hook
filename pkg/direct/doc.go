// Package direct 承载 DevPilot 的 P2P 直连能力：libp2p host 构建、STUN
// 公网映射探测、候选交换（信令载荷）与双方同时拨号、「直连流 → 本机 sshd」
// 字节管道。
//
// 定位（Stage 0 尖刺定型，台账见 Docs/direct-link-spike.md）：
//   - 只承载 DevPilot 自己的 SSH 会话（手机 → 用户自己 Mac 的 sshd），
//     不是 VPN、不是代理——hook 侧唯一的转发目标是本机回环的 sshd 端口；
//   - 打洞 = 双方互拨（mutual dialing）+ SimultaneousConnect 仲裁，候选经
//     WSS p2p_signal（Stage 2/3 接线）交换；不使用 relay/AutoNAT/mDNS，
//     不部署 libp2p circuit relay（既定拍板：第一期无中继兜底）；
//   - 安全锚点自下而上两层：libp2p 身份/Noise 握手（hook 侧经信令窗口校验
//     对端 peer ID）+ SSH 主机密钥 TOFU（端到端，经管道直达 sshd）。
//
// 三个从真机尖刺带进来的硬纪律（改回去必翻车）：
//  1. UDP 黑洞探测器必须关闭——重试窗打洞天然连续零响应，默认探测器
//     （100 拨 0 中）会锁死后续拨号（尖刺蜂窝格第 21 拍实证）；
//  2. 双方互拨必须带 SimultaneousConnect——裸互拨两侧把对方连接当重复
//     关闭（glare），全灭；
//  3. iOS 后台挂起会杀 socket 且 send() 静默丢包——拨号前用 STUN 验活，
//     僵死/换网就地重建（iOS 侧桥负责，本包提供探针原语）。
//
// 本包不 import hook 的任何 internal 包（iOS 桥按 hook tag 跨仓引用），
// 也不 import apns/wire（信令信封是 wire 层的事，这里只定义载荷本体）。
package direct
