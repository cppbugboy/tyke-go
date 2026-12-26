package common

// 本文件定义"传输层 ↔ 协议层"的唯一契约：字节流变成逻辑消息。
//
// 为什么需要它：传输层（Linux epoll / Windows IOCP + 命名管道 / AF_UNIX）
// 只该搬运字节；帧边界、分片重组、批量帧原子性都属于协议语义。历史上这些
// 判断散落在各平台实现里，换一种编码就要改三个后端。
//
// 依赖方向（与 C++ 侧 tyke/common/frame_consumer.h 同构）：
//
//	transport ──push 字节──▶ FrameConsumer ◀──实现── protocol
//	                              │
//	                              └──push 逻辑消息──▶ MessageDispatch（派发队列/背压）
//
// FrameCodec 把"长度前缀"这一件事抽象成两个数值，传输层因此对
// tyke 的 5B 帧头一无所知。

// FrameCodec 描述一种"长度前缀帧"的边界规则。
type FrameCodec interface {
	// PrefixSize 是长度前缀的字节数（tyke 为 4）。
	PrefixSize() int
	// PeekFrameLen 从长度前缀算出整帧字节数（含前缀本身）。
	PeekFrameLen(prefix []byte) (totalLen uint32, ok bool)
	// MaxFrameLen 是单帧允许的最大字节数（超长即断连，防 DoS）。
	MaxFrameLen() uint32
}

// MessageDispatch 是"已完整逻辑消息"的投递出口。
//
// 由传输层实现（它持有每连接的派发队列与背压策略）。返回 false 表示
// "别再喂了"（队列满/停机），传输层应关闭该连接。
type MessageDispatch interface {
	// OnMessage 交付一条完整逻辑消息（协议字节：28B 头 + 元数据 + 内容）。
	OnMessage(clientId ClientId, message []byte) bool
	// OnBatch 交付一整条批量帧载荷（未拆分，由派发器按整帧判定上限后拆）。
	OnBatch(clientId ClientId, batchPayload []byte) bool
}

// FrameState 是每连接协议状态的不透明句柄（分片重组等），内容由协议层定义。
type FrameState interface {
	// Reset 丢弃未完成的重组状态（连接关闭时调用）。
	Reset()
}

// ClientConsumeOutcome 是客户端侧一次消费的结果。
type ClientConsumeOutcome struct {
	// GotMessage 表示本轮解析出过完整逻辑消息（空消息也算）。
	GotMessage bool
	// Error 非 nil 表示协议错误；调用方应结束读循环。
	Error error
	// Messages 按到达顺序列出本轮解析出的每条逻辑消息（批量帧的子消息逐条列出；
	// 空消息表现为长度 0 的切片）。out 仍保存它们拼接后的历史兼容视图。
	Messages [][]byte
}

// FrameConsumer 把读缓冲里的字节变成逻辑消息。
//
// 实现方：tyke-go/protocol 包。传输层只认这个接口。
type FrameConsumer interface {
	// NewConnection 为一条新连接创建协议私有状态。
	NewConnection() FrameState
	// ConsumeServer 处理读缓冲里所有完整帧，把逻辑消息交给 dispatch。
	//
	// raw 会被就地消费（已消费前缀被移除，半帧保留）。返回 false 表示
	// 协议错误或投递失败，调用方应关闭连接。
	ConsumeServer(state FrameState, clientId ClientId, raw *[]byte, dispatch MessageDispatch) bool
	// ConsumeClient 处理读缓冲里所有完整帧，逻辑消息追加进 out。
	ConsumeClient(state FrameState, raw *[]byte, out *[]byte) ClientConsumeOutcome
}
