package protocol

// 本文件是协议层对 common.FrameConsumer 的实现：字节流 → 逻辑消息。
//
// 传输层（Linux epoll / Windows IOCP + 命名管道 / AF_UNIX）只搬字节；
// 帧边界、分片重组、批量帧原子性全部在这里，因此换一种编码只需要换掉本文件，
// 三个后端一行都不用改。与 C++ 侧 tyke/protocol/frame_consumer.{h,cpp} 同构。

import (
	"fmt"

	"github.com/cppbugboy/tyke-go/common"
)

// TykeFrameCodec 是 tyke 线格式的帧边界描述：
//
//	[4B total_len LE][1B frame_type][payload]
//
// total_len 是"帧类型 + 载荷"的字节数，不含 4 字节长度字段本身。
type TykeFrameCodec struct{}

// PrefixSize 返回长度前缀的字节数。
func (TykeFrameCodec) PrefixSize() int { return 4 }

// PeekFrameLen 从长度前缀算出整帧字节数（含前缀）。
func (TykeFrameCodec) PeekFrameLen(prefix []byte) (uint32, bool) {
	if len(prefix) < 4 {
		return 0, false
	}
	totalLen := DecodeU32(prefix) // 帧类型 + 载荷
	if totalLen == 0 || totalLen > MaxFramePayloadLen+1 {
		return 0, false
	}
	return totalLen + 4, true
}

// MaxFrameLen 返回单帧允许的最大字节数（帧头 + 最大载荷）。
func (TykeFrameCodec) MaxFrameLen() uint32 { return FrameHeaderSize + MaxFramePayloadLen }

// connState 是每连接的协议私有状态：只有分片重组。
type connState struct {
	reassembly FragmentReassembly
}

// Reset 丢弃未完成的重组状态（连接关闭时调用）。
func (c *connState) Reset() {
	c.reassembly = FragmentReassembly{}
}

// ServerFrameConsumer 处理服务端读缓冲：数据帧/分片帧/批量帧 → dispatch。
type ServerFrameConsumer struct{}

// NewServerFrameConsumer 创建服务端帧消费者。
func NewServerFrameConsumer() *ServerFrameConsumer { return &ServerFrameConsumer{} }

// NewConnection 为一条新连接创建协议状态。
func (*ServerFrameConsumer) NewConnection() common.FrameState { return &connState{} }

// ConsumeServer 处理读缓冲里所有完整帧，把逻辑消息交给 dispatch。
//
// 坏帧头：ExtractFrame 已丢弃 4 字节，立即重试；
// 半帧：一个字节都没消费，退出等待下一次读；
// 批量帧：整帧交给派发器（队列上限只按整帧判定一次）。
func (*ServerFrameConsumer) ConsumeServer(state common.FrameState, clientId common.ClientId,
	raw *[]byte, dispatch common.MessageDispatch) bool {
	cs, ok := state.(*connState)
	if !ok {
		common.LogError("server frame consumer: unexpected state type")
		return false
	}
	for {
		before := len(*raw)
		frameType, payload, err := ExtractFrame(raw)
		if err != nil {
			if len(*raw) != before {
				continue // 坏帧头：已丢弃 4 字节，重试以恢复后续合法帧
			}
			break // 半帧：等下一次读
		}
		switch frameType {
		case MsgData:
			if !dispatch.OnMessage(clientId, payload) {
				return false
			}
		case MsgDataFragment:
			totalSize, offset, chunkData, parseErr := ParseFragmentHeader(payload)
			if parseErr != nil {
				common.LogError("Server fragment parse failed", "error", parseErr)
				return false
			}
			// 与客户端共用同一套强制校验（PROTOCOL.md §5）：total_size 不得
			// 中途变化、offset 必须连续、不得越过 total_size。
			complete, fragErr := ApplyFragment(&cs.reassembly, totalSize, offset, chunkData)
			if fragErr != nil {
				common.LogError("Server fragment invalid", "client_id", clientId, "error", fragErr)
				return false
			}
			if complete {
				whole := cs.reassembly.Buffer
				cs.reassembly = FragmentReassembly{}
				if !dispatch.OnMessage(clientId, whole) {
					return false
				}
			}
		case MsgBatch:
			// 整帧交给派发器：队列上限只按整帧判定一次，排空时再切分。
			// 若在这里拆开逐条入队，前面几条被接受、最后一条超限时，
			// 对端只会收到半套批量消息（与 C++ 侧一致）。
			if !dispatch.OnBatch(clientId, payload) {
				return false
			}
		default:
			common.LogError("Server received unknown frame type",
				"frame_type", fmt.Sprintf("0x%02X", frameType))
			return false
		}
	}
	return true
}

// ConsumeClient 在服务端消费者上不可用：如实报错而不是静默丢数据。
func (*ServerFrameConsumer) ConsumeClient(common.FrameState, *[]byte, *[]byte) common.ClientConsumeOutcome {
	return common.ClientConsumeOutcome{Error: fmt.Errorf("ServerFrameConsumer used on client side")}
}

// ClientFrameConsumer 处理客户端读缓冲：把逻辑消息追加进调用方缓冲。
type ClientFrameConsumer struct{}

// NewClientFrameConsumer 创建客户端帧消费者。
func NewClientFrameConsumer() *ClientFrameConsumer { return &ClientFrameConsumer{} }

// NewConnection 为一条新连接创建协议状态。
func (*ClientFrameConsumer) NewConnection() common.FrameState { return &connState{} }

// ConsumeServer 在客户端消费者上不可用。
func (*ClientFrameConsumer) ConsumeServer(common.FrameState, common.ClientId, *[]byte, common.MessageDispatch) bool {
	common.LogError("ClientFrameConsumer used on server side")
	return false
}

// ConsumeClient 解析读缓冲里所有完整帧，逻辑消息追加进 out。
//
// 空逻辑消息也要算作一条消息（用 gotMessage 标记，而不是 len(out)>0）。
func (*ClientFrameConsumer) ConsumeClient(state common.FrameState, raw *[]byte, out *[]byte) common.ClientConsumeOutcome {
	cs, ok := state.(*connState)
	if !ok {
		return common.ClientConsumeOutcome{Error: fmt.Errorf("client frame consumer: unexpected state type")}
	}
	var outcome common.ClientConsumeOutcome
	for {
		before := len(*raw)
		frameType, payload, err := ExtractFrame(raw)
		if err != nil {
			if len(*raw) != before {
				continue // 坏帧头：已消费 4 字节，继续尝试
			}
			break // 半帧：等下一次读
		}
		switch frameType {
		case MsgData:
			// 空载荷也是一条完整的逻辑消息：先置标记，再按需追加字节。
			outcome.GotMessage = true
			if len(payload) > 0 {
				*out = append(*out, payload...)
			}
			outcome.Messages = append(outcome.Messages, payload)
		case MsgDataFragment:
			totalSize, offset, chunkData, parseErr := ParseFragmentHeader(payload)
			if parseErr != nil {
				outcome.Error = fmt.Errorf("read loop: fragment parse failed: %w", parseErr)
				return outcome
			}
			complete, fragErr := ApplyFragment(&cs.reassembly, totalSize, offset, chunkData)
			if fragErr != nil {
				outcome.Error = fmt.Errorf("read loop: %w", fragErr)
				return outcome
			}
			if complete {
				whole := cs.reassembly.Buffer
				*out = append(*out, whole...)
				cs.reassembly = FragmentReassembly{}
				outcome.GotMessage = true
				outcome.Messages = append(outcome.Messages, whole)
			}
		case MsgBatch:
			subMsgs, parseErr := ParseBatchPayload(payload)
			if parseErr != nil {
				outcome.Error = fmt.Errorf("read loop: batch parse failed: %w", parseErr)
				return outcome
			}
			// 批量帧的每个子消息各自是一条逻辑消息，按顺序逐条列出。
			for _, sub := range subMsgs {
				*out = append(*out, sub...)
				outcome.GotMessage = true
				outcome.Messages = append(outcome.Messages, sub)
			}
		default:
			outcome.Error = fmt.Errorf("read loop: unknown frame type: 0x%02X", frameType)
			return outcome
		}
	}
	return outcome
}
