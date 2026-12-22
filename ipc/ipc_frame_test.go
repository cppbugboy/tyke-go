// 帧解析与分片重组的单元测试。
//
// 覆盖：帧长度/负载上限、坏帧头后能继续解析后续合法帧、
// 不完整缓冲的等待语义、分片头各字段的边界校验、偏移连续性、
// 分片重组状态重置与完成判定，以及批量帧的往返/空/超限/截断解析。
package ipc

import (
	"bytes"
	"github.com/cppbugboy/tyke-go/protocol"
	"testing"
)

func TestBuildFrame_RoundTrip(t *testing.T) {
	payload := []byte{0x01, 0x02, 0x03}
	frame := protocol.BuildFrame(protocol.MsgData, payload)
	if len(frame) != 4+1+len(payload) {
		t.Fatalf("frame length = %d, want %d", len(frame), 4+1+len(payload))
	}
	buf := frame
	ft, ext, err := protocol.ExtractFrame(&buf)
	if err != nil {
		t.Fatalf("protocol.ExtractFrame failed: %v", err)
	}
	if ft != protocol.MsgData {
		t.Fatalf("frame type = 0x%02X, want 0x%02X", ft, protocol.MsgData)
	}
	if !bytes.Equal(ext, payload) {
		t.Fatalf("payload mismatch: got %v, want %v", ext, payload)
	}
	if len(buf) != 0 {
		t.Fatalf("buffer not fully consumed, remaining = %d", len(buf))
	}
}

func TestExtractFrame_BufferTooSmall(t *testing.T) {
	buf := []byte{0x00, 0x00}
	_, _, err := protocol.ExtractFrame(&buf)
	if err == nil {
		t.Fatal("expected error for buffer < 5 bytes, got nil")
	}
}

func TestExtractFrame_TotalLenTooSmall(t *testing.T) {
	// totalLen=0 的帧头 + 1 字节帧类型 + 2 字节载荷（共 7 字节）。
	buf := []byte{0x00, 0x00, 0x00, 0x00, 0x03, 0xAA, 0xBB}
	_, _, err := protocol.ExtractFrame(&buf)
	if err == nil {
		t.Fatal("expected error for totalLen < 1, got nil")
	}
	// 损坏帧头只丢弃 4 字节（帧头大小），保留后续数据。
	if len(buf) != 3 {
		t.Fatalf("after corrupt header, buffer len = %d, want 3 (only 4-byte header discarded)", len(buf))
	}
}

func TestExtractFrame_PayloadTooLarge(t *testing.T) {
	totalLen := protocol.MaxFramePayloadLen + 2
	buf := make([]byte, 4)
	protocol.EncodeU32(totalLen, &buf)
	buf = append(buf, protocol.MsgData)
	_, _, err := protocol.ExtractFrame(&buf)
	if err == nil {
		t.Fatal("expected error for payload > protocol.MaxFramePayloadLen, got nil")
	}
	// 损坏帧头只丢弃 4 字节（帧头大小）。buf 初始 9 字节 → 剩余 5 字节
	//（totalLen 的 4 字节高位 + 帧类型字节，因为 protocol.EncodeU32 追加到 4 字节初始切片
	// 后 append(protocol.MsgData) 实际得到 8+1=9 字节；丢弃前 4 字节即 totalLen 低 4 字节）。
	if len(buf) != 5 {
		t.Fatalf("after corrupt header, buffer len = %d, want 5 (only 4-byte header discarded)", len(buf))
	}
}

func TestExtractFrame_CorruptHeaderThenValidFrameRecovers(t *testing.T) {
	// 构造：损坏帧头(totalLen=0) + 一条合法帧（payload = "ok"）。
	// 注意：损坏帧头本身是 4 字节 totalLen=0，紧跟其后的 1 字节 0x00 属于合法帧的
	// 一部分——合法帧的第一个字节是其自己的 totalLen 低字节（0x0A）。
	valid := protocol.BuildFrame(protocol.MsgData, []byte("ok")) // totalLen=0x03 → [0x03,0x00,0x00,0x00,0x03,'o','k']
	corrupt := []byte{0x00, 0x00, 0x00, 0x00}
	buf := append(append([]byte{}, corrupt...), valid...)

	_, _, err := protocol.ExtractFrame(&buf)
	if err == nil {
		t.Fatal("expected error for corrupt header")
	}
	// 只丢弃 4 字节坏帧头，剩余为完整合法帧。
	if len(buf) != len(valid) {
		t.Fatalf("after corrupt header, buffer len = %d, want %d (valid frame intact)", len(buf), len(valid))
	}

	ft, ext, err := protocol.ExtractFrame(&buf)
	if err != nil {
		t.Fatalf("expected valid frame to be extractable after corrupt header, got: %v", err)
	}
	if ft != protocol.MsgData {
		t.Fatalf("recovered frame type = 0x%02X, want 0x%02X", ft, protocol.MsgData)
	}
	if !bytes.Equal(ext, []byte("ok")) {
		t.Fatalf("recovered payload = %v, want [111 107]", ext)
	}
	if len(buf) != 0 {
		t.Fatalf("buffer not fully consumed, remaining = %d", len(buf))
	}
}

func TestExtractFrame_IncompleteBuffer(t *testing.T) {
	buf := []byte{0x0A, 0x00, 0x00, 0x00, protocol.MsgData, 0x01}
	_, _, err := protocol.ExtractFrame(&buf)
	if err == nil {
		t.Fatal("expected error for incomplete buffer, got nil")
	}
}

func TestParseFragmentHeader_Valid(t *testing.T) {
	totalSize := uint32(1024)
	offset := uint32(0)
	chunk := make([]byte, 100)
	payload := protocol.BuildFragmentPayload(totalSize, offset, chunk)

	ts, off, ch, err := protocol.ParseFragmentHeader(payload)
	if err != nil {
		t.Fatalf("protocol.ParseFragmentHeader failed: %v", err)
	}
	if ts != totalSize {
		t.Fatalf("totalSize = %d, want %d", ts, totalSize)
	}
	if off != offset {
		t.Fatalf("offset = %d, want %d", off, offset)
	}
	if len(ch) != len(chunk) {
		t.Fatalf("chunk length = %d, want %d", len(ch), len(chunk))
	}
}

func TestParseFragmentHeader_PayloadTooSmall(t *testing.T) {
	_, _, _, err := protocol.ParseFragmentHeader([]byte{0x01, 0x02, 0x03})
	if err == nil {
		t.Fatal("expected error for payload < protocol.FragmentHeaderSize, got nil")
	}
}

func TestParseFragmentHeader_TotalSizeZero(t *testing.T) {
	payload := protocol.BuildFragmentPayload(0, 0, []byte{0x01})
	_, _, _, err := protocol.ParseFragmentHeader(payload)
	if err == nil {
		t.Fatal("expected error for totalSize == 0, got nil")
	}
}

func TestParseFragmentHeader_TotalSizeExceedsMax(t *testing.T) {
	payload := protocol.BuildFragmentPayload(protocol.MaxMessageSize+1, 0, []byte{0x01})
	_, _, _, err := protocol.ParseFragmentHeader(payload)
	if err == nil {
		t.Fatal("expected error for totalSize > protocol.MaxMessageSize, got nil")
	}
}

func TestParseFragmentHeader_TotalSizeAtMax(t *testing.T) {
	chunk := []byte{0x01}
	payload := protocol.BuildFragmentPayload(protocol.MaxMessageSize, 0, chunk)
	ts, _, _, err := protocol.ParseFragmentHeader(payload)
	if err != nil {
		t.Fatalf("expected success for totalSize == protocol.MaxMessageSize, got: %v", err)
	}
	if ts != protocol.MaxMessageSize {
		t.Fatalf("totalSize = %d, want %d", ts, protocol.MaxMessageSize)
	}
}

func TestParseFragmentHeader_OffsetExceedsTotalSize(t *testing.T) {
	payload := protocol.BuildFragmentPayload(100, 200, []byte{0x01})
	_, _, _, err := protocol.ParseFragmentHeader(payload)
	if err == nil {
		t.Fatal("expected error for offset > totalSize, got nil")
	}
}

func TestParseFragmentHeader_ChunkExceedsTotalSize(t *testing.T) {
	chunk := make([]byte, 200)
	payload := protocol.BuildFragmentPayload(100, 0, chunk)
	_, _, _, err := protocol.ParseFragmentHeader(payload)
	if err == nil {
		t.Fatal("expected error for offset+chunk > totalSize, got nil")
	}
}

func TestParseFragmentHeader_ChunkAtExactBoundary(t *testing.T) {
	chunk := make([]byte, 100)
	payload := protocol.BuildFragmentPayload(100, 0, chunk)
	_, _, ch, err := protocol.ParseFragmentHeader(payload)
	if err != nil {
		t.Fatalf("expected success at exact boundary, got: %v", err)
	}
	if len(ch) != 100 {
		t.Fatalf("chunk length = %d, want 100", len(ch))
	}
}

func TestValidateOffset_Valid(t *testing.T) {
	r := &protocol.FragmentReassembly{Total: 1000, NextOffset: 0}
	if !r.ValidateOffset(0, 100) {
		t.Fatal("expected valid offset=0 chunk=100")
	}
}

func TestValidateOffset_OffsetMismatch(t *testing.T) {
	r := &protocol.FragmentReassembly{Total: 1000, NextOffset: 50}
	if r.ValidateOffset(0, 100) {
		t.Fatal("expected false for offset mismatch")
	}
}

func TestValidateOffset_ChunkExceedsTotal(t *testing.T) {
	r := &protocol.FragmentReassembly{Total: 1000, NextOffset: 0}
	if r.ValidateOffset(0, 1001) {
		t.Fatal("expected false for offset+chunk > total")
	}
}

func TestValidateOffset_LargeValuesNoOverflow(t *testing.T) {
	r := &protocol.FragmentReassembly{Total: protocol.MaxMessageSize, NextOffset: protocol.MaxMessageSize - 100}
	if !r.ValidateOffset(protocol.MaxMessageSize-100, 100) {
		t.Fatal("expected valid for large values at boundary")
	}
	if r.ValidateOffset(protocol.MaxMessageSize-100, 101) {
		t.Fatal("expected false for large values exceeding boundary")
	}
}

func TestFragmentReassembly_ResetAndComplete(t *testing.T) {
	var r protocol.FragmentReassembly
	r.Reset(100)
	if r.Total != 100 || r.Received != 0 || r.NextOffset != 0 {
		t.Fatalf("Reset state incorrect: Total=%d Received=%d NextOffset=%d", r.Total, r.Received, r.NextOffset)
	}
	if r.IsComplete() {
		t.Fatal("expected not complete after Reset")
	}
	r.Received = 100
	if !r.IsComplete() {
		t.Fatal("expected complete when Received == Total")
	}
}

func TestBatchPayload_RoundTrip(t *testing.T) {
	msg1 := []byte("11111111111") // 11 bytes (inline)
	msg2 := make([]byte, 100)
	payload, err := protocol.BuildBatchPayload([][]byte{msg1, msg2})
	if err != nil {
		t.Fatalf("protocol.BuildBatchPayload failed: %v", err)
	}
	msgs, err := protocol.ParseBatchPayload(payload)
	if err != nil {
		t.Fatalf("protocol.ParseBatchPayload failed: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 sub-messages, got %d", len(msgs))
	}
	if !bytes.Equal(msgs[0], msg1) || !bytes.Equal(msgs[1], msg2) {
		t.Fatalf("sub-message content mismatch")
	}
}

func TestBatchPayload_EmptyRejected(t *testing.T) {
	if _, err := protocol.BuildBatchPayload(nil); err == nil {
		t.Fatal("expected error for empty batch")
	}
}

func TestBatchPayload_OverLimitRejected(t *testing.T) {
	msgs := make([][]byte, protocol.MaxBatchCount+1)
	for i := range msgs {
		msgs[i] = []byte{1}
	}
	if _, err := protocol.BuildBatchPayload(msgs); err == nil {
		t.Fatal("expected error for batch exceeding protocol.MaxBatchCount")
	}
}

func TestBatchPayload_ParseTruncated(t *testing.T) {
	payload, err := protocol.BuildBatchPayload([][]byte{[]byte("hello")})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	// truncate part of the last sub-message
	if _, err := protocol.ParseBatchPayload(payload[:len(payload)-2]); err == nil {
		t.Fatal("expected error for truncated batch payload")
	}
}

func TestGetSubMessages_InvalidLen(t *testing.T) {
	// length prefix of 0 should be rejected
	payload := []byte{0, 0, 0, 0}
	if _, err := protocol.ParseBatchPayload(payload); err == nil {
		t.Fatal("expected error for zero-length sub-message prefix")
	}
}
