package core

import (
	"testing"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
)

// captureSend 记录 tryReplyOverloaded 实际发出的响应。
type captureSend struct {
	called bool
	data   []byte
}

func (c *captureSend) handler() SendDataHandler {
	return func(_ ipc.ClientId, bytes []byte) bool {
		c.called = true
		c.data = append([]byte(nil), bytes...)
		return true
	}
}

// TestReplyOverloaded_SyncRequest 验证同步请求在背压时被回一条 kOverloaded。
func TestReplyOverloaded_SyncRequest(t *testing.T) {
	request := NewRequest().
		SetMessageType(common.MessageTypeRequest).
		SetMsgUUID("11111111-2222-4333-8444-555555555555").
		SetRoute("/overload/sync")
	raw, err := EncodeRequest(request)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	var capture captureSend
	ReplyOverloaded(ipc.ClientId(7), raw, capture.handler())

	if !capture.called {
		t.Fatal("overload reply was not sent")
	}
	var decoded Response
	var size uint32
	if !DecodeResponse(capture.data, &decoded, &size) {
		t.Fatal("overload reply is not a valid response")
	}
	status, reason := decoded.GetResult()
	if status != common.StatusOverloaded {
		t.Fatalf("status = %d, want %d", status, common.StatusOverloaded)
	}
	if reason == "" {
		t.Fatal("reason should be non-empty")
	}
	if got := decoded.GetMsgUUID(); got != request.GetMsgUUID() {
		t.Fatalf("msg_uuid = %q, want %q", got, request.GetMsgUUID())
	}
	if msgType := decoded.GetMessageType(); msgType != common.MessageTypeResponse {
		t.Fatalf("reply type = %v, want response", msgType)
	}
}

// TestReplyOverloaded_IgnoresNonRequest 验证响应/事件类消息不会被回包，
// 避免回声风暴。
func TestReplyOverloaded_IgnoresNonRequest(t *testing.T) {
	for _, msgType := range []common.MessageType{
		common.MessageTypeResponse,
		common.MessageTypeResponseAsync,
		common.MessageTypeEvent,
		common.MessageTypePublish,
		common.MessageTypeSubscribe,
	} {
		response := NewResponse().
			SetMessageType(msgType).
			SetMsgUUID("33333333-4444-4555-8666-777777777777")
		raw, err := EncodeResponse(response)
		if err != nil {
			t.Fatalf("encode failed for %v: %v", msgType, err)
		}
		var capture captureSend
		ReplyOverloaded(ipc.ClientId(1), raw, capture.handler())
		if capture.called {
			t.Fatalf("type %v should not receive an overload reply", msgType)
		}
	}
}

// TestReplyOverloaded_DropsMalformed 验证坏数据不会 panic、也不会回包。
func TestReplyOverloaded_DropsMalformed(t *testing.T) {
	cases := [][]byte{
		nil,
		[]byte("short"),
		make([]byte, common.ProtocolHeaderSize), // 魔数全 0
	}
	for i, raw := range cases {
		var capture captureSend
		ReplyOverloaded(ipc.ClientId(1), raw, capture.handler())
		if capture.called {
			t.Fatalf("case %d should not reply", i)
		}
	}
}

// TestReplyOverloaded_NoMsgUUID 验证缺 msg_uuid 时不回包（无法配对）。
func TestReplyOverloaded_NoMsgUUID(t *testing.T) {
	request := NewRequest().SetMessageType(common.MessageTypeRequest).SetRoute("/no-uuid")
	raw, err := EncodeRequest(request)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}
	var capture captureSend
	ReplyOverloaded(ipc.ClientId(1), raw, capture.handler())
	if capture.called {
		t.Fatal("reply without msg_uuid must be dropped")
	}
}

// TestOverloadCallbackPlumbedIntoServer 验证 IPCServer 能注册/清除背压回调。
func TestOverloadCallbackPlumbedIntoServer(t *testing.T) {
	server := ipc.NewIPCServer()
	server.SetOverloadCallback(func(ipc.ClientId, []byte) {})
	server.SetOverloadCallback(nil) // 允许清除
}

// TestReplyOverloaded_AsyncRequestUsesAsyncReplyType 验证异步请求回的是
// 对应的异步响应类型，并带上 async_uuid。
func TestReplyOverloaded_AsyncRequestUsesAsyncReplyType(t *testing.T) {
	request := NewRequest().
		SetMessageType(common.MessageTypeRequestAsyncFuture).
		SetMsgUUID("99999999-8888-4777-8666-555555555555").
		SetAsyncUUID("listener-uuid").
		SetRoute("/overload/async")
	raw, err := EncodeRequest(request)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	// 异步回包走 transceiver；注入替身截获。
	fake := withFakeTransceiver(t)
	ReplyOverloaded(ipc.ClientId(1), raw, nil)

	sendCalls, asyncCalls := fake.calls()
	if sendCalls != 0 || asyncCalls != 1 {
		t.Fatalf("calls send=%d async=%d, want async=1", sendCalls, asyncCalls)
	}
	if fake.lastServer != "listener-uuid" {
		t.Fatalf("async target = %q, want listener-uuid", fake.lastServer)
	}

	var decoded Response
	var size uint32
	if !DecodeResponse(fake.lastRequest, &decoded, &size) {
		t.Fatal("async overload reply is not a valid response")
	}
	if got := decoded.GetMessageType(); got != common.MessageTypeResponseAsyncFuture {
		t.Fatalf("reply type = %v", got)
	}
	status, _ := decoded.GetResult()
	if status != common.StatusOverloaded {
		t.Fatalf("status = %d", status)
	}

	// 元数据里必须带 async_uuid：对端据此把响应投递到监听地址。
	if got := decoded.GetAsyncUUID(); got != "listener-uuid" {
		t.Fatalf("async_uuid = %q, want listener-uuid", got)
	}
}
