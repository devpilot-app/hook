package direct

// 直连协议常量。版本纪律：流协议 ID 升级 = 不兼容变更，两端必须同步发布
//（hook tag 与 iOS 桥引用同一 tag，天然同版本）；信令载荷用 Version 字段
// 做加性演进，旧端忽略未知字段。

// ProtocolID 是直连字节流的 libp2p 协议 ID。流上没有应用层 hello——对端
// 身份由 libp2p 握手保证（闸门 + 窗口校验），流建立后立即开始 SSH 字节，
// 管道目标是 hook 配置的本机 sshd，对端无权指定。
const ProtocolID = "/devpilot/direct/1.0.0"

// SignalVersion 是信令载荷（Signal）的协议版本。
const SignalVersion = 1

// 信令阶段：手机先发 offer（附带自己候选 + 发起请求），hook 回 answer
//（附带自己候选）。之后双方各自 Dial（互拨，见 rendezvous.go）。
const (
	PhaseOffer  = "offer"
	PhaseAnswer = "answer"
)
