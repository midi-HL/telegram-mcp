# ntgcalls Sidecar 后备设计（简版）

## 背景

主链路通过 gotd 原生通话 + UDP reflector 建立媒体通道。若 Telegram 侧不提供 reflector（`UDPReflector` 不可用或被服务端拒绝），现有纯 Go 音频链路无法完成 NAT 穿透，需要后备方案。

## 后备架构：ntgcalls 原生库 sidecar

- 由一个独立的 sidecar 进程加载 ntgcalls 原生库（基于 WebRTC），负责实际的通话媒体协商、ICE/DTLS-SRTP 与编解码。
- 主进程不再直接处理媒体，仅通过本地 IPC（如 stdin/stdout 上的 JSON 行协议或 unix socket）向 sidecar 下发“接听 / 挂断 / 发送音频 / 接收音频”指令。
- 现有 `dialInvoker` 对协议的处理保持不变（强制关闭 `UDPReflector`），是否走 sidecar 由开关决定。

## 信令桥

- sidecar 使用独立的 Telethon 会话（专用 session 文件）承载信令：处理 `phone.requestCall` / `phone.acceptCall` / `phone.confirmCall` / `phone.discardCall` 等。
- 与主 gotd 会话解耦，避免信令与现有 MCP 账号操作相互干扰；两者通过本地 IPC 为主进程同步通话状态。
- 需要收敛生命周期：sidecar 退出或通话结束时，主进程负责清理对端状态与 IPC 连接。

## 音频接口

- sidecar 与主进程之间以 **PCM 48k**（48 kHz、单声道、16-bit）交换音频，进出方向统一为该格式。
- 入方向（用户说话）→ 现有 ASR：把 sidecar 输出的 PCM 48k 送入现有识别流程（必要时重采样）。
- 出方向（TTS 回复）→ sidecar：把现有 TTS 产生的音频转为 PCM 48k 后交给 sidecar 播放。
- 采样率/声道/位深在边界处显式转换，避免 sidecar 之外的链路改动。

## 体积与运行风险

- ntgcalls 预编译 wheel 较大，**arm64 wheel** 体积明显，需评估镜像/分发体积与冷启动时间。
- 目标环境若为 **proot**（无真实内核命名空间/低权限），原生库可能受 epoll、线程、`/dev` 及网络能力限制，存在启动失败或 ICE 失败风险；上线前需在目标镜像实测。

## 启用开关

- 提供显式开关（如配置项 `CALL_SIDECAR_ENABLED`，默认关闭），仅在检测到 reflector 不可用且 sidecar 可用时启用。
- 关闭时保持现有纯 Go 链路；开启后由 sidecar 接管媒体，任一环节失败可回退并明确报错，避免静默降级。
