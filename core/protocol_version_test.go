package core

import (
	"encoding/binary"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
)

// 构造一条合法请求的编码结果，供各用例改写头部字段。
func encodedRequest(t *testing.T) []byte {
	t.Helper()
	req := NewRequest()
	req.SetMessageType(common.MessageTypeRequest)
	req.SetModule("test")
	req.SetRoute("/test/version")
	req.SetContent(common.ContentTypeText, []byte("v"))
	data, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest failed: %v", err)
	}
	if len(data) <= common.ProtocolHeaderSize {
		t.Fatalf("encoded request too short: %d", len(data))
	}
	return data
}

func TestProtocolVersion_ZeroIsRejected(t *testing.T) {
	// 未版本化的旧对端（0）不再接受；只有当前版本可以通过。
	if common.AcceptableProtocolVersion(0) {
		t.Fatal("unversioned legacy version 0 must be rejected")
	}
	if !common.AcceptableProtocolVersion(common.ProtocolVersion) {
		t.Fatal("current version must be accepted")
	}
}

func TestProtocolVersion_FutureIsRejected(t *testing.T) {
	if common.AcceptableProtocolVersion(common.ProtocolVersion + 1) {
		t.Fatal("future version must be rejected")
	}
	if common.AcceptableProtocolVersion(1024) {
		t.Fatal("far-future version must be rejected")
	}
}

func TestProtocolVersion_HeaderLayoutUnchanged(t *testing.T) {
	// 版本号占用 Reserved[0]，头长度必须一字不变。
	if common.ProtocolHeaderSize != 28 {
		t.Fatalf("ProtocolHeaderSize = %d, want 28", common.ProtocolHeaderSize)
	}
	var h common.ProtocolHeader
	// Reserved 仍是 [3]uint32，总大小必须是 28 字节。
	if got := binary.Size(h); got != 28 {
		t.Fatalf("binary.Size(ProtocolHeader) = %d, want 28", got)
	}
}

func TestProtocolVersion_EncodeStampsVersion(t *testing.T) {
	data := encodedRequest(t)
	// Reserved[0] 在 magic(4)+msgType(4) 之后，即偏移 8。
	got := binary.LittleEndian.Uint32(data[8:12])
	if got != common.ProtocolVersion {
		t.Fatalf("encoded Reserved[0] = %d, want %d", got, common.ProtocolVersion)
	}
	// 且必须能被自己解码回来。
	var req Request
	var used uint32
	if !DecodeRequest(data, &req, &used) {
		t.Fatal("decode of self-encoded request failed")
	}
	if used != uint32(len(data)) {
		t.Fatalf("consumed %d bytes, want %d", used, len(data))
	}
}

func TestProtocolVersion_DecodeRejectsNewerVersion(t *testing.T) {
	data := encodedRequest(t)
	binary.LittleEndian.PutUint32(data[8:12], common.ProtocolVersion+1)

	var req Request
	var used uint32
	if DecodeRequest(data, &req, &used) {
		t.Fatal("decode must reject a newer protocol version")
	}
	// 头部完整且版本明确不兼容 → 整帧作废（dataSize 必须 > 0，否则调用方会死等）。
	if used == 0 {
		t.Fatal("version mismatch must report a non-zero discard size")
	}
	if used != uint32(len(data)) {
		t.Fatalf("discard size = %d, want whole frame %d", used, len(data))
	}
}

func TestProtocolVersion_DecodeRejectsZero(t *testing.T) {
	data := encodedRequest(t)
	binary.LittleEndian.PutUint32(data[8:12], 0) // 未版本化的旧对端

	var req Request
	var used uint32
	if DecodeRequest(data, &req, &used) {
		t.Fatal("unversioned version 0 frame must be rejected")
	}
	if used != uint32(len(data)) {
		t.Fatalf("discard size = %d, want whole frame %d", used, len(data))
	}
}

func TestStatusCode_NumericValuesUnchanged(t *testing.T) {
	cases := []struct {
		got  common.StatusCode
		want int
	}{
		{common.StatusNone, 0},
		{common.StatusSuccess, 1},
		{common.StatusFailure, 2},
		{common.StatusTimeout, 3},
		{common.StatusContentError, 4},
		{common.StatusRouteError, 5},
		{common.StatusInternalError, 6},
		{common.StatusInvalidArgument, 7},
		{common.StatusPeerDisconnected, 8},
		{common.StatusAccessDenied, 9},
		{common.StatusVersionMismatch, 10},
		{common.StatusOverloaded, 11},
		{common.StatusNotSupported, 12},
	}
	for i, c := range cases {
		if int(c.got) != c.want {
			t.Errorf("status %s = %d, want %d", common.StatusCodeName(c.got), int(c.got), c.want)
		}
		// 连续且从 0 起：两语言按数值直接互认的前提。
		if c.want != i {
			t.Errorf("status %s = %d, want contiguous index %d", common.StatusCodeName(c.got), c.want, i)
		}
	}
}

func TestStatusCode_RetryableClassification(t *testing.T) {
	retryable := []common.StatusCode{
		common.StatusTimeout,
		common.StatusPeerDisconnected,
		common.StatusOverloaded,
	}
	for _, s := range retryable {
		if !common.IsRetryableStatus(s) {
			t.Errorf("%s should be retryable", common.StatusCodeName(s))
		}
	}
	nonRetryable := []common.StatusCode{
		common.StatusSuccess,
		common.StatusInvalidArgument,
		common.StatusAccessDenied,
		common.StatusVersionMismatch,
		common.StatusNotSupported,
	}
	for _, s := range nonRetryable {
		if common.IsRetryableStatus(s) {
			t.Errorf("%s should NOT be retryable", common.StatusCodeName(s))
		}
	}
}

func TestStatusCode_NamesAreStable(t *testing.T) {
	cases := map[common.StatusCode]string{
		common.StatusSuccess:          "success",
		common.StatusTimeout:          "timeout",
		common.StatusPeerDisconnected: "peer_disconnected",
		common.StatusOverloaded:       "overloaded",
		common.StatusNotSupported:     "not_supported",
	}
	for code, want := range cases {
		if got := common.StatusCodeName(code); got != want {
			t.Errorf("StatusCodeName(%d) = %q, want %q", int(code), got, want)
		}
	}
}

func TestDataCallbackParsesFullHeader(t *testing.T) {
	req := NewRequest()
	req.SetMessageType(common.MessageTypeRequest)
	req.SetRoute("/p24/header").SetContent(common.ContentTypeText, []byte("x"))
	data, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// 头里写入的版本号必须能被读回（Encode 写入 ProtocolVersion）
	if got := binary.LittleEndian.Uint32(data[8:12]); got != common.ProtocolVersion {
		t.Fatalf("encoded Reserved[0] = %d, want %d", got, common.ProtocolVersion)
	}
	// 元数据长度必须非零
	if got := binary.LittleEndian.Uint32(data[20:24]); got == 0 {
		t.Fatal("encoded metadata_len is 0")
	}
}

func TestFutureVersionRepliesMismatch(t *testing.T) {
	req := NewRequest()
	req.SetMessageType(common.MessageTypeRequest)
	req.SetRoute("/p24/ver").SetContent(common.ContentTypeText, []byte("x"))
	data, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	future := append([]byte(nil), data...)
	binary.LittleEndian.PutUint32(future[8:12], common.ProtocolVersion+1)

	used := DataCallback(ipc.ClientId(1), future, func(ipc.ClientId, []byte) bool { return true })
	if used == nil {
		t.Fatal("future version must not be treated as 'need more data'")
	}
	if *used != 0 {
		t.Fatalf("future version should discard the frame, got used=%d", *used)
	}
}

func TestLegacyVersionZeroIsRejected(t *testing.T) {
	req := NewRequest()
	req.SetMessageType(common.MessageTypeRequest)
	req.SetRoute("/p24/legacy").SetContent(common.ContentTypeText, []byte("x"))
	data, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	old := append([]byte(nil), data...)
	binary.LittleEndian.PutUint32(old[8:12], 0)

	used := DataCallback(ipc.ClientId(1), old, func(ipc.ClientId, []byte) bool { return true })
	if used == nil {
		t.Fatal("version mismatch must not be treated as 'need more data'")
	}
	if *used != 0 {
		t.Fatalf("version 0 frame should be discarded, got used=%d", *used)
	}
}

// TestProtocolVersion_MismatchWithLyingLengthsStaysInBounds 验证版本不匹配分支
// 里"头部声明长度远大于实际缓冲区"时，dataSize 仍不超过输入长度。
//
// dataSize 的契约是"调用方应丢弃的字节数"，调用方会据此推进读缓冲；
// 返回超过 len(data) 的值会让调用方越界。
func TestProtocolVersion_MismatchWithLyingLengthsStaysInBounds(t *testing.T) {
	data := encodedRequest(t)
	binary.LittleEndian.PutUint32(data[8:12], common.ProtocolVersion+1) // 版本不兼容
	// 声明一个远大于实际缓冲区的元数据长度（0x60000000 ≈ 1.5 GiB）。
	binary.LittleEndian.PutUint32(data[20:24], 0x60000000)

	var req Request
	var used uint32
	if DecodeRequest(data, &req, &used) {
		t.Fatal("version mismatch must be rejected")
	}
	if used > uint32(len(data)) {
		t.Fatalf("discard size %d exceeds input length %d", used, len(data))
	}
	if used == 0 {
		t.Fatal("version mismatch must report a non-zero discard size")
	}
}
