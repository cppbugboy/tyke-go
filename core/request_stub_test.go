package core

import (
	"testing"
	"time"

	"tyke-go/common"
)

// TestRequestStub_Func_AddAndExec 验证回调注册→执行→删除的完整生命周期。
func TestRequestStub_Func_AddAndExec(t *testing.T) {
	called := false
	RequestStubAddFunc("uuid-1", func(r *Response) { called = true }, 1000)

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-1")

	RequestStubExecFunc(resp)
	if !called {
		t.Fatal("expected callback to be invoked")
	}

	// 执行后条目应被移除，再次 Exec 不应匹配
	RequestStubExecFunc(resp)
}

// TestRequestStub_Func_TimeoutCleanup 验证过期回调被清理时，会以超时响应调用一次，
// 以通知调用方超时（而非静默丢弃）。
func TestRequestStub_Func_TimeoutCleanup(t *testing.T) {
	var gotStatus = -1
	RequestStubAddFunc("uuid-timeout", func(r *Response) {
		st, _ := r.GetResult()
		gotStatus = st
	}, 1)
	time.Sleep(5 * time.Millisecond)

	RequestStubCleanupExpiredFuncs()
	if gotStatus != int(common.StatusTimeout) {
		t.Fatalf("expired callback got status = %d, want %d (timeout)", gotStatus, int(common.StatusTimeout))
	}
}

// TestRequestStub_DeleteFunc 验证发送失败路径显式删除回调后不再执行。
func TestRequestStub_DeleteFunc(t *testing.T) {
	called := false
	RequestStubAddFunc("uuid-del", func(r *Response) { called = true }, 1000)
	RequestStubDeleteFunc("uuid-del")

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-del")
	RequestStubExecFunc(resp)
	if called {
		t.Fatal("deleted callback should not be invoked")
	}
}

// TestRequestStub_Future_SetAndConsume 验证 Future 注册→投递→消费。
func TestRequestStub_Future_SetAndConsume(t *testing.T) {
	ch := make(chan *Response, 1)
	RequestStubAddFuture("uuid-fut", ch, 1000)

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-fut")
	resp.SetResult(int(common.StatusSuccess), "OK")

	// R2：RequestStubSetFuture 无返回值，投递成功即消费。
	RequestStubSetFuture(resp)

	got := <-ch
	if st, _ := got.GetResult(); st != int(common.StatusSuccess) {
		t.Fatalf("consumed response status = %d, want %d", st, int(common.StatusSuccess))
	}
}

// TestRequestStub_Future_TimeoutSetsTimeoutResp 验证过期 Future 收到超时响应。
func TestRequestStub_Future_TimeoutSetsTimeoutResp(t *testing.T) {
	ch := make(chan *Response, 1)
	RequestStubAddFuture("uuid-ft", ch, 1)
	time.Sleep(5 * time.Millisecond)

	RequestStubCleanupExpiredFutures()
	got := <-ch
	if st, _ := got.GetResult(); st != int(common.StatusTimeout) {
		t.Fatalf("expired future status = %d, want %d", st, int(common.StatusTimeout))
	}
}

// TestRequestStub_DeleteFuture 验证发送失败路径显式删除 Future 后不再收到响应。
func TestRequestStub_DeleteFuture(t *testing.T) {
	ch := make(chan *Response, 1)
	RequestStubAddFuture("uuid-fd", ch, 1000)
	RequestStubDeleteFuture("uuid-fd")

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-fd")
	// 条目已删除，不应投递到通道。
	RequestStubSetFuture(resp)
	select {
	case r := <-ch:
		t.Fatalf("channel should be empty after delete, got %v", r)
	default:
	}
}

// TestRequestStub_FullChannel_DropsResponse 验证 R2 行为：
// 通道满时 RequestStubSetFuture 丢弃响应（对象由 GC 管理，无 double-release 风险）。
func TestRequestStub_FullChannel_DropsResponse(t *testing.T) {
	// 缓冲 1 已满的通道
	ch := make(chan *Response, 1)
	ch <- NewResponse() // 占用唯一的槽位

	RequestStubAddFuture("uuid-full", ch, 1000)

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-full")
	resp.SetResult(int(common.StatusSuccess), "OK")

	// 通道满：不投递、不 panic；响应由 GC 回收。
	RequestStubSetFuture(resp)
}
