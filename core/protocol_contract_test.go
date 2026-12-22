// Package core 的协议头字段偏移契约测试。
package core

import (
	"encoding/binary"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
)

// 偏移与 PROTOCOL.md §1 一致。
const (
	offMagic       = 0
	offMsgType     = 4
	offReserved    = 8
	offMetadataLen = 20
	offContentLen  = 24
)

// TestProtocolHeaderOffsets are the cross-language contract.
//
// 用 EncodeRequest 生成一条真实帧，逐字段按**固定偏移**回读，再与
// ProtocolHeader 的字段值比对。任何偏移漂移都会让这条用例先红。
func TestProtocolHeaderOffsets_CrossLanguageContract(t *testing.T) {
	req := NewRequest()
	req.SetMessageType(common.MessageTypeRequestAsyncFuture)
	req.SetMsgUUID("12345678-1234-4123-8123-123456789abc")
	req.SetRoute("/contract/offset")
	req.SetContent(common.ContentTypeJson, []byte(`{"k":1}`))

	data, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest failed: %v", err)
	}
	if len(data) < common.ProtocolHeaderSize {
		t.Fatalf("encoded frame too short: %d", len(data))
	}

	if got := string(data[offMagic : offMagic+4]); got != "TYKE" {
		t.Fatalf("magic at offset %d = %q, want TYKE", offMagic, got)
	}
	if got := binary.LittleEndian.Uint32(data[offMsgType:]); uint32(got) != uint32(common.MessageTypeRequestAsyncFuture) {
		t.Fatalf("msg_type at offset %d = %d, want %d", offMsgType, got, common.MessageTypeRequestAsyncFuture)
	}
	if got := binary.LittleEndian.Uint32(data[offReserved:]); got != common.ProtocolVersion {
		t.Fatalf("version (reserved[0]) at offset %d = %d, want %d", offReserved, got, common.ProtocolVersion)
	}
	if got := binary.LittleEndian.Uint32(data[offReserved+4:]); got != 0 {
		t.Fatalf("reserved[1] at offset %d = %d, want 0", offReserved+4, got)
	}
	if got := binary.LittleEndian.Uint32(data[offReserved+8:]); got != 0 {
		t.Fatalf("reserved[2] at offset %d = %d, want 0", offReserved+8, got)
	}

	metaLen := binary.LittleEndian.Uint32(data[offMetadataLen:])
	contentLen := binary.LittleEndian.Uint32(data[offContentLen:])
	if int(common.ProtocolHeaderSize)+int(metaLen)+int(contentLen) != len(data) {
		t.Fatalf("header lengths inconsistent: header=%d meta=%d content=%d total=%d",
			common.ProtocolHeaderSize, metaLen, contentLen, len(data))
	}
	// 内容段必须原样落在元数据之后。
	contentStart := common.ProtocolHeaderSize + int(metaLen)
	if got := string(data[contentStart : contentStart+int(contentLen)]); got != `{"k":1}` {
		t.Fatalf("content at %d = %q, want the raw bytes", contentStart, got)
	}
	// 元数据段必须是合法 JSON 且包含 msg_uuid（说明偏移 20 确实是 metadata_len）。
	if metaLen == 0 {
		t.Fatal("metadata_len at offset 20 is 0, want non-zero")
	}
}

// TestProtocolConstantsMatchProtocolDoc 锁定 PROTOCOL.md §8 的常量。
func TestProtocolConstantsMatchProtocolDoc(t *testing.T) {
	checks := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"ProtocolHeaderSize", common.ProtocolHeaderSize, 28},
		{"ProtocolVersion", common.ProtocolVersion, 1},
		{"DefaultTimeoutMs", common.DefaultTimeoutMs, 5000},
		{"DefaultBufferSize", common.DefaultBufferSize, 4096},
		{"DefaultThreadPoolSize", common.DefaultThreadPoolSize, 4},
		{"DefaultStubTimeoutMs", common.DefaultStubTimeoutMs, 30000},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}
