// 协议编解码测试。
//
// 覆盖：协议头 28 字节布局、请求/响应的编码-解码往返、
// 魔数错误、元数据超限、元数据非法 JSON、内容超限等拒绝路径，
// 以及默认模块名是否被应用到出站请求。
package core

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
)

// TestProtocolHeader_Size 校验 28 字节协议头布局与 PROTOCOL.md 一致。
func TestProtocolHeader_Size(t *testing.T) {
	if common.ProtocolHeaderSize != 28 {
		t.Fatalf("ProtocolHeaderSize = %d, want 28", common.ProtocolHeaderSize)
	}
	// 3x4 magic+type + 3x4 reserved + 4 metadata + 4 content = 28
	var ph common.ProtocolHeader
	if binary.Size(ph) != 28 {
		t.Fatalf("binary.Size(ProtocolHeader) = %d, want 28", binary.Size(ph))
	}
}

// TestEncodeDecodeRequest_RoundTrip 验证请求协议编码解码往返一致。
func TestEncodeDecodeRequest_RoundTrip(t *testing.T) {
	req := NewRequest()
	req.SetModule("test_module").
		SetRoute("/api/user/login").
		SetContent(common.ContentTypeJson, []byte(`{"a":1}`))
	req.metadata.SetMsgUUID("123e4567-e89b-12d3-a456-426614174000")
	req.metadata.SetTimeout(5000)

	dataVec, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest failed: %v", err)
	}

	decoded := NewRequest()
	var used uint32
	if !DecodeRequest(dataVec, decoded, &used) {
		t.Fatal("DecodeRequest failed")
	}

	if decoded.GetModule() != req.GetModule() {
		t.Errorf("module = %q, want %q", decoded.GetModule(), req.GetModule())
	}
	if decoded.GetRoute() != req.GetRoute() {
		t.Errorf("route = %q, want %q", decoded.GetRoute(), req.GetRoute())
	}
	if decoded.GetMsgUUID() != req.GetMsgUUID() {
		t.Errorf("msg_uuid = %q, want %q", decoded.GetMsgUUID(), req.GetMsgUUID())
	}
	if decoded.GetTimeout() != req.GetTimeout() {
		t.Errorf("timeout = %d, want %d", decoded.GetTimeout(), req.GetTimeout())
	}
	ct, content := decoded.GetContent()
	if ct != "json" || !bytes.Equal(content, []byte(`{"a":1}`)) {
		t.Errorf("content mismatch: ct=%q content=%q", ct, content)
	}
	if used != uint32(len(dataVec)) {
		t.Errorf("used = %d, want %d", used, len(dataVec))
	}
}

// TestEncodeDecodeResponse_RoundTrip 验证响应协议编解码往返一致（含 status/reason）。
func TestEncodeDecodeResponse_RoundTrip(t *testing.T) {
	resp := NewResponse()
	resp.SetModule("test_module").
		SetRoute("/api/user/login").
		SetResult(common.StatusSuccess, "OK").
		SetContent(common.ContentTypeText, []byte("hello"))
	resp.metadata.SetMsgUUID("123e4567-e89b-12d3-a456-426614174000")

	dataVec, err := EncodeResponse(resp)
	if err != nil {
		t.Fatalf("EncodeResponse failed: %v", err)
	}

	decoded := NewResponse()
	var used uint32
	if !DecodeResponse(dataVec, decoded, &used) {
		t.Fatal("DecodeResponse failed")
	}

	if st, reason := decoded.GetResult(); st != common.StatusSuccess || reason != "OK" {
		t.Errorf("GetResult = (%d, %q), want (%d, %q)", st, reason, common.StatusSuccess, "OK")
	}
	if decoded.GetRoute() != resp.GetRoute() {
		t.Errorf("route = %q, want %q", decoded.GetRoute(), resp.GetRoute())
	}
	ct, content := decoded.GetContent()
	if ct != "text" || string(content) != "hello" {
		t.Errorf("content mismatch: ct=%q content=%q", ct, content)
	}
}

// TestDecode_MagicMismatch 校验魔数不匹配时解码失败。
func TestDecode_MagicMismatch(t *testing.T) {
	data := make([]byte, common.ProtocolHeaderSize)
	copy(data[0:4], []byte("XXXX"))
	var req Request
	var used uint32
	if DecodeRequest(data, &req, &used) {
		t.Fatal("expected decode failure on bad magic")
	}
	// 魔数非法:数据已确认无效,调用方应丢弃已解析的报头
	if used == 0 {
		t.Fatalf("dataSize = 0 after magic mismatch, want > 0 to signal discard (X3)")
	}
}

// TestDecode_MetadataTooLarge 校验超长 metadata 被拒绝。
func TestDecode_MetadataTooLarge(t *testing.T) {
	req := NewRequest()
	req.metadata.SetContentType("json")
	// 构造一个 metadata 长度超 256KB 的幻影头
	var ph common.ProtocolHeader
	ph.Magic = common.ProtocolMagic()
	ph.MetadataLen = 300 * 1024 // > 256KB
	data := make([]byte, 0, common.ProtocolHeaderSize+300*1024)
	buf := bytes.Buffer{}
	tmp := encodeHeaderBytes(ph, &buf)
	_ = tmp
	dataVec := append(data, buf.Bytes()...)

	var decoded Request
	var used uint32
	if DecodeRequest(dataVec, &decoded, &used) {
		t.Fatal("expected decode failure for oversized metadata")
	}
	// 长度字段非法:数据已确认无效,丢弃整帧
	if used == 0 {
		t.Fatalf("dataSize = 0 for oversized metadata, want > 0 to signal discard (X3)")
	}
}

// TestDecode_MetadataInvalidJson 校验元数据 JSON 解析失败时:
// 帧完整且长度字段合法,dataSize 必须 > 0,调用方判定"无效数据,丢弃"而非"等待更多"。
// 与 C++ 端 DataProc::Decode 语义一致
func TestDecode_MetadataInvalidJson(t *testing.T) {
	// 构造:合法 28B 头 + 非 JSON 的 metadata 字节 + 空 content。
	badMeta := []byte("{ this is not valid json ")
	var ph common.ProtocolHeader
	ph.Magic = common.ProtocolMagic()
	ph.MsgType = common.MessageTypeRequest
	ph.MetadataLen = uint32(len(badMeta))
	buf := bytes.Buffer{}
	encodeHeaderBytes(ph, &buf)
	buf.Write(badMeta)

	var decoded Request
	var used uint32
	if DecodeRequest(buf.Bytes(), &decoded, &used) {
		t.Fatal("expected decode failure for invalid JSON metadata")
	}
	// 帧完整且已确定无效:调用方应丢弃整帧,而非继续等待更多数据。
	wantUsed := uint32(common.ProtocolHeaderSize) + uint32(len(badMeta))
	if used != wantUsed {
		t.Fatalf("dataSize = %d, want %d (full frame discarded, X3)", used, wantUsed)
	}
}

// TestDecode_ContentTooLarge 校验超长 content 被拒绝。
func TestDecode_ContentTooLarge(t *testing.T) {
	var ph common.ProtocolHeader
	ph.Magic = common.ProtocolMagic()
	ph.ContentLen = 2 * 1024 * 1024 // > 1MB
	buf := bytes.Buffer{}
	encodeHeaderBytes(ph, &buf)

	var decoded Request
	var used uint32
	if DecodeRequest(buf.Bytes(), &decoded, &used) {
		t.Fatal("expected decode failure for oversized content")
	}
}

// encodeHeaderBytes 将 28 字节头按小端布局写入缓冲，复现 data_proc 的布局，供构造异常输入。
func encodeHeaderBytes(ph common.ProtocolHeader, buf *bytes.Buffer) []byte {
	off := uint32(0)
	buf.Write(ph.Magic[:])
	off += 4
	le := make([]byte, 4)
	binary.LittleEndian.PutUint32(le, uint32(ph.MsgType))
	buf.Write(le)
	off += 4
	for i := 0; i < 3; i++ {
		binary.LittleEndian.PutUint32(le, ph.Reserved[i])
		buf.Write(le)
		off += 4
	}
	binary.LittleEndian.PutUint32(le, ph.MetadataLen)
	buf.Write(le)
	binary.LittleEndian.PutUint32(le, ph.ContentLen)
	buf.Write(le)
	off += 8
	return buf.Bytes()
}

// TestSetModuleNameIsAppliedToOutgoingRequests 验证进程级模块名真的生效。
func TestSetModuleNameIsAppliedToOutgoingRequests(t *testing.T) {
	old := common.GetModuleName()
	defer func() { common.SetModuleName(old) }()

	SetModuleName("mod/svc")

	r := NewRequest()
	r.SetRoute("/m")
	r.applyDefaultModule()
	if got := r.GetModule(); got != "mod/svc" {
		t.Fatalf("default module = %q, want %q", got, "mod/svc")
	}

	// 显式设置的 module 不得被覆盖。
	r2 := NewRequest()
	r2.SetRoute("/m").SetModule("explicit")
	r2.applyDefaultModule()
	if got := r2.GetModule(); got != "explicit" {
		t.Fatalf("explicit module was overwritten: %q", got)
	}
}

// TestSendPreservesPresetMsgUUID 验证同步 Send 不再无条件覆盖调用方
// 预设的 msg_uuid（与异步路径语义一致）。
//
// 不用真实网络：Send 在编码前就会把元数据写好，这里直接调用
// EncodeRequest 读回字节里的 msg_uuid 做断言。
func TestSendPreservesPresetMsgUUID(t *testing.T) {
	const preset = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	cases := []struct {
		name string
		send func(*Request) common.BoolResult
	}{
		{"Send", func(r *Request) common.BoolResult {
			return r.Send("no-such-server-for-uuid-preset", &Response{}, 10)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRequest()
			r.SetRoute("/r").SetMsgUUID(preset)
			_ = tc.send(r) // 连接失败是预期结果，这里只关心元数据

			if got := r.GetMsgUUID(); got != preset {
				t.Fatalf("%s overwrote preset msg_uuid: got %q, want %q", tc.name, got, preset)
			}
		})
	}
}

// buildHeaderOnly 构造只有 28 字节协议头、声明给定 metadata/content 长度的输入。
func buildHeaderOnly(metaLen, contentLen uint32) []byte {
	h := make([]byte, common.ProtocolHeaderSize)
	magic := common.ProtocolMagic()
	copy(h[0:4], magic[:])
	binary.LittleEndian.PutUint32(h[4:8], 1)
	binary.LittleEndian.PutUint32(h[8:12], common.ProtocolVersion)
	binary.LittleEndian.PutUint32(h[20:24], metaLen)
	binary.LittleEndian.PutUint32(h[24:28], contentLen)
	return h
}

// TestDecode_TotalLengthBoundary 校验逻辑消息总长上限（28B 头 + metadata + content ≤ 1MiB）。
func TestDecode_TotalLengthBoundary(t *testing.T) {
	maxTotal := uint32(common.MaxMessageLen - common.ProtocolHeaderSize)
	// 恰好 1MiB：长度合法，但只有头部 → incomplete，dataSize 必须为 0。
	exact := buildHeaderOnly(common.MaxMetadataLen, maxTotal-common.MaxMetadataLen)
	var req Request
	var used uint32
	if DecodeRequest(exact, &req, &used) {
		t.Fatal("header-only max-length input must not decode")
	}
	if used != 0 {
		t.Fatalf("exact boundary header-only: used = %d, want 0 (incomplete)", used)
	}
	// 1MiB + 1：总长非法 → invalid，丢弃 28 字节头。
	over := buildHeaderOnly(common.MaxMetadataLen, maxTotal-common.MaxMetadataLen+1)
	if DecodeRequest(over, &req, &used) {
		t.Fatal("max+1 total length must be rejected")
	}
	if used != common.ProtocolHeaderSize {
		t.Fatalf("max+1 total: used = %d, want %d (discard header)", used, common.ProtocolHeaderSize)
	}
	// 响应解码走同一检查。
	var resp Response
	if DecodeResponse(over, &resp, &used) || used != common.ProtocolHeaderSize {
		t.Fatalf("DecodeResponse max+1: used=%d, want %d", used, common.ProtocolHeaderSize)
	}
}

// TestDecode_TotalLengthWideArithmetic 校验 meta+content 不因 uint32 回绕而漏判。
func TestDecode_TotalLengthWideArithmetic(t *testing.T) {
	// metaLen 合法（256KiB）但 contentLen 略超上限：单字段检查先拒绝。
	h := buildHeaderOnly(common.MaxMetadataLen, common.MaxContentLen+1)
	var req Request
	var used uint32
	if DecodeRequest(h, &req, &used) || used != common.ProtocolHeaderSize {
		t.Fatalf("content over limit: used=%d", used)
	}
	// 两个字段各自不超限但合计超总长：拒绝。
	h = buildHeaderOnly(common.MaxMetadataLen, common.MaxContentLen-common.MaxMetadataLen+1)
	if DecodeRequest(h, &req, &used) || used != common.ProtocolHeaderSize {
		t.Fatalf("sum over total limit: used=%d", used)
	}
}
