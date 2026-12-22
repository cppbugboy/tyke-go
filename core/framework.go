// Package core 实现 Tyke 框架内核：生命周期管理、
// IPC 消息路由、请求/响应处理和元数据序列化。
//
// 本文件定义了 Framework 单例，负责引导 IPC 服务器、
// 线程池、时间轮、日志和存根清理任务。
package core

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/component"
	"github.com/cppbugboy/tyke-go/ipc"
)

// Framework 是 Tyke 框架的主入口点，管理生命周期和配置。
//
// 它是进程级单例（通过 App() 访问），且**一个进程只有一个 IPC 服务端**：
// 内部持有的是 `ipc.GetGlobalIPCServer()`，与 C++ 侧 `Framework::Server()`
// 返回 `GetGlobalIpcServer()` 同一模型。需要多个监听地址时绕过 Framework
// 直接管理独立的 `ipc.NewIPCServer()` 实例。
type Framework struct {
	threadPoolCount uint32
	logPath         string
	logLevel        string
	fileSizeMb      uint32
	fileCount       uint32
	ipcServer       *ipc.IPCServer
	cleanupTimerId  component.TimerId
	metricsTimerId  component.TimerId
	options         FrameworkOptions
	// serverOptionsSet 记录用户是否通过 SetOptions 显式设置了 ServerOptions 指针。
	serverOptionsSet bool
	// running 防止重复/并发 Start。
	running atomic.Bool
	// shutdown 防止重复/并发 Shutdown。
	shutdown atomic.Bool
}

// FrameworkOptions 是 Framework 的启动选项，与 C++ 侧 tyke::FrameworkOptions
// 同构。
//
// ServerOptions 用指针而不是值：ipc.ServerOptions 的多个字段以 0 表示"不限制"，
// 若用值类型，`FrameworkOptions{AllowNonUUIDName: true}` 会隐式传入全零配置，
// 把每连接待派发/待写上限全部关掉。nil 明确表示"使用默认值"。
type FrameworkOptions struct {
	// AllowNonUUIDName 允许非 UUID 的监听名
	//
	// 规则与 IpcServer::Start 一致（仅 [A-Za-z0-9_-]、长度 ≤ 64）。
	AllowNonUUIDName bool
	// ServerOptions 透传给内部 IPCServer，须在 Start() 之前设置。
	// nil 表示使用 ipc.DefaultServerOptions()。
	ServerOptions *ipc.ServerOptions
}

// NewDefaultFrameworkOptions 返回显式使用默认服务端参数的启动选项。
//
// 直接用零值 FrameworkOptions{} 等价于本函数（ServerOptions 为 nil 时回落到
// 默认值）；提供本函数是为了让"我要默认值"这一意图可读。
func NewDefaultFrameworkOptions() FrameworkOptions {
	defaults := ipc.DefaultServerOptions()
	return FrameworkOptions{ServerOptions: &defaults}
}

var (
	frameworkInstance *Framework
	frameworkOnce     sync.Once
)

// App 返回单例 Framework 实例，首次调用时创建。
func App() *Framework {
	frameworkOnce.Do(func() {
		frameworkInstance = &Framework{
			threadPoolCount: 0,
			logLevel:        "info",
			fileSizeMb:      1024,
			fileCount:       5,
			ipcServer:       ipc.GetGlobalIPCServer(),
			// 不预设 ServerOptions：nil 表示 Start 时回落到默认值。
			options: FrameworkOptions{},
		}
	})
	return frameworkInstance
}

// SetOptions 设置启动选项，须在 Start() 之前调用。
//
// options.ServerOptions 为 nil 时使用 ipc.DefaultServerOptions()，不会把
// 零值配置透传给 IPC 服务端。
func (f *Framework) SetOptions(options FrameworkOptions) *Framework {
	f.options = options
	f.serverOptionsSet = options.ServerOptions != nil
	return f
}

// GetOptions 返回当前启动选项。
func (f *Framework) GetOptions() FrameworkOptions {
	return f.options
}

// Server 返回 Framework 驱动的 IPC 服务端实例
//
// 与 C++ 侧 Framework::Server() 对齐：上层需要在 Start() 之前调用
// SetOptions 之外的配置（例如连接回调）时直接拿这个实例。
func (f *Framework) Server() *ipc.IPCServer {
	return f.ipcServer
}

// SetThreadPoolCount 设置协程池中工作协程的数量。
// 返回 Framework 以支持链式调用。
func (f *Framework) SetThreadPoolCount(count uint32) *Framework {
	f.threadPoolCount = count
	return f
}

// SetLogConfig 配置日志系统。如果日志实例尚未初始化，
// 则立即初始化它。返回 Framework 以支持链式调用。
func (f *Framework) SetLogConfig(logPath string, logLevel string, fileSizeMb uint32, fileCount uint32) *Framework {
	f.logPath = logPath
	f.logLevel = logLevel
	f.fileSizeMb = fileSizeMb
	f.fileCount = fileCount
	logInstance := GetTykeLogInstance()
	// 框架自身是独立进程/示例的入口，保持"安装为默认 logger"的旧便利；
	// 作为三方库嵌入时由宿主直接调用 InitWithOptions 控制。
	options := LogInitOptions{InstallAsDefault: true, EnableConsole: true, EnableFile: true}
	if result := logInstance.InitWithOptions(logPath, logLevel, fileSizeMb, fileCount, options); !result.HasValue() {
		common.LogError("Tyke framework initialization failed", "log_path", logPath)
	}
	return f
}

// Start 引导框架：验证 UUID、初始化日志、
// 启动协程池和时间轮、注册存根清理任务、
// 并启动 IPC 服务器监听指定的 UUID。
func (f *Framework) Start(listenUuid string) (result common.BoolResult) {
	// 启动守卫：重复/并发 Start 必须在任何副作用发生之前被拒绝。
	if !f.running.CompareAndSwap(false, true) {
		return common.ErrBool("framework already started")
	}
	// 允许 Start→Shutdown→Start：新一轮启动清掉上一轮的关闭标志。
	f.shutdown.Store(false)
	// 任一失败分支都要回滚 running，并回收已经启动的子系统。
	defer func() {
		if result.HasValue() {
			return
		}
		f.running.Store(false)
		if f.cleanupTimerId != component.InvalidTimerId {
			component.GetTimingWheel().CancelTask(f.cleanupTimerId)
			f.cleanupTimerId = component.InvalidTimerId
		}
		if f.metricsTimerId != component.InvalidTimerId {
			component.GetTimingWheel().CancelTask(f.metricsTimerId)
			f.metricsTimerId = component.InvalidTimerId
		}
		component.GetTimingWheel().Stop()
		component.GetCoroutinePoolInstance().Stop(false)
	}()

	// 默认仍要求 UUID显式允许时接受任意合法服务名，
	// 规则与 ipc 层 ValidateServerName 一致。与 C++ 侧
	// FrameworkOptions::allow_non_uuid_name 同构。
	if f.options.AllowNonUUIDName {
		if nameErr, detail := common.ValidateServerName(listenUuid); nameErr != common.ServerNameOK {
			return common.ErrBool("listen name is invalid: " + detail)
		}
	} else if !common.IsValidUUID(listenUuid) {
		return common.ErrBool("uuid is invalid (set FrameworkOptions.AllowNonUUIDName to use a plain service name)")
	}

	// 如果尚未设置，则初始化日志。
	logInstance := GetTykeLogInstance()
	if !logInstance.IsInitialized() {
		logPath := f.logPath
		if logPath == "" {
			logPath = common.GetTempDir() + "/tyke.log"
		}
		options := LogInitOptions{InstallAsDefault: true, EnableConsole: true, EnableFile: true}
		if result := logInstance.InitWithOptions(logPath, f.logLevel, f.fileSizeMb, f.fileCount, options); !result.HasValue() {
			common.LogError("Tyke framework start failed", "log_path", logPath)
			return common.ErrBool("log init failed")
		}
	}

	common.LogInfo("Tyke framework starting", "listen_uuid", listenUuid)

	threadPoolCount := f.threadPoolCount
	if threadPoolCount == 0 {
		threadPoolCount = uint32(runtime.NumCPU())
	}
	if threadPoolCount == 0 {
		threadPoolCount = 4
	}

	// 初始化全局协程池。
	tp := component.GetCoroutinePoolInstance()
	tp.Init(int(threadPoolCount))
	common.LogDebug("Thread pool initialized", "threads", threadPoolCount)

	// 初始化时间轮。
	tw := component.GetTimingWheel()
	tw.Init()
	common.LogDebug("TimingWheel initialized")

	// 定期清理过期的请求存根（周期扫描；不再依赖逐条定时任务）。
	cleanupIntervalMs := uint32(common.DefaultStubTimeoutMs / 4)
	f.cleanupTimerId = tw.AddRepeatedTask(cleanupIntervalMs, cleanupIntervalMs, func() {
		RequestStubCleanupExpiredFuncs()
		RequestStubCleanupExpiredFutures()
	})
	common.LogDebug("Stub cleanup task registered", "interval_ms", cleanupIntervalMs, "timer_id", f.cleanupTimerId)

	// 指标推送：仅在宿主注册了 sink 时才挂后台任务，未注册时零开销。
	if GetMetricsSink() != nil && f.ipcServer != nil {
		// 连接数经 common 的传输钩子读取，这里无需捕获服务端指针。
		f.metricsTimerId = tw.AddRepeatedTask(
			uint32(DefaultMetricsInterval/time.Millisecond),
			uint32(DefaultMetricsInterval/time.Millisecond),
			func() { EmitMetrics() })
		common.LogDebug("Metrics push task registered", "interval", DefaultMetricsInterval, "timer_id", f.metricsTimerId)
	} else {
		f.metricsTimerId = component.InvalidTimerId
	}

	if f.ipcServer == nil {
		common.LogError("IPC server is not initialized")
		return common.ErrBool("ipc server is not initialized")
	}

	// 连接断开时按归属者回收该连接名下的存根条目。
	//
	// ClientId 与 StubOwner 都是 uint64 的底层类型，可直接转换；
	// request_stub 属于 core 层，反过来 import ipc 会形成循环依赖。
	f.ipcServer.SetDisconnectedCallback(func(clientId ipc.ClientId) {
		deleted := RequestStubDeleteByOwner(StubOwner(clientId))
		unsubscribed := GetGlobalPubSub().UnsubscribeAll(SubscriberOwner(clientId))
		if deleted > 0 || unsubscribed > 0 {
			common.LogInfo("Client disconnected, cleaned up",
				"client_id", clientId, "stub_entries", deleted, "subscriptions", unsubscribed)
		}
	})

	// 背压回复：队列超限时由 ipc 层把原始消息交回来，这里回一条
	// StatusOverloaded，让对端知道"过载可重试"而非"服务端故障"。
	server := f.ipcServer
	server.SetOverloadCallback(func(clientId ipc.ClientId, rawMsg []byte) {
		ReplyOverloaded(clientId, rawMsg, func(id ipc.ClientId, bytes []byte) bool {
			return server.SendToClient(id, bytes).HasValue()
		})
	})

	// 透传 ServerOptions：用户显式给了指针才覆盖，避免抹掉直接配置
	// Server() 的值；nil 表示使用默认值，不回落到零值配置。
	if f.serverOptionsSet && f.options.ServerOptions != nil {
		f.ipcServer.SetOptions(*f.options.ServerOptions)
	} else {
		f.ipcServer.SetOptions(ipc.DefaultServerOptions())
	}

	// 启动 IPC 服务器。回调函数将 IPC 发送回调适配为 DataCallback 使用。
	startResult := f.ipcServer.Start(listenUuid, func(clientId ipc.ClientId, data []byte, sendCb ipc.ServerSendDataCallback) *uint32 {
		handler := func(cid ipc.ClientId, d []byte) bool {
			return sendCb(cid, d)
		}
		return DataCallback(clientId, data, handler)
	})
	if !startResult.HasValue() {
		common.LogError("IPC server start failed", "error", startResult.Err)
		return common.ErrBool("ipc server start failed: " + startResult.Err)
	}

	common.LogInfo("Tyke framework started successfully")
	return common.OkBool(true)
}

// IsRunning 报告存活状态：Start 成功且尚未 Shutdown。
//
// 对应健康检查里的 **liveness**：进程没退出、框架没被关掉。它不保证 IPC
// 服务端一定可以接受连接（见 IsReady）。
func (f *Framework) IsRunning() bool {
	return f.running.Load() && !f.shutdown.Load()
}

// IsReady 报告就绪状态：框架运行中且 IPC 服务端确实在监听。
//
// 对应健康检查里的 **readiness**：此时可以对端发起请求。false 的典型原因：
// 尚未 Start、已 Shutdown、Start 失败后回滚、或服务端被外部直接 Stop。
//
// 注意这是进程内自检，不发起真实请求。要确认端到端可用，请从客户端真发
// 一条请求（例如 ping 一条固定路由）。
func (f *Framework) IsReady() bool {
	return f.IsRunning() && f.ipcServer != nil && f.ipcServer.IsListening()
}

// SetModuleName 设置全局模块名称，作为出站请求中的默认模块名称使用。
func SetModuleName(moduleName string) {
	common.SetModuleName(moduleName)
}

// GetRequestRouter 返回全局请求路由器。
func (f *Framework) GetRequestRouter() *RouterBase[RequestFilter, RequestHandlerFunc] {
	return GetRequestRouter()
}

// GetResponseRouter 返回全局响应路由器。
func (f *Framework) GetResponseRouter() *RouterBase[ResponseFilter, ResponseHandlerFunc] {
	return GetResponseRouter()
}

// Shutdown 优雅地停止框架。
//
// 关闭顺序与 C++ 侧 Framework::Shutdown 严格一致，且**不可随意调整**：
// 取消清理定时器 → 时间轮 → 协程池（等在途任务跑完）→ IPC 服务端 → 日志。
//
// 返回 true 表示本次完成关闭；false 表示空操作——已关闭过（幂等），
// 或在框架工作协程的回调里调用被拒绝（同步关闭会 join 自身，导致死锁）。
func (f *Framework) Shutdown() bool {
	// 幂等守卫：重复关闭会二次停时间轮/协程池/连接池工厂/日志。
	if f.shutdown.CompareAndSwap(false, true) == false {
		return false
	}

	// 在池任务回调里同步关闭会 join 当前 goroutine 所在的池 → 自我死锁。
	// 拒绝并回滚标志，让调用方能在回调之外重试。
	if component.IsInsideTaskCallback() {
		f.shutdown.Store(false)
		common.LogError("Framework.Shutdown called from a framework task callback; " +
			"refusing to deadlock. Call Shutdown() outside the callback.")
		return false
	}

	common.LogInfo("Tyke framework shutting down")

	if f.cleanupTimerId != component.InvalidTimerId {
		component.GetTimingWheel().CancelTask(f.cleanupTimerId)
		f.cleanupTimerId = component.InvalidTimerId
	}

	if f.metricsTimerId != component.InvalidTimerId {
		component.GetTimingWheel().CancelTask(f.metricsTimerId)
		f.metricsTimerId = component.InvalidTimerId
	}

	component.GetTimingWheel().Stop()
	// 显式传 true：优雅停机要等在途任务跑完，否则正在处理的消息会被丢弃。
	component.GetCoroutinePoolInstance().Stop(true)

	if f.ipcServer != nil {
		f.ipcServer.Stop()
	}

	// 异步发送（SendAsync / SendBatch）按目标服务名创建连接池，池里带清理
	// goroutine 与可能存活的空闲连接。不在这里关掉，它们会一直活到进程退出。
	ipc.GetConnectionPoolFactory().Shutdown()

	GetTykeLogInstance().Stop()
	f.running.Store(false)
	return true
}
