package core

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
)

// makeFrame 构造一帧 [28B header][meta][content] 供解码测试使用。
func makeFrame(msgType common.MessageType, meta []byte, content []byte) []byte {
	ph := common.ProtocolHeader{
		Magic:       common.ProtocolMagic(),
		MsgType:     msgType,
		MetadataLen: uint32(len(meta)),
		ContentLen:  uint32(len(content)),
	}
	ph.Reserved[0] = common.ProtocolVersion
	var buf bytes.Buffer
	encodeHeaderBytes(ph, &buf)
	buf.Write(meta)
	buf.Write(content)
	return buf.Bytes()
}

// TestMetadataFidelity_RequestRoundTrip 验证未知键的嵌套对象/数组/null/空串/空数组
// 经 Request 解码→再编码→再解码后按语义相等（不字符串化、null 与缺失区分）。
func TestMetadataFidelity_RequestRoundTrip(t *testing.T) {
	meta := []byte(`{
		"module":"m","route":"/r","timeout":1500,
		"x-obj":{"a":[1,null,"中文",[],{}],"b":{"c":true}},
		"x-empty":"","x-arr":[],"x-null":null,"x-s":"\"\\/\b\f\n\r\t\u0000"
	}`)
	src := makeFrame(common.MessageTypeRequest, meta, []byte("body"))

	req := NewRequest()
	var used uint32
	if !DecodeRequest(src, req, &used) {
		t.Fatalf("DecodeRequest failed (used=%d)", used)
	}
	if used != uint32(len(src)) {
		t.Fatalf("used = %d, want %d", used, len(src))
	}
	if req.GetModule() != "m" || req.GetRoute() != "/r" || req.GetTimeout() != 1500 {
		t.Fatalf("known fields wrong: module=%q route=%q timeout=%d", req.GetModule(), req.GetRoute(), req.GetTimeout())
	}

	obj, ok := req.GetMetadata("x-obj")
	if !ok || !obj.IsValid() {
		t.Fatalf("x-obj not retained: ok=%v err=%q", ok, obj.Err())
	}
	nested, ok := obj.Value().(map[string]any)
	if !ok {
		t.Fatalf("x-obj stringified: %T", obj.Value())
	}
	arr, ok := nested["a"].([]any)
	if !ok || len(arr) != 5 || arr[1] != nil || arr[2] != "中文" {
		t.Fatalf("nested array wrong: %#v", nested["a"])
	}
	if empty, ok := arr[3].([]any); !ok || len(empty) != 0 {
		t.Fatalf("nested empty array wrong: %#v", arr[3])
	}
	if emptyObj, ok := arr[4].(map[string]any); !ok || len(emptyObj) != 0 {
		t.Fatalf("nested empty object wrong: %#v", arr[4])
	}
	if emptyObj, ok := nested["b"].(map[string]any); !ok || emptyObj["c"] != true {
		t.Fatalf("nested object wrong: %#v", nested["b"])
	}
	if v, ok := req.GetMetadata("x-null"); !ok || v.Value() != nil || !v.IsValid() {
		t.Fatalf("explicit null lost: ok=%v v=%#v", ok, v.Value())
	}
	if _, exists := req.GetMetadata("x-missing"); exists {
		t.Fatal("missing key must not be reported as present")
	}
	if v, ok := req.GetMetadata("x-empty"); !ok || v.Value() != "" {
		t.Fatalf("empty string lost: %#v", v.Value())
	}
	if v, ok := req.GetMetadata("x-arr"); !ok {
		t.Fatal("empty array lost")
	} else if a, ok := v.Value().([]any); !ok || len(a) != 0 {
		t.Fatalf("empty array wrong: %#v", v.Value())
	}
	if v, ok := req.GetMetadata("x-s"); !ok || v.Value() != "\"\\/\b\f\n\r\t\x00" {
		t.Fatalf("escapes wrong: %#v", v.Value())
	}

	// 再编码 → 再解码：源值与目标值语义相等。
	reencoded, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest after decode: %v", err)
	}
	var metaMap map[string]json.RawMessage
	if err := json.Unmarshal(reencoded[28:28+int(leU32Test(t, reencoded, 20))], &metaMap); err != nil {
		t.Fatalf("re-encoded metadata not JSON: %v", err)
	}
	if _, ok := metaMap["x-obj"]; !ok {
		t.Fatal("x-obj missing after re-encode")
	}
	if bytes.Contains(reencoded, []byte(`"x-obj":"{`)) {
		t.Fatalf("x-obj was stringified on re-encode: %s", reencoded[28:])
	}
	if string(metaMap["x-null"]) != "null" {
		t.Fatalf("x-null re-encoded as %s", metaMap["x-null"])
	}
	if string(metaMap["x-arr"]) != "[]" {
		t.Fatalf("x-arr re-encoded as %s", metaMap["x-arr"])
	}

	dst := NewRequest()
	if !DecodeRequest(reencoded, dst, &used) {
		t.Fatal("re-decoded request failed")
	}
	for _, key := range []string{"x-obj", "x-empty", "x-arr", "x-null", "x-s"} {
		a, _ := req.GetMetadata(key)
		b, ok := dst.GetMetadata(key)
		if !ok {
			t.Fatalf("%s missing after re-decode", key)
		}
		if !semanticEqualJSON(t, a, b) {
			t.Fatalf("%s changed across re-encode: src=%#v dst=%#v", key, a.Value(), b.Value())
		}
	}
	if _, ok := dst.GetMetadata("x-missing"); ok {
		t.Fatal("missing key appeared after round-trip")
	}
}

func leU32Test(t *testing.T, b []byte, off int) uint32 {
	t.Helper()
	return binary.LittleEndian.Uint32(b[off : off+4])
}

// semanticEqualJSON 以 §6.3 语义比较两个 holder（数值按精确/浮点语义，对象键集递归）。
func semanticEqualJSON(t *testing.T, a, b common.JsonValueHolder) bool {
	t.Helper()
	ra, err := a.EncodeJSON()
	if err != nil {
		t.Fatalf("encode a: %v", err)
	}
	rb, err := b.EncodeJSON()
	if err != nil {
		t.Fatalf("encode b: %v", err)
	}
	var va, vb any
	da := json.NewDecoder(bytes.NewReader(ra))
	da.UseNumber()
	if err := da.Decode(&va); err != nil {
		t.Fatalf("decode a: %v", err)
	}
	db := json.NewDecoder(bytes.NewReader(rb))
	db.UseNumber()
	if err := db.Decode(&vb); err != nil {
		t.Fatalf("decode b: %v", err)
	}
	return semanticEqualValue(va, vb)
}

func semanticEqualValue(a, b any) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		return numbersEqual(string(av), string(bv))
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			w, ok := bv[k]
			if !ok || !semanticEqualValue(v, w) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !semanticEqualValue(av[i], bv[i]) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// numbersEqual 按 §6.3 比较两个数字 token：整数精确相等，整数与浮点按数值比较。
func numbersEqual(x, y string) bool {
	if x == y {
		return true
	}
	xf, xerr := parseNumberFloat(x)
	yf, yerr := parseNumberFloat(y)
	if xerr || yerr {
		return false
	}
	return xf == yf
}

func parseNumberFloat(s string) (float64, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, true
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, true
	}
	fv, err := n.Float64()
	if err != nil {
		return 0, true
	}
	return fv, false
}

// TestMetadataFidelity_BigIntegersExact 验证规范内 >2^53 整数不被近似。
func TestMetadataFidelity_BigIntegersExact(t *testing.T) {
	meta := []byte(`{"big":9007199254740993,"max":18446744073709551615,"min":-9223372036854775808}`)
	req := NewRequest()
	if !DecodeRequest(makeFrame(common.MessageTypeRequest, meta, nil), req, new(uint32)) {
		t.Fatal("decode failed")
	}
	for key, want := range map[string]string{
		"big": "9007199254740993",
		"max": "18446744073709551615",
		"min": "-9223372036854775808",
	} {
		h, ok := req.GetMetadata(key)
		if !ok {
			t.Fatalf("%s missing", key)
		}
		if _, ok := h.Value().(json.Number); !ok {
			t.Fatalf("%s should be json.Number for exactness, got %T (%#v)", key, h.Value(), h.Value())
		}
		raw, err := h.EncodeJSON()
		if err != nil {
			t.Fatalf("%s encode: %v", key, err)
		}
		if string(raw) != want {
			t.Fatalf("%s re-encoded as %s, want %s", key, raw, want)
		}
	}
	reencoded, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	metaLen := leU32Test(t, reencoded, 20)
	body := string(reencoded[28 : 28+metaLen])
	for _, want := range []string{"9007199254740993", "18446744073709551615", "-9223372036854775808"} {
		if !strings.Contains(body, want) {
			t.Fatalf("re-encoded metadata lost exact integer %s: %s", want, body)
		}
	}
	if strings.Contains(body, "e+") || strings.Contains(body, "E") {
		t.Fatalf("big integer approximated in scientific notation: %s", body)
	}
}

// TestMetadataFidelity_ReservedKeys 验证保留键并集：请求里的 status/reason 不进入 headers，
// 自定义 header 不能覆盖已知字段；响应未知键正常保留，请求的 status/reason 不写出。
func TestMetadataFidelity_ReservedKeys(t *testing.T) {
	reqMeta := []byte(`{"module":"m","status":7,"reason":"r","route":"/a","x":1}`)
	req := NewRequest()
	if !DecodeRequest(makeFrame(common.MessageTypeRequest, reqMeta, nil), req, new(uint32)) {
		t.Fatal("request decode failed")
	}
	if _, ok := req.GetMetadata("status"); ok {
		t.Fatal("request status leaked into headers")
	}
	if _, ok := req.GetMetadata("reason"); ok {
		t.Fatal("request reason leaked into headers")
	}
	if _, ok := req.GetMetadata("module"); ok {
		t.Fatal("reserved key module must not be in headers")
	}
	if v, ok := req.GetMetadata("x"); !ok || v.Value() != int64(1) {
		t.Fatalf("unknown key x lost: %#v", v.Value())
	}
	// 自定义 header 尝试设置保留键：不覆盖已知字段，且不写出。
	if r := req.AddMetadata("module", common.NewJsonValue("evil")); !r.HasValue() {
		t.Fatalf("AddMetadata failed: %s", r.Err)
	}
	if r := req.AddMetadata("status", common.NewJsonValue(99)); !r.HasValue() {
		t.Fatalf("AddMetadata failed: %s", r.Err)
	}
	raw, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	metaLen := leU32Test(t, raw, 20)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw[28:28+metaLen], &m); err != nil {
		t.Fatal(err)
	}
	if string(m["module"]) != `"m"` {
		t.Fatalf("module overridden: %s", m["module"])
	}
	if _, exists := m["status"]; exists {
		t.Fatalf("request must not emit status, got %s", m["status"])
	}
	if _, exists := m["reason"]; exists {
		t.Fatalf("request must not emit reason, got %s", m["reason"])
	}

	// 响应：已知字段优先于同名 header。
	resp := NewResponse()
	if r := resp.AddMetadata("status", common.NewJsonValue(123)); !r.HasValue() {
		t.Fatalf("AddMetadata failed: %s", r.Err)
	}
	resp.SetResult(common.StatusSuccess, "ok")
	respRaw, err := EncodeResponse(resp)
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	rmLen := leU32Test(t, respRaw, 20)
	var rm map[string]json.RawMessage
	if err := json.Unmarshal(respRaw[28:28+rmLen], &rm); err != nil {
		t.Fatal(err)
	}
	if string(rm["status"]) != "1" {
		t.Fatalf("response status overridden by header: %s", rm["status"])
	}
}

// TestMetadataFidelity_StaleHeadersCleared 验证同一业务对象再次解码时旧 headers 被替换、旧 content 清空。
func TestMetadataFidelity_StaleHeadersCleared(t *testing.T) {
	req := NewRequest()
	if !DecodeRequest(makeFrame(common.MessageTypeRequest, []byte(`{"old":1,"keep":"a"}`), []byte("body")), req, new(uint32)) {
		t.Fatal("first decode failed")
	}
	if _, ok := req.GetMetadata("old"); !ok {
		t.Fatal("old key missing after first decode")
	}
	if !DecodeRequest(makeFrame(common.MessageTypeRequest, []byte(`{"fresh":2}`), nil), req, new(uint32)) {
		t.Fatal("second decode failed")
	}
	if _, ok := req.GetMetadata("old"); ok {
		t.Fatal("stale header 'old' survived re-decode")
	}
	if _, ok := req.GetMetadata("keep"); ok {
		t.Fatal("stale header 'keep' survived re-decode")
	}
	if v, ok := req.GetMetadata("fresh"); !ok || v.Value() != int64(2) {
		t.Fatalf("fresh key missing: %#v", v.Value())
	}
	if _, content := req.GetContent(); len(content) != 0 {
		t.Fatalf("stale content survived re-decode: %q", content)
	}
	// 空 metadata 也应清空旧 headers。
	if !DecodeRequest(makeFrame(common.MessageTypeRequest, nil, nil), req, new(uint32)) {
		t.Fatal("empty metadata decode failed")
	}
	if _, ok := req.GetMetadata("fresh"); ok {
		t.Fatal("header survived empty-metadata decode")
	}
}

// TestMetadataFidelity_KnownFieldWrongTypeInvalid 验证已知字段类型不符/null/越界判 invalid
// 并丢弃整帧（§6.1）。
func TestMetadataFidelity_KnownFieldWrongTypeInvalid(t *testing.T) {
	metas := []string{
		`{"module":123}`,
		`{"module":null}`,
		`{"route":true}`,
		`{"msg_uuid":[]}`,
		`{"async_uuid":{}}`,
		`{"content_type":1.5}`,
		`{"timestamp":0}`,
		`{"timeout":-1}`,
		`{"timeout":1.5}`,
		`{"timeout":"100"}`,
		`{"timeout":1e2}`,
		`{"timeout":null}`,
		`{"timeout":18446744073709551616}`,
	}
	for _, meta := range metas {
		frame := makeFrame(common.MessageTypeRequest, []byte(meta), []byte("abc"))
		var req Request
		var used uint32
		if DecodeRequest(frame, &req, &used) {
			t.Errorf("request metadata %s must be rejected (invalid)", meta)
			continue
		}
		if used != uint32(len(frame)) {
			t.Errorf("request metadata %s: discard = %d, want whole frame %d", meta, used, len(frame))
		}
	}
	respMetas := []string{
		`{"status":-1}`,
		`{"status":4294967296}`,
		`{"status":1.0}`,
		`{"status":"0"}`,
		`{"status":null}`,
		`{"reason":123}`,
		`{"reason":null}`,
	}
	for _, meta := range respMetas {
		frame := makeFrame(common.MessageTypeResponse, []byte(meta), nil)
		var resp Response
		var used uint32
		if DecodeResponse(frame, &resp, &used) {
			t.Errorf("response metadata %s must be rejected (invalid)", meta)
			continue
		}
		if used != uint32(len(frame)) {
			t.Errorf("response metadata %s: discard = %d, want %d", meta, used, len(frame))
		}
	}
	// 边界合法值。
	okMetas := []string{
		`{"timeout":0,"status":0}`,
		`{"timeout":18446744073709551615}`,
		`{"status":4294967295}`,
		`{"module":"","route":""}`,
		// JSON 整数字面量 -0 的数值为 0（§6.1/§6.3）：与 C++/Rust 一致按 0 接受。
		`{"timeout":-0}`,
		`{"status":-0}`,
	}
	for _, meta := range okMetas {
		var resp Response
		if !DecodeResponse(makeFrame(common.MessageTypeResponse, []byte(meta), nil), &resp, new(uint32)) {
			t.Errorf("response metadata %s should be accepted", meta)
		}
	}
	var negZero Request
	if !DecodeRequest(makeFrame(common.MessageTypeRequest, []byte(`{"timeout":-0}`), nil), &negZero, new(uint32)) {
		t.Fatal("request metadata {\"timeout\":-0} should be accepted")
	}
	if got := negZero.GetTimeout(); got != 0 {
		t.Fatalf("timeout:-0 must decode to 0, got %d", got)
	}
}

// TestMetadataFidelity_OutOfDomainInvalid 验证越界整数、浮点溢出、孤立代理项导致 invalid。
func TestMetadataFidelity_OutOfDomainInvalid(t *testing.T) {
	metas := []string{
		`{"x":18446744073709551616}`,
		`{"x":-9223372036854775809}`,
		`{"x":1e400}`,
		`{"x":-1e400}`,
		`{"x":"\ud800"}`,
		`{"x":"\udc00"}`,
		`{"\ud800":1}`,
		`{"x":{"y":[1,2,18446744073709551616]}}`,
		`{"x":1}{`,
	}
	for _, meta := range metas {
		frame := makeFrame(common.MessageTypeRequest, []byte(meta), []byte("z"))
		var req Request
		var used uint32
		if DecodeRequest(frame, &req, &used) {
			t.Errorf("metadata %s must be invalid", meta)
			continue
		}
		if used != uint32(len(frame)) {
			t.Errorf("metadata %s: discard = %d, want %d", meta, used, len(frame))
		}
	}
}

// TestMetadataFidelity_EncodeErrors 验证编码失败分类：非法值 EncodeFailed(18)、超限 MessageTooLarge(20)，
// 且失败不产生帧。
func TestMetadataFidelity_EncodeErrors(t *testing.T) {
	req := NewRequest()
	req.AddMetadata("bad", common.NewJsonAnyValue(math.NaN()))
	if raw, err := EncodeRequest(req); err == nil {
		t.Fatalf("EncodeRequest(NaN) should fail, got %d bytes", len(raw))
	} else if code := common.ErrorCodeOf(err); code != common.TransportErrorEncodeFailed {
		t.Fatalf("NaN encode code = %d, want EncodeFailed(18): %v", code, err)
	}

	req = NewRequest()
	req.AddMetadata("inf", common.NewJsonAnyValue(math.Inf(1)))
	if _, err := EncodeRequest(req); common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("Inf encode error = %v, want code 18", err)
	}

	req = NewRequest()
	req.AddMetadata("utf8", common.NewJsonValue(string([]byte{0xff})))
	if _, err := EncodeRequest(req); common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("invalid UTF-8 value encode error = %v, want code 18", err)
	}

	req = NewRequest()
	req.SetRoute(string([]byte{0xff}))
	if _, err := EncodeRequest(req); common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("invalid UTF-8 known field encode error = %v, want code 18", err)
	}

	req = NewRequest()
	req.AddMetadata("big", common.NewJsonRawValue(json.RawMessage(`18446744073709551616`)))
	if _, err := EncodeRequest(req); common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("invalid raw value encode error = %v, want code 18", err)
	}

	resp := NewResponse()
	resp.AddMetadata("bad", common.NewJsonAnyValue(math.Inf(-1)))
	if _, err := EncodeResponse(resp); common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("response Inf encode error = %v, want code 18", err)
	}

	resp = NewResponse()
	resp.metadata.SetStatus(-1)
	if _, err := EncodeResponse(resp); common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("response status -1 encode error = %v, want code 18", err)
	}

	// 元数据超限 → 20。
	big := NewRequest()
	big.AddMetadata("blob", common.NewJsonValue(strings.Repeat("x", int(common.MaxMetadataLen))))
	if _, err := EncodeRequest(big); common.ErrorCodeOf(err) != common.TransportErrorMessageTooLarge {
		t.Fatalf("oversize metadata encode error = %v, want code 20", err)
	}

	// 内容超限 → 20。
	bigContent := NewRequest()
	bigContent.SetContent(common.ContentTypeBinary, make([]byte, common.MaxContentLen+1))
	if _, err := EncodeRequest(bigContent); common.ErrorCodeOf(err) != common.TransportErrorMessageTooLarge {
		t.Fatalf("oversize content encode error = %v, want code 20", err)
	}
}

// TestMetadataFidelity_WrapperPreservesEncodeCodes 验证 Request/Response 发送包装层
// 原样保留编码错误码（18/20）与文案，不把分类改写为未分类。
func TestMetadataFidelity_WrapperPreservesEncodeCodes(t *testing.T) {
	fake := withFakeTransceiver(t)

	req := NewRequest().SetRoute("/r")
	req.AddMetadata("bad", common.NewJsonAnyValue(math.NaN()))
	r1 := req.Send("srv", &Response{}, 10)
	if r1.HasValue() || r1.Code != common.TransportErrorEncodeFailed {
		t.Fatalf("Request.Send code = %d, want 18 (%s)", r1.Code, r1.Err)
	}
	if !strings.HasPrefix(r1.Err, "encode request failed") {
		t.Fatalf("Request.Send message = %q", r1.Err)
	}
	r2 := req.SendAsync("srv", 10)
	if r2.HasValue() || r2.Code != common.TransportErrorEncodeFailed {
		t.Fatalf("Request.SendAsync code = %d, want 18 (%s)", r2.Code, r2.Err)
	}
	_, ferr := req.SendAsyncWithFuture("srv", 10)
	if ferr == nil || common.ErrorCodeOf(ferr) != common.TransportErrorEncodeFailed {
		t.Fatalf("SendAsyncWithFuture error = %v, want code 18", ferr)
	}

	// 超限 → 20 经包装层保留。
	big := NewRequest().SetRoute("/r")
	big.SetContent(common.ContentTypeBinary, make([]byte, common.MaxContentLen+1))
	if r := big.SendAsync("srv", 10); r.HasValue() || r.Code != common.TransportErrorMessageTooLarge {
		t.Fatalf("oversize Request.SendAsync code = %d, want 20 (%s)", r.Code, r.Err)
	}

	// 响应包装层。
	resp := NewResponse()
	resp.AddMetadata("bad", common.NewJsonAnyValue(math.Inf(1)))
	resp.SetSendDataHandler(func(common.ClientId, []byte) bool { return true })
	if r := resp.Send(); r.HasValue() || r.Code != common.TransportErrorEncodeFailed {
		t.Fatalf("Response.Send code = %d, want 18 (%s)", r.Code, r.Err)
	}
	resp2 := NewResponse()
	resp2.AddMetadata("bad", common.NewJsonAnyValue(math.Inf(1)))
	resp2.SetAsyncUUID("listener")
	if r := resp2.SendAsync(); r.HasValue() || r.Code != common.TransportErrorEncodeFailed {
		t.Fatalf("Response.SendAsync code = %d, want 18 (%s)", r.Code, r.Err)
	}

	// 传输层带分类码的失败经包装层保留（不被改写为固定值）。
	fake.asyncResult = &common.BoolResult{}
	*fake.asyncResult = common.ErrBoolCode(common.TransportErrorNotConnected, "pipe gone")
	r5 := NewRequest().SetRoute("/r").SendAsync("srv", 10)
	if r5.HasValue() || r5.Code != common.TransportErrorNotConnected {
		t.Fatalf("send failure code = %d, want NotConnected(7) (%s)", r5.Code, r5.Err)
	}
	if !strings.HasPrefix(r5.Err, "send request failed: pipe gone") {
		t.Fatalf("send failure message = %q", r5.Err)
	}
	r6 := NewResponse().SetAsyncUUID("l").SendAsync()
	if r6.HasValue() || r6.Code != common.TransportErrorNotConnected {
		t.Fatalf("response send async failure code = %d, want 7 (%s)", r6.Code, r6.Err)
	}
}

// TestMetadataFidelity_ResponseRoundTrip 验证响应未知键保留、status/reason 字段与已知字段往返。
func TestMetadataFidelity_ResponseRoundTrip(t *testing.T) {
	meta := []byte(`{"module":"m","status":200,"reason":"OK","timeout":50,
		"x-deep":{"list":[{"k":[]} ,null]},"x-big":18446744073709551615,"x":""}`)
	src := makeFrame(common.MessageTypeResponse, meta, []byte{0x00, 0x01})
	resp := NewResponse()
	var used uint32
	if !DecodeResponse(src, resp, &used) || used != uint32(len(src)) {
		t.Fatalf("DecodeResponse failed used=%d", used)
	}
	st, reason := resp.GetResult()
	if st != common.StatusCode(200) || reason != "OK" {
		t.Fatalf("status/reason wrong: %d %q", st, reason)
	}
	raw, err := EncodeResponse(resp)
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	dst := NewResponse()
	if !DecodeResponse(raw, dst, new(uint32)) {
		t.Fatal("re-decode failed")
	}
	for _, key := range []string{"x-deep", "x-big", "x"} {
		a, _ := resp.GetMetadata(key)
		b, ok := dst.GetMetadata(key)
		if !ok || !semanticEqualJSON(t, a, b) {
			t.Fatalf("%s changed after round-trip: %#v vs %#v", key, a.Value(), b.Value())
		}
	}
	if h, _ := dst.GetMetadata("x-big"); h.Value() != json.Number("18446744073709551615") {
		t.Fatalf("x-big approximated: %#v", h.Value())
	}
	if s, _ := dst.GetMetadata("x"); s.Value() != "" {
		t.Fatalf("x empty string lost: %#v", s.Value())
	}
}

// TestMetadataFidelity_LegacyScalarWireStable 验证既有标量调用的编码字节保持不变
// （键集合与类型与 v1 标量路径一致，无新增字段）。
func TestMetadataFidelity_LegacyScalarWireStable(t *testing.T) {
	req := NewRequest()
	req.SetModule("m").SetRoute("/r").SetTimeout(100)
	req.metadata.SetMsgUUID("u")
	req.AddMetadata("id", common.NewJsonValue("abc"))
	req.AddMetadata("level", common.NewJsonValue(42))
	raw, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	metaLen := leU32Test(t, raw, 20)
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw[28 : 28+metaLen]))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"module": "\"m\"", "route": "\"/r\"", "timeout": "100", "msg_uuid": "\"u\"",
		"id": "\"abc\"", "level": "42",
	}
	if len(m) != 9 { // 7 known fields + 2 custom headers
		t.Fatalf("metadata keys = %d, want 9: %v", len(m), m)
	}
	for k, w := range want {
		var rm map[string]json.RawMessage
		_ = json.Unmarshal(raw[28:28+metaLen], &rm)
		if string(rm[k]) != w {
			t.Fatalf("key %s = %s, want %s", k, rm[k], w)
		}
	}
	// 解码后 getter 仍返回原标量类型。
	decReq := NewRequest()
	if !DecodeRequest(raw, decReq, new(uint32)) {
		t.Fatal("decode failed")
	}
	id, ok := decReq.GetMetadata("id")
	if !ok || id.Value() != "abc" {
		t.Fatalf("id = %#v", id.Value())
	}
	level, ok := decReq.GetMetadata("level")
	if !ok || level.Value() != int64(42) {
		t.Fatalf("level = %#v (%T)", level.Value(), level.Value())
	}
}

// TestMetadataFidelity_CodedErrorHelpers 验证 CodedError 的错误码与 Unwrap 契约。
func TestMetadataFidelity_CodedErrorHelpers(t *testing.T) {
	cause := errors.New("root")
	err := common.NewCodedErrorf(common.TransportErrorEncodeFailed, "bad %s", "value").WithCause(cause)
	if err.Error() != "bad value" {
		t.Fatalf("Error() = %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatal("Unwrap must expose cause")
	}
	if common.ErrorCodeOf(err) != common.TransportErrorEncodeFailed {
		t.Fatalf("ErrorCodeOf = %d", common.ErrorCodeOf(err))
	}
	if common.ErrorCodeOf(cause) != common.TransportErrorNone {
		t.Fatal("plain error should map to None")
	}
	if common.ErrorCodeOf(nil) != common.TransportErrorNone {
		t.Fatal("nil error should map to None")
	}
}
