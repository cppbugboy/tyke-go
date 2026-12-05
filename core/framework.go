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

	"tyke-go/common"
	"tyke-go/component"
	"tyke-go/ipc"
)

// Framework 是 Tyke 框架的主入口点，管理生命周期和配置。
// 它是一个单例，通过 App() 访问。
type Framework struct {
	threadPoolCount uint32
	logPath         string
	logLevel        string
	fileSizeMb      uint32
	fileCount       uint32
	ipcServer       *ipc.IPCServer
	cleanupTimerId  component.TimerId
	options         FrameworkOptions
	// serverOptionsSet 记录用户是否通过 SetOptions 显式给了 ServerOptions。
	serverOptionsSet bool
	// running 防止重复/并发 Start。
	running atomic.Bool
}

// FrameworkOptions 是 Framework 的启动选项，与 C++ 侧 tyke::FrameworkOptions
// 同构
type FrameworkOptions struct {
	// AllowNonUUIDName 允许非 UUID 的监听名
	//
	// 规则与 IpcServer::Start 一致（仅 [A-Za-z0-9_-]、长度 ≤ 64）。
	AllowNonUUIDName bool
	// ServerOptions 透传给内部 IPCServer，须在 Start() 之前设置
	ServerOptions ipc.ServerOptions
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
			ipcServer:       ipc.NewIPCServer(),
			options: FrameworkOptions{
				ServerOptions: ipc.DefaultServerOptions(),
			},
		}
	})
	return frameworkInstance
}

// SetOptions 设置启动选项，须在 Start() 之前调用。
func (f *Framework) SetOptions(options FrameworkOptions) *Framework {
	f.options = options
	f.serverOptionsSet = true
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

	// 透传 ServerOptions仅当用户显式调用过
	// Framework.SetOptions 时才覆盖，避免抹掉直接配置 Server() 的值。
	if f.serverOptionsSet {
		f.ipcServer.SetOptions(f.options.ServerOptions)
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

// SetModuleName 设置全局模块名称，作为出站请求中的默认模块名称使用。
func SetModuleName(moduleName string) {
	common.ModuleName = moduleName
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
func (f *Framework) Shutdown() {
	common.LogInfo("Tyke framework shutting down")

	if f.cleanupTimerId != component.InvalidTimerId {
		component.GetTimingWheel().CancelTask(f.cleanupTimerId)
		f.cleanupTimerId = component.InvalidTimerId
	}

	component.GetTimingWheel().Stop()
	// 显式传 true：优雅停机要等在途任务跑完，否则正在处理的消息会被丢弃。
	component.GetCoroutinePoolInstance().Stop(true)

	if f.ipcServer != nil {
		f.ipcServer.Stop()
	}

	GetTykeLogInstance().Stop()
	f.running.Store(false)
}
