// Command client 是完整功能客户端示例：四种发送方式 + 发布/订阅。
//
// # 这个示例想说明什么
//
//  1. 客户端为什么也要 Start：异步响应/事件是**投递到本地监听地址**的，
//     所以客户端本身也要起一个 IPC 服务端（监听 -listener）。
//  2. 四种发送方式各自的语义和适用场景：
//     Send                 同步发送，阻塞拿响应 —— 最常见的 RPC
//     SendAsync            即发即弃，不关心响应（仍可填 async_uuid 收结果）
//     SendAsyncWithFunc    发送后注册回调，响应到达时执行
//     SendAsyncWithFuture  发送后拿到 Future，由调用方决定何时等待
//  3. 请求超时的两种表现（客户端超时 vs 服务端回 StatusTimeout）。
//  4. 发布/订阅：订阅 → 发布 → 退订，事件在本地按 topic 分发。
//
// # 运行方式
//
//	终端 A： go run ./examples/server -addr tyke_demo_server
//	终端 B： go run ./examples/client -addr tyke_demo_server -listener tyke_demo_client
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/core"
)

const (
	defaultAddr     = "tyke_demo_server"
	defaultListener = "tyke_demo_client"

	// demoTopic 是发布/订阅演示使用的主题（与 C++ 示例保持一致，便于对照）。
	demoTopic = "/demo/orders"
)

// title 打印分段标题，让 all 模式的输出好读。
func title(s string) {
	fmt.Printf("\n---------- %s ----------\n", s)
}

// printResponse 把响应打成一行，方便对比不同发送方式拿到的结果是否一致。
func printResponse(label string, response *core.Response) {
	status, reason := response.GetResult()
	contentType, content := response.GetContent()
	fmt.Printf("[%s] status=%s(%d) reason=%s content_type=%s size=%d\n",
		label, common.StatusCodeName(status), status, reason, contentType, len(content))
	if contentType == "text" || contentType == "json" {
		fmt.Printf("[%s] body=%s\n", label, string(content))
	}
}

// ============================================================================
// 1. 同步发送：Send 阻塞直到拿到响应或超时
// ============================================================================
func demoSync(addr string) {
	title("1. 同步发送")

	// NewRequest 返回可直接链式配置的请求；用完交给 GC，无需归还。
	request := core.NewRequest().
		SetModule("demo.client").   // 调用方模块名（元数据）
		SetRoute("/api/demo/echo"). // 服务端路由
		SetContent(common.ContentTypeText, []byte("hello tyke"))

	// 自定义元数据：框架原样透传，业务可用于链路追踪等。
	_ = request.AddMetadata("trace_id", common.NewJsonValue("trace-001"))

	// 响应对象由调用方提供；Send 返回的是"发送/等待是否成功"，
	// 业务结果在 response 的 status 里。
	response := core.NewResponse()
	if r := request.Send(addr, response); r.HasValue() {
		printResponse("sync", response)
	} else {
		// 传输层失败（连接失败、超时、对端关闭…）通过 Code 分类。
		fmt.Printf("[sync] send failed: code=%s detail=%s\n",
			common.TransportErrorCodeName(r.Code), r.Err)
	}
}

// ============================================================================
// 2. JSON 内容
// ============================================================================
func demoJSON(addr string) {
	title("2. JSON 请求")

	request := core.NewRequest().
		SetModule("demo.client").
		SetRoute("/api/demo/json").
		SetContent(common.ContentTypeJson, []byte(`{"user":"nick","n":42}`))

	response := core.NewResponse()
	if r := request.Send(addr, response); r.HasValue() {
		printResponse("json", response)
	} else {
		fmt.Printf("[json] send failed: %s\n", r.Err)
	}
}

// ============================================================================
// 3. 路由不存在：服务端处理器链找不到路由，回 StatusRouteError
// ============================================================================
func demoNotFound(addr string) {
	title("3. 路由不存在")

	request := core.NewRequest().SetRoute("/api/demo/missing") // 服务端没有注册这个路由

	response := core.NewResponse()
	if r := request.Send(addr, response); r.HasValue() {
		// 注意：这里 r 成功 —— "发送成功"并不等于"业务成功"。
		printResponse("missing", response)
	} else {
		fmt.Printf("[missing] send failed: %s\n", r.Err)
	}
}

// ============================================================================
// 4. 处理器超时：用异步回调才能看到服务端回的 StatusTimeout
// ============================================================================
//
// 为什么不用同步 Send：
//
//	同步 Send 会把同一个超时写给"客户端等待"和"请求元数据"。客户端总是在
//	自己超时的那一刻放弃等待，因此看不到服务端 300ms 后主动回的 StatusTimeout。
//	异步回调 + 短元数据超时（300ms）+ 长客户端等待（3s）才能观察到它。
func demoTimeout(addr, listener string) {
	title("4. 处理器超时")

	request := core.NewRequest().
		SetRoute("/api/demo/slow"). // 服务端 sleep 1500ms
		SetAsyncUUID(listener).     // 响应投递到本进程监听地址
		SetContent(common.ContentTypeText, []byte("timeout probe"))

	done := make(chan struct{}, 1)

	// 第三个参数是**元数据里的超时**（300ms），决定服务端多久判定超时。
	if r := request.SendAsyncWithFunc(addr, func(response *core.Response) {
		printResponse("timeout", response)
		done <- struct{}{}
	}, 300); !r.HasValue() {
		fmt.Printf("[timeout] send failed: %s\n", r.Err)
		return
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		fmt.Println("[timeout] no response within 3s")
	}
}

// ============================================================================
// 5. 即发即弃：SendAsync 不等待响应
// ============================================================================
//
// 仍然填 async_uuid：服务端处理完会把响应投递过来，由客户端的**响应路由器**
// 接收（见 main 里的 /api/demo/echo 注册）。不填也能发，只是拿不到结果。
func demoFireAndForget(addr, listener string) {
	title("5. 即发即弃")

	request := core.NewRequest().
		SetRoute("/api/demo/echo").
		SetAsyncUUID(listener).
		SetContent(common.ContentTypeText, []byte("fire and forget"))

	if r := request.SendAsync(addr); r.HasValue() {
		fmt.Println("[async] sent (响应稍后由响应路由器打印)")
	} else {
		fmt.Printf("[async] send failed: %s\n", r.Err)
	}
}

// ============================================================================
// 6. 回调模式：响应到达时执行回调
// ============================================================================
func demoCallback(addr, listener string) {
	title("6. 回调模式")

	request := core.NewRequest().
		SetRoute("/api/demo/async").
		SetAsyncUUID(listener).
		SetContent(common.ContentTypeText, []byte("callback payload"))

	done := make(chan struct{}, 1)
	if r := request.SendAsyncWithFunc(addr, func(response *core.Response) {
		printResponse("callback", response)
		// 回调在框架的工作协程里执行：只做轻量处理，不要长时间阻塞。
		done <- struct{}{}
	}); !r.HasValue() {
		fmt.Printf("[callback] send failed: %s\n", r.Err)
		return
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		fmt.Println("[callback] no response within 3s")
	}
}

// ============================================================================
// 7. Future 模式：由调用方决定何时等待
// ============================================================================
func demoFuture(addr, listener string) {
	title("7. Future 模式")

	request := core.NewRequest().
		SetRoute("/api/demo/async").
		SetAsyncUUID(listener).
		SetContent(common.ContentTypeText, []byte("future payload"))

	future, err := request.SendAsyncWithFuture(addr)
	if err != nil {
		fmt.Printf("[future] send failed: %s\n", err)
		return
	}

	// 发出后可以先做别的事，需要结果时再等。
	response, err := future.GetResponseWithTimeout(3000)
	if err != nil {
		fmt.Printf("[future] no response: %s\n", err)
		return
	}
	printResponse("future", response)
}

// ============================================================================
// 8. 发布/订阅
// ============================================================================
//
// 订阅时声明的 listener 是**事件投递地址**，不是发起订阅的那条连接。
// 服务端发布时会向该地址的监听者推送 kEvent，由本地事件处理器接收。
func demoPubSub(addr, listener string) {
	title("8. 发布/订阅")

	request := core.NewRequest()

	if r := request.Subscribe(addr, listener, demoTopic); !r.HasValue() {
		fmt.Printf("[pubsub] subscribe failed: %s\n", r.Err)
		return
	}
	fmt.Printf("[pubsub] subscribed topic=%s\n", demoTopic)

	// 发布是即发即弃：服务端广播给该 topic 的所有订阅者。
	if r := request.PublishContent(addr, demoTopic, common.ContentTypeJson, []byte(`{"order":1}`)); !r.HasValue() {
		fmt.Printf("[pubsub] publish failed: %s\n", r.Err)
	}
	fmt.Println("[pubsub] published")

	// 事件是异步投递的，留一点时间让本地事件处理器打印出来（仅示例需要）。
	time.Sleep(500 * time.Millisecond)

	if r := request.Unsubscribe(addr, listener, demoTopic); !r.HasValue() {
		fmt.Printf("[pubsub] unsubscribe failed: %s\n", r.Err)
		return
	}
	fmt.Println("[pubsub] unsubscribed")
}

// ============================================================================
// main
// ============================================================================

func main() {
	addr := flag.String("addr", defaultAddr, "目标服务端 IPC 服务名")
	listener := flag.String("listener", defaultListener, "订阅/异步响应使用的本端监听名")
	flag.Parse()

	// ========================================================================
	// 客户端也要起服务端：异步响应/事件都投递到 listener 地址
	// ========================================================================
	framework := core.App()
	framework.SetOptions(core.FrameworkOptions{AllowNonUUIDName: true})
	framework.SetLogConfig("./client.log", "info", 16, 2)

	if r := framework.Start(*listener); !r.HasValue() {
		fmt.Fprintf(os.Stderr, "client start failed: %s\n", r.Err)
		os.Exit(1)
	}
	defer func() {
		// 返回值 false 表示"已经关闭过"，不是错误。
		_ = framework.Shutdown()
	}()

	// ========================================================================
	// 事件处理器：按 topic 注册的优先，全局处理器兜底
	// ========================================================================
	core.SetGlobalEventHandler(func(topic string, content []byte) {
		fmt.Printf("[event:global] topic=%s body=%s\n", topic, string(content))
	})
	core.SubscribeEventHandler(demoTopic, func(topic string, content []byte) {
		fmt.Printf("[event:topic] topic=%s body=%s\n", topic, string(content))
	})
	defer core.UnsubscribeEventHandler(demoTopic)

	// 响应路由器：即发即弃的 ResponseAsync 会按路由分发到这里。
	core.GetResponseRouter().GetRoot().
		AddSubGroup("/api").AddRouteHandler("/demo/echo", func(response *core.Response) {
		printResponse("response-router", response)
	})

	// 等待服务端就绪（示例里用一个短 sleep；生产代码应做重试或健康检查）。
	time.Sleep(200 * time.Millisecond)

	// ========================================================================
	// 依次运行全部演示
	// ========================================================================
	demoSync(*addr)
	demoJSON(*addr)
	demoNotFound(*addr)
	demoTimeout(*addr, *listener)
	demoFireAndForget(*addr, *listener)
	demoCallback(*addr, *listener)
	demoFuture(*addr, *listener)
	demoPubSub(*addr, *listener)

	// 给异步投递（事件/即发即弃响应）留一点打印时间，然后正常关闭。
	time.Sleep(500 * time.Millisecond)
	fmt.Println("\nclient done")
}
