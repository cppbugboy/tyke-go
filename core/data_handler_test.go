package core

import (
	"testing"

	"github.com/cppbugboy/tyke-go/ipc"
)

// =========================================================================
// nil send handler 不 panic
// =========================================================================

func TestDataCallbackNilSendHandlerNoPanic(t *testing.T) {
	// 构造一条版本不兼容的请求：DataCallback 会尝试回 kVersionMismatch，
	// 需要 send handler 才能发送；传 nil 时必须安全丢弃而不是 panic。
	req := NewRequest()
	req.SetModule("m").SetRoute("/r").SetMsgUUID("g4-uuid")
	req.SetContent(0, []byte("x"))
	payload, err := EncodeRequest(req)
	if err != nil || len(payload) == 0 {
		t.Fatalf("encode failed: %v", err)
	}
	// 把 Reserved[0]（版本号）改成 99，触发版本不匹配路径。
	if len(payload) < 9 {
		t.Fatalf("encoded request too short: %d", len(payload))
	}
	payload[8] = 99

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("G-4 regression: DataCallback panicked with nil send handler: %v", r)
		}
	}()
	consumed := DataCallback(ipc.ClientId(1), payload, nil)
	if consumed == nil || *consumed != 0 {
		t.Fatalf("expected version-mismatch request to be discarded (consumed=0), got %v", consumed)
	}
}
