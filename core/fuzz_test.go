// 协议解码的 fuzz 目标。
//
// DecodeRequest / DecodeResponse 直接消费不可信的线上字节，是整条链路里
// 唯一"把任意字节交给结构体解析"的地方（含 JSON 元数据）。要求：任意输入
// 都不能 panic，且返回 true 时 dataSize 必须落在 [0, len(data)] 内。
package core

import (
	"testing"
)

// FuzzDecodeRequest 验证任意字节都不会让请求解码 panic。
func FuzzDecodeRequest(f *testing.F) {
	valid := NewRequest()
	valid.SetModule("m").SetRoute("/r").SetMsgUUID("fuzz-uuid")
	valid.SetContent(0, []byte("payload"))
	if encoded, err := EncodeRequest(valid); err == nil {
		f.Add(encoded)
	}
	f.Add([]byte{})
	f.Add([]byte("TYKE"))                            // 只有魔数
	f.Add([]byte("XXXX" + string(make([]byte, 24)))) // 坏魔数
	f.Add(make([]byte, 28))                          // 全零头

	f.Fuzz(func(t *testing.T, data []byte) {
		request := NewRequest()
		var used uint32
		ok := DecodeRequest(data, request, &used)
		if used > uint32(len(data)) {
			t.Fatalf("dataSize %d exceeds input length %d", used, len(data))
		}
		if !ok {
			return
		}
		// 成功解码：重新编码必须成功（往返不产生非法状态）。
		if _, err := EncodeRequest(request); err != nil {
			t.Fatalf("re-encode of a successfully decoded request failed: %v", err)
		}
	})
}

// FuzzDecodeResponse 验证任意字节都不会让响应解码 panic。
func FuzzDecodeResponse(f *testing.F) {
	valid := NewResponse()
	valid.SetResult(0, "ok").SetTopic("t")
	valid.SetContent(0, []byte("payload"))
	if encoded, err := EncodeResponse(valid); err == nil {
		f.Add(encoded)
	}
	f.Add([]byte{})
	f.Add(make([]byte, 28))

	f.Fuzz(func(t *testing.T, data []byte) {
		response := NewResponse()
		var used uint32
		ok := DecodeResponse(data, response, &used)
		if used > uint32(len(data)) {
			t.Fatalf("dataSize %d exceeds input length %d", used, len(data))
		}
		if !ok {
			return
		}
		if _, err := EncodeResponse(response); err != nil {
			t.Fatalf("re-encode of a successfully decoded response failed: %v", err)
		}
	})
}
