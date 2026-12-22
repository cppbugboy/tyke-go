// Command server 是完整功能服务端示例：Framework + 路由 + 过滤器 + 发布/订阅。
//
// # 这个示例想说明什么
//
//  1. Framework 的启动/关闭顺序（协程池 → 时间轮 → 服务端 → 日志）。
//  2. 请求路由：按前缀分组注册处理器，分组上的过滤器会作用到所有子路由。
//  3. 过滤器链是"洋葱模型"：按注册顺序执行 Before，处理器执行完后再按相反
//     顺序执行 After。
//  4. 处理器如何读请求、写响应（状态码 + 内容类型 + 内容）。
//  5. 服务端主动向连接推送（SendToClient），以及连接/断开回调。
//  6. 健康检查：IsRunning()（存活）与 IsReady()（就绪）的区别，以及把
//     健康状态与指标一起输出的写法（见「5. 健康检查」一节）。
//
// # 运行方式
//
//	终端 A： go run ./examples/server -addr tyke_demo_server
//	终端 B： go run ./examples/client -addr tyke_demo_server -listener tyke_demo_client
//
// 服务端本身没有交互逻辑，它只是监听并响应；Ctrl+C 退出。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/core"
	"github.com/cppbugboy/tyke-go/examples/internal/exampleutil"
	"github.com/cppbugboy/tyke-go/ipc"
)

const defaultAddr = "tyke_demo_server"

// ============================================================================
// 1. 过滤器：在处理器前后插入逻辑
// ============================================================================
//
// 过滤器挂在分组上，对该分组及其所有子路由生效。
// Before 返回 false 会中断整条链（处理器也不会执行）。

// logFilter 在处理器前后各打一行日志，便于看到洋葱模型的执行顺序。
type logFilter struct{}

func (logFilter) Before(request *core.Request, _ *core.Response) bool {
	fmt.Printf("[filter:before] route=%s msg_uuid=%s\n", request.GetRoute(), request.GetMsgUUID())
	return true
}

func (logFilter) After(request *core.Request, response *core.Response) bool {
	status, reason := response.GetResult()
	fmt.Printf("[filter:after]  route=%s status=%s(%d) reason=%s\n",
		request.GetRoute(), common.StatusCodeName(status), status, reason)
	return true
}

// traceIDFilter 把请求里的自定义元数据 trace_id 带到响应里。
//
// 元数据是协议规定的 JSON headers，业务可以用它传递链路追踪 id、租户、
// 灰度标记等框架本身不关心的信息。
type traceIDFilter struct{}

func (traceIDFilter) Before(request *core.Request, response *core.Response) bool {
	if v, ok := request.GetMetadata("trace_id"); ok {
		_ = response.AddMetadata("trace_id", v)
	}
	return true
}

func (traceIDFilter) After(*core.Request, *core.Response) bool { return true }

// responseLogFilter 是响应路由上的过滤器：对"异步响应"做统一记录。
type responseLogFilter struct{}

func (responseLogFilter) Before(response *core.Response) bool {
	status, _ := response.GetResult()
	fmt.Printf("[response-filter] route=%s status=%s\n", response.GetRoute(), common.StatusCodeName(status))
	return true
}

func (responseLogFilter) After(*core.Response) bool { return true }

// ============================================================================
// 2. 处理器：读请求 → 写响应
// ============================================================================

// handleEcho 原样回显内容。最简单的处理器形态。
func handleEcho(request *core.Request, response *core.Response) {
	contentType, content := request.GetContent()
	response.SetResult(common.StatusSuccess, "echo").
		SetContent(common.ParseContentType(contentType), content)
}

// handleJSON 校验内容类型，并把收到的 JSON 包一层结构返回。
func handleJSON(request *core.Request, response *core.Response) {
	_, content := request.GetContent()
	var body map[string]any
	if err := json.Unmarshal(content, &body); err != nil {
		// 状态码是协议的一部分，客户端据此判断该重试/改参数/放弃。
		response.SetResult(common.StatusContentError, "invalid json")
		return
	}
	reply, _ := json.Marshal(map[string]any{"received": body, "server": "go"})
	response.SetResult(common.StatusSuccess, "ok").
		SetContent(common.ContentTypeJson, reply)
}

// handleSlow 故意超过请求超时。
//
// 框架在请求超时后会**主动**回一条 StatusTimeout 响应（客户端因此不会干等）。
// 注意：客户端若用同步 Send 并以同一个超时值等待，会先于服务端超时返回，
// 所以演示超时要用异步+回调（见客户端示例的 timeout 模式）。
func handleSlow(_ *core.Request, response *core.Response) {
	time.Sleep(1500 * time.Millisecond)
	response.SetResult(common.StatusSuccess, "slow done").
		SetContent(common.ContentTypeText, []byte("slow done"))
}

// handleAsync 是异步请求的处理器：响应由框架按 async_uuid 投递回调用方。
func handleAsync(request *core.Request, response *core.Response) {
	contentType, content := request.GetContent()
	response.SetResult(common.StatusSuccess, "async ok").
		SetContent(common.ParseContentType(contentType), content)
}

// handleValidate 演示 StatusInvalidArgument：内容非空但缺少必需的 JSON 字段。
//
// 这类失败是**调用方参数错误**，重试同样的请求只会得到同样的结果，因此用
// 不可重试的 StatusInvalidArgument，而不是 StatusFailure 或可重试类状态码。
func handleValidate(request *core.Request, response *core.Response) {
	_, content := request.GetContent()
	if len(content) == 0 {
		response.SetResult(common.StatusInvalidArgument, "empty body: user is required")
		return
	}
	var body map[string]any
	if err := json.Unmarshal(content, &body); err != nil {
		response.SetResult(common.StatusInvalidArgument, "body is not valid json")
		return
	}
	if _, ok := body["user"]; !ok {
		response.SetResult(common.StatusInvalidArgument, "missing required field: user")
		return
	}
	response.SetResult(common.StatusSuccess, "ok").SetContent(common.ContentTypeJson, []byte(`{"ok":true}`))
}

// handleSecure 演示 StatusAccessDenied：缺少调用方凭据时拒绝。
//
// 权限判断属于**业务策略**（框架不做认证），因此这个状态码由业务处理器产出。
// 它不可重试——同样的请求再发一次仍然会被拒绝。
func handleSecure(request *core.Request, response *core.Response) {
	if _, ok := request.GetMetadata("auth_token"); !ok {
		response.SetResult(common.StatusAccessDenied, "missing auth_token")
		return
	}
	response.SetResult(common.StatusSuccess, "ok").
		SetContent(common.ContentTypeText, []byte("welcome"))
}

// handleBeta 演示 StatusNotSupported：当前部署未启用该能力。
//
// 与 StatusRouteError 的区别：路由存在、参数也合法，只是这个构建没有实现它。
// 客户端应据此走降级路径，不要重试。
func handleBeta(_ *core.Request, response *core.Response) {
	response.SetResult(common.StatusNotSupported, "beta feature is not enabled in this build")
}

// handleSubscribe 演示订阅确认。
//
// 订阅表由框架维护（kSubscribe 由 core 直接处理）；这里的路由处理器演示
// "业务想在订阅时做额外记录"时该怎么做。
func handleSubscribe(request *core.Request, response *core.Response) {
	fmt.Printf("[pubsub] subscriber=%s topic=%s\n", request.GetAsyncUUID(), request.GetTopic())
	response.SetResult(common.StatusSuccess, "ok")
}

// ============================================================================
// 3. 路由注册
// ============================================================================

func registerRoutes() {
	// 路由是"前缀树 + 处理器"：
	//   /api/demo/echo → 分组 /api → 子分组 /demo → 处理器 /echo
	root := core.GetRequestRouter().GetRoot()

	// /api 下所有路由都带 trace_id 透传。
	api := root.AddSubGroup("/api")
	api.AddFilter(traceIDFilter{})

	// /api/demo 下所有路由都打请求日志。
	demo := api.AddSubGroup("/demo")
	demo.AddFilter(logFilter{})
	demo.AddRouteHandler("/echo", handleEcho)
	demo.AddRouteHandler("/json", handleJSON)
	demo.AddRouteHandler("/slow", handleSlow)
	demo.AddRouteHandler("/async", handleAsync)
	demo.AddRouteHandler("/validate", handleValidate)
	demo.AddRouteHandler("/secure", handleSecure)
	demo.AddRouteHandler("/beta", handleBeta)

	// 发布/订阅的业务路由（框架也会直接处理 kSubscribe/kPublish）。
	topic := root.AddSubGroup("/topic")
	topic.AddRouteHandler("/subscribe", handleSubscribe)
	topic.AddRouteHandler("/publish", handleEcho)

	// 响应路由器：异步响应（ResponseAsync）按路由分发到业务处理器。
	core.GetResponseRouter().GetRoot().
		AddFilter(responseLogFilter{}).
		AddSubGroup("/api").AddRouteHandler("/demo/echo", func(response *core.Response) {
		status, reason := response.GetResult()
		fmt.Printf("[response-handler] route=%s status=%s reason=%s\n",
			response.GetRoute(), common.StatusCodeName(status), reason)
	})
}

// ============================================================================
// 4. 连接回调与主动推送
// ============================================================================

// clientRegistry 记录当前连上的连接，供后台线程主动推送。
//
// SendToClient 只认 ClientId；真实业务里通常维护"会话 → ClientId"的映射。
type clientRegistry struct {
	mu      sync.Mutex
	clients []ipc.ClientId
}

func (r *clientRegistry) add(id ipc.ClientId) {
	r.mu.Lock()
	r.clients = append(r.clients, id)
	r.mu.Unlock()
}

func (r *clientRegistry) remove(id ipc.ClientId) {
	r.mu.Lock()
	for i, existing := range r.clients {
		if existing == id {
			r.clients = append(r.clients[:i], r.clients[i+1:]...)
			break
		}
	}
	r.mu.Unlock()
}

func (r *clientRegistry) snapshot() []ipc.ClientId {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ipc.ClientId(nil), r.clients...)
}

func installConnectionCallbacks(server *ipc.IPCServer, registry *clientRegistry) {
	server.SetConnectedCallback(func(id ipc.ClientId) {
		registry.add(id)
		fmt.Printf("[conn] connected id=%d\n", id)
	})
	server.SetDisconnectedCallback(func(id ipc.ClientId) {
		registry.remove(id)
		// 注意：断开回调在 IPC goroutine 上执行，不要在这里做长时间阻塞操作。
		fmt.Printf("[conn] disconnected id=%d\n", id)
	})
}

// ============================================================================
// 5. 健康检查：存活（liveness）与就绪（readiness）
// ============================================================================
//
// 两者在运维侧含义不同：
//
//	IsRunning()  进程没退出、框架没被关掉 → 存活探针失败时应"重启进程"
//	IsReady()    框架在跑 **且** IPC 服务端确实在监听 → 就绪探针失败时应
//	             "暂时摘掉流量"，不要重启
//
// 典型坑：只暴露一个 "ok" 接口，把"服务端还没起来"也报成健康，结果发布时
// 流量打到还没监听完的实例上。
//
// 判据由 Framework.IsRunning() / IsReady() 提供；这里把它与连接数、
// 待处理存根数、业务队列深度一起打印，方便对照观察。

// printHealth 打印一行健康快照。生产环境里通常由一个 HTTP 端点调用它。
func printHealth(framework *core.Framework) {
	// 连接数经 common 的传输钩子读取（进程内唯一服务端），无需再传实例。
	snapshot := core.CollectMetrics()
	fmt.Printf("[health] liveness=%s readiness=%s connected=%d pending_stubs=%d queue=%d\n",
		upDown(framework.IsRunning()), upDown(framework.IsReady()),
		snapshot.ConnectedClients, snapshot.PendingStubs, snapshot.QueueSize)
}

// upDown 把布尔状态转成探针习惯用的 UP / DOWN。
func upDown(ok bool) string {
	if ok {
		return "UP"
	}
	return "DOWN"
}

// startHealthPrinter 每 5 秒打印一次健康快照。
//
// 真实部署里这一步通常由 HTTP 端点或守护脚本完成（systemd / k8s
// readinessProbe）；示例用定时打印代替，目的是让"有哪些状态可查、怎么判"
// 一眼可见。
func startHealthPrinter(framework *core.Framework) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			printHealth(framework)
		}
	}()
}

// startServerPush 每 2 秒向所有活跃连接推一条消息。
//
// 推送是"服务端主动发"的典型场景（配置变更通知、进度上报等），
// 与请求-响应无关，客户端无需先发请求。
func startServerPush(server *ipc.IPCServer, registry *clientRegistry) {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			for _, id := range registry.snapshot() {
				if r := server.SendToClient(id, []byte("server push")); !r.HasValue() {
					fmt.Printf("[push] failed: %s\n", r.Err)
				}
			}
		}
	}()
}

// ============================================================================
// main
// ============================================================================

func main() {
	addr := flag.String("addr", defaultAddr, "IPC 服务名")
	flag.Parse()

	// ========================================================================
	// 启动 Framework
	// ========================================================================
	framework := core.App()

	// 默认只接受 36 字符 UUID 作为监听名；示例用可读名字，需要显式放开。
	// ServerOptions 传 nil 表示使用默认服务端参数。
	framework.SetOptions(core.FrameworkOptions{AllowNonUUIDName: true})
	framework.SetThreadPoolCount(4)                       // 业务处理器协程数
	framework.SetLogConfig("./server.log", "info", 16, 2) // 16MB × 2 个文件轮转

	if r := framework.Start(*addr); !r.HasValue() {
		fmt.Fprintf(os.Stderr, "start failed: %s\n", r.Err)
		os.Exit(1)
	}

	registerRoutes()

	// ========================================================================
	// 事件处理器（发布/订阅）
	// ========================================================================
	//
	// 按 topic 注册的处理器优先，全局处理器兜底。未注册任何处理器时事件会被
	// 丢弃并记一条 WARN 日志。
	core.SetGlobalEventHandler(func(topic string, content []byte) {
		fmt.Printf("[event:global] topic=%s size=%d\n", topic, len(content))
	})

	// ========================================================================
	// 连接回调与主动推送
	// ========================================================================
	registry := &clientRegistry{}
	installConnectionCallbacks(framework.Server(), registry)
	startServerPush(framework.Server(), registry)
	startHealthPrinter(framework)

	// 启动完成后立刻打印一次，确认 readiness 已经为真。
	printHealth(framework)

	// 版本信息：排障时第一个要回答的问题就是"这个进程跑的是哪个版本"。
	fmt.Printf("tyke %s (protocol v%d)\n", common.Version(), common.ProtocolVersion)
	fmt.Printf("server listening on %q\n", *addr)
	fmt.Println("Ctrl+C to stop")

	// ========================================================================
	// 等待退出，然后按固定顺序关闭
	// ========================================================================
	exampleutil.WaitForStopSignal()

	// Shutdown 依次：取消定时器 → 停时间轮 → 停协程池 → 停服务端 → 关连接池 → 停日志。
	// 返回 false 表示"已经关闭过"或"在框架回调里调用被拒绝"，不是错误。
	if !framework.Shutdown() {
		fmt.Println("framework was already stopped")
	}
	fmt.Println("server stopped")
}
