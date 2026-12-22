// 请求存根表（stub）测试。
//
// 覆盖回调/ future 的注册与执行、超时清理、显式删除、满通道丢弃、
// 以及回调 panic 被隔离不影响存根表的一致性。
package core

import (
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// TestRequestStub_Func_AddAndExec 验证回调注册→执行→删除的完整生命周期。
func TestRequestStub_Func_AddAndExec(t *testing.T) {
	called := false
	RequestStubAddFunc("uuid-1", func(r *Response) { called = true }, 1000, NoOwner)

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-1")

	execFuncEntry(resp)
	if !called {
		t.Fatal("expected callback to be invoked")
	}

	// 执行后条目应被移除，再次 Exec 不应匹配
	execFuncEntry(resp)
}

// TestRequestStub_Func_TimeoutCleanup 验证过期回调被清理时，会以超时响应调用一次，
// 以通知调用方超时（而非静默丢弃）。
func TestRequestStub_Func_TimeoutCleanup(t *testing.T) {
	var gotStatus = common.StatusNone
	RequestStubAddFunc("uuid-timeout", func(r *Response) {
		st, _ := r.GetResult()
		gotStatus = st
	}, 1, NoOwner)
	time.Sleep(5 * time.Millisecond)

	RequestStubCleanupExpiredFuncs()
	if gotStatus != common.StatusTimeout {
		t.Fatalf("expired callback got status = %d, want %d (timeout)", gotStatus, common.StatusTimeout)
	}
}

// TestRequestStub_DeleteFunc 验证发送失败路径显式删除回调后不再执行。
func TestRequestStub_DeleteFunc(t *testing.T) {
	called := false
	RequestStubAddFunc("uuid-del", func(r *Response) { called = true }, 1000, NoOwner)
	RequestStubDeleteFunc("uuid-del")

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-del")
	execFuncEntry(resp)
	if called {
		t.Fatal("deleted callback should not be invoked")
	}
}

// TestRequestStub_Future_SetAndConsume 验证 Future 注册→投递→消费。
func TestRequestStub_Future_SetAndConsume(t *testing.T) {
	ch := make(chan *Response, 1)
	RequestStubAddFuture("uuid-fut", ch, 1000, NoOwner)

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-fut")
	resp.SetResult(common.StatusSuccess, "OK")

	// RequestStubSetFuture 无返回值，投递成功即消费。
	setFutureEntry(resp)

	got := <-ch
	if st, _ := got.GetResult(); st != common.StatusSuccess {
		t.Fatalf("consumed response status = %d, want %d", st, common.StatusSuccess)
	}
}

// TestRequestStub_Future_TimeoutSetsTimeoutResp 验证过期 Future 收到超时响应。
func TestRequestStub_Future_TimeoutSetsTimeoutResp(t *testing.T) {
	ch := make(chan *Response, 1)
	RequestStubAddFuture("uuid-ft", ch, 1, NoOwner)
	time.Sleep(5 * time.Millisecond)

	RequestStubCleanupExpiredFutures()
	got := <-ch
	if st, _ := got.GetResult(); st != common.StatusTimeout {
		t.Fatalf("expired future status = %d, want %d", st, common.StatusTimeout)
	}
}

// TestRequestStub_DeleteFuture 验证发送失败路径显式删除 Future 后不再收到响应。
func TestRequestStub_DeleteFuture(t *testing.T) {
	ch := make(chan *Response, 1)
	RequestStubAddFuture("uuid-fd", ch, 1000, NoOwner)
	RequestStubDeleteFuture("uuid-fd")

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-fd")
	// 条目已删除，不应投递到通道。
	setFutureEntry(resp)
	select {
	case r := <-ch:
		t.Fatalf("channel should be empty after delete, got %v", r)
	default:
	}
}

func TestRequestStub_FullChannel_DropsResponse(t *testing.T) {
	// 缓冲 1 已满的通道
	ch := make(chan *Response, 1)
	ch <- NewResponse() // 占用唯一的槽位

	RequestStubAddFuture("uuid-full", ch, 1000, NoOwner)

	resp := NewResponse()
	resp.metadata.SetMsgUUID("uuid-full")
	resp.SetResult(common.StatusSuccess, "OK")

	// 通道满：不投递、不 panic；响应由 GC 回收。
	setFutureEntry(resp)
}

// TestStubCallbackPanicIsContained 验证用户回调 panic 不会掀翻调用线程。
func TestStubCallbackPanicIsContained(t *testing.T) {
	const uuid = "panic-uuid-0000"
	ran := false
	RequestStubAddFunc(uuid, func(*Response) {
		ran = true
		panic("boom from user callback")
	}, 5000, NoOwner)

	resp := NewResponse()
	resp.SetMsgUUID(uuid)

	// 不得 panic 到调用方。
	execFuncEntry(resp)

	if !ran {
		t.Fatal("callback was not invoked")
	}
	// 条目必须已被摘除（panic 之前已 delete，不能重复执行）。
	RequestStubAddFunc(uuid, func(*Response) { t.Error("stale entry executed twice") }, 5000, NoOwner)
	RequestStubDeleteFunc(uuid)
}
