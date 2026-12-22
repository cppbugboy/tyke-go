package core

import (
	"context"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
)

// TestRequestContext_DefaultsToBackground 验证客户端侧构造的 Request
// 永远能拿到非 nil 的 Context，且不会被取消。
func TestRequestContext_DefaultsToBackground(t *testing.T) {
	request := NewRequest()
	ctx := request.Context()
	if ctx == nil {
		t.Fatal("Context() must never return nil")
	}
	select {
	case <-ctx.Done():
		t.Fatal("default context must not be done")
	default:
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("default context Err() = %v, want nil", err)
	}

	// SetContext(nil) 等价于清除，仍回落到 Background。
	request.SetContext(nil)
	if request.Context() == nil {
		t.Fatal("Context() after SetContext(nil) must not be nil")
	}
}

// TestRequestContext_SetAndRead 验证 SetContext 之后能读回同一个上下文。
func TestRequestContext_SetAndRead(t *testing.T) {
	type key struct{}
	request := NewRequest()
	ctx := context.WithValue(context.Background(), key{}, "v")
	request.SetContext(ctx)
	if request.Context() != ctx {
		t.Fatal("Context() did not return the context set by SetContext")
	}
	if got := request.Context().Value(key{}); got != "v" {
		t.Fatalf("value = %v, want v", got)
	}
}

// TestRequestHandler_BindsTimeoutContext 验证框架在分发前把带超时的上下文
// 绑定到请求上，且业务在处理器内部就能观察到超时。
//
// 注意：处理器返回后框架会 cancel 该上下文（与 C++ 侧 snd() 的收尾一致），
// 所以"处理器结束后"看到的是 context.Canceled 而不是 DeadlineExceeded。
// 能观察到 DeadlineExceeded 的时间窗是处理器执行期间。
func TestRequestHandler_BindsTimeoutContext(t *testing.T) {
	var (
		observed    context.Context
		insideErr   error
		handlerDone = make(chan struct{})
	)
	route := "/ctx/timeout"

	GetRequestRouter().GetRoot().AddRouteHandler(route, func(request *Request, response *Response) {
		defer close(handlerDone)
		observed = request.Context()
		// 处理耗时超过元数据声明的超时（50ms），期间上下文应变为已超时。
		select {
		case <-observed.Done():
			insideErr = observed.Err()
		case <-time.After(2 * time.Second):
			insideErr = nil
		}
		// 超时之后仍写响应：验证框架已通过 done/timeoutExited 串行化了
		// 超时协程与主协程对 response 的访问，不再有数据竞争。
		response.SetResult(common.StatusSuccess, "late")
	})

	request := NewRequest().SetRoute(route).SetTimeout(50)
	RequestHandler(0, request, func(_ ipc.ClientId, _ []byte) bool { return true })

	<-handlerDone
	if observed == nil {
		t.Fatal("handler did not receive a context")
	}
	if _, ok := observed.Deadline(); !ok {
		t.Fatal("context should carry a deadline")
	}
	if insideErr != context.DeadlineExceeded {
		t.Fatalf("inside handler Err() = %v, want DeadlineExceeded", insideErr)
	}
}

// TestRequestHandlerAsync_BindsTimeoutContext 验证异步路径同样绑定上下文。
func TestRequestHandlerAsync_BindsTimeoutContext(t *testing.T) {
	var observed context.Context
	route := "/ctx/async"

	GetRequestRouter().GetRoot().AddRouteHandler(route, func(request *Request, response *Response) {
		observed = request.Context()
		response.SetResult(common.StatusSuccess, "ok")
	})

	request := NewRequest().
		SetRoute(route).
		SetMessageType(common.MessageTypeRequestAsyncFunc).
		SetTimeout(50)
	RequestHandlerAsync(request)

	if observed == nil {
		t.Fatal("async handler did not receive a context")
	}
	if _, ok := observed.Deadline(); !ok {
		t.Fatal("async context should carry a deadline")
	}
}
