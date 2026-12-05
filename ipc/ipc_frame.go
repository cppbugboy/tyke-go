// Package ipc 帧解析与分片重组。
// 本文件提供 IPC 传输层的分帧能力（与加密无关）。
// 自 2026-06 起，IPC 传输不再使用加密，所有帧载荷为明文。
package ipc

import "fmt"

const (
	MsgData         byte = 0x03
	MsgDataFragment byte = 0x04
	MsgBatch        byte = 0x05

	MaxFramePayloadLen uint32 = 1 * 1024 * 1024 // 1MB
	// FrameHeaderSize 是帧头长度（5B: total_len[4] + frame_type[1]）。
	// 注意与 FragmentHeaderSize 区分：后者是分片载荷内部的前缀。
	FrameHeaderSize    uint32 = 5
	FragmentChunkSize  uint32 = 64 * 1024
	FragmentHeaderSize uint32 = 8
	// MaxMessageSize 限制分片重组后的逻辑消息总大小，防止恶意 totalSize 触发 OOM。
	MaxMessageSize uint32 = 1 * 1024 * 1024 // 1MB
	// MaxBatchCount 批量帧中的子消息数量上限（防 DoS 放大）。
	MaxBatchCount = 1024
)

// encodeU32 以小端序将 uint32 值追加到字节切片中。
func encodeU32(val uint32, out *[]byte) {
	*out = append(*out, byte(val&0xFF), byte((val>>8)&0xFF), byte((val>>16)&0xFF), byte((val>>24)&0xFF))
}

// decodeU32 以小端序从字节切片中读取 uint32。
func decodeU32(data []byte) uint32 {
	return uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16 | uint32(data[3])<<24
}

// BuildFrame 构建帧：[4B total_len(LE)][1B frame_type][payload]。
func BuildFrame(frameType byte, payload []byte) []byte {
	var frame []byte
	totalLen := uint32(1 + len(payload))
	encodeU32(totalLen, &frame)
	frame = append(frame, frameType)
	frame = append(frame, payload...)
	return frame
}

// ExtractFrame 从 buffer 起始处提取一帧，返回帧类型与载荷，并从 buffer 移除已提取数据。
//
// 损坏帧头的恢复策略：
// 当 total_len 超出合法范围时，仅丢弃已确认无效的 4 字节帧头，保留后续数据。
// 调用方（ReadLoop / processFrames）在收到错误后会重试提取，从而恢复坏帧之后的
// 合法帧，而不是把整个缓冲区（可能含多条合法帧）一并丢弃。
func ExtractFrame(buffer *[]byte) (byte, []byte, error) {
	if len(*buffer) < 5 {
		return 0, nil, fmt.Errorf("buffer too small for frame header")
	}
	totalLen := decodeU32(*buffer)
	if totalLen < 1 || totalLen > MaxFramePayloadLen+1 {
		*buffer = (*buffer)[4:]
		return 0, nil, fmt.Errorf("invalid frame header: total_len=%d out of range, discarding 4-byte header", totalLen)
	}
	if uint32(len(*buffer)) < 4+totalLen {
		return 0, nil, fmt.Errorf("buffer incomplete: expected %d bytes, got %d", 4+totalLen, len(*buffer))
	}
	frameType := (*buffer)[4]
	payload := make([]byte, totalLen-1)
	copy(payload, (*buffer)[5:4+totalLen])
	*buffer = (*buffer)[4+totalLen:]
	return frameType, payload, nil
}

// FragmentReassembly 跟踪分片消息的重组状态。
type FragmentReassembly struct {
	Buffer     []byte
	Total      uint32
	Received   uint32
	NextOffset uint32
}

// Reset 为新的消息初始化（或重新初始化）重组缓冲区，
// 设置给定的预期总大小。
func (r *FragmentReassembly) Reset(totalSize uint32) {
	r.Buffer = make([]byte, totalSize)
	r.Total = totalSize
	r.Received = 0
	r.NextOffset = 0
}

// IsComplete 当所有预期的字节都已收到时返回 true。
func (r *FragmentReassembly) IsComplete() bool {
	return r.Received == r.Total && r.Total > 0
}

// ValidateOffset 检查分片偏移量是否与预期的下一个偏移量匹配，
// 以及 offset+chunkLen 是否未超过总消息大小，
// 防止整数溢出。
func (r *FragmentReassembly) ValidateOffset(offset uint32, chunkLen int) bool {
	if offset != r.NextOffset {
		return false
	}
	// 使用 uint64 比较，避免 32-bit 平台 int 溢出导致校验失效
	if uint64(offset)+uint64(chunkLen) > uint64(r.Total) {
		return false
	}
	return true
}

// BuildFragmentPayload 构建分片帧载荷：[4B total_size][4B offset][chunk]。
func BuildFragmentPayload(totalSize uint32, offset uint32, chunk []byte) []byte {
	var payload []byte
	encodeU32(totalSize, &payload)
	encodeU32(offset, &payload)
	payload = append(payload, chunk...)
	return payload
}

// ParseFragmentHeader 解析分片帧载荷头，返回 total_size、offset 与数据块。
// 同时校验 totalSize 与 offset 的合法性，防止恶意帧触发 OOM 或越界。
func ParseFragmentHeader(payload []byte) (totalSize uint32, offset uint32, chunk []byte, err error) {
	if uint32(len(payload)) < FragmentHeaderSize {
		return 0, 0, nil, fmt.Errorf("fragment payload too small: %d < %d", len(payload), FragmentHeaderSize)
	}
	totalSize = decodeU32(payload[0:4])
	offset = decodeU32(payload[4:8])
	if totalSize == 0 || totalSize > MaxMessageSize {
		return 0, 0, nil, fmt.Errorf("invalid fragment totalSize: %d (must be in [1, %d])", totalSize, MaxMessageSize)
	}
	if offset > totalSize {
		return 0, 0, nil, fmt.Errorf("fragment offset %d > totalSize %d", offset, totalSize)
	}
	chunk = payload[FragmentHeaderSize:]
	if uint64(offset)+uint64(len(chunk)) > uint64(totalSize) {
		return 0, 0, nil, fmt.Errorf("fragment chunk exceeds totalSize: offset=%d chunk=%d total=%d", offset, len(chunk), totalSize)
	}
	return totalSize, offset, chunk, nil
}

// BuildBatchPayload 拼接多个 [4B len][msg] 子消息为批量帧载荷。
// 每个子消息为一条完整逻辑消息（28B 协议头 + metadata + content）。
func BuildBatchPayload(msgs [][]byte) ([]byte, error) {
	if len(msgs) == 0 || len(msgs) > MaxBatchCount {
		return nil, fmt.Errorf("invalid batch count: %d (must be in [1, %d])", len(msgs), MaxBatchCount)
	}
	// 先累计总长，再决定是否构建。只校验"每条 ≤ 1MB"和"条数 ≤ 1024"
	// 是不够的：1024 × 1MB = 1GB 的批量帧，帧头 total_len 会远超
	// MaxFramePayloadLen，接收端 ExtractFrame 判为坏帧后**只丢 4 字节**，
	// 剩下 ~1GB 的帧体被当成新帧解析 —— 流永久失步。
	//
	// 实测 8 条 × 1MB 就已经产出 total_len=8388614 的超限帧（上限 1048577）。
	total := 0
	for _, m := range msgs {
		if len(m) == 0 || uint32(len(m)) > MaxMessageSize {
			return nil, fmt.Errorf("invalid batch sub-message size: %d", len(m))
		}
		total += 4 + len(m)
	}
	if uint32(total) > MaxFramePayloadLen {
		return nil, fmt.Errorf("batch total size %d exceeds frame payload limit %d",
			total, MaxFramePayloadLen)
	}

	out := make([]byte, 0, total)
	for _, m := range msgs {
		encodeU32(uint32(len(m)), &out)
		out = append(out, m...)
	}
	return out, nil
}

// ParseBatchPayload 解析批量帧载荷，拆出所有 [4B len][msg] 子消息。
func ParseBatchPayload(payload []byte) ([][]byte, error) {
	var msgs [][]byte
	offset := 0
	for offset < len(payload) {
		if len(msgs) >= MaxBatchCount {
			return nil, fmt.Errorf("batch sub-message count exceeds %d", MaxBatchCount)
		}
		if len(payload)-offset < 4 {
			return nil, fmt.Errorf("batch payload truncated: no length prefix at %d", offset)
		}
		subLen := decodeU32(payload[offset : offset+4])
		offset += 4
		if subLen == 0 || subLen > MaxMessageSize {
			return nil, fmt.Errorf("invalid batch sub-message length: %d", subLen)
		}
		if len(payload)-offset < int(subLen) {
			return nil, fmt.Errorf("batch payload truncated: sub-message incomplete")
		}
		sub := make([]byte, subLen)
		copy(sub, payload[offset:offset+int(subLen)])
		msgs = append(msgs, sub)
		offset += int(subLen)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("empty batch payload")
	}
	return msgs, nil
}
