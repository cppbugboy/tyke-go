# Tyke Go — 本地进程间通信（IPC）框架

Tyke 是一个基于 **Go 1.24** 的本地 IPC 框架，使用 **Windows 命名管道（go-winio）/ Linux Unix 域套接字** 实现进程间通信，提供请求-响应（同步/异步）、回调、Future 以及发布/订阅等多种通信模式。本目录为 **Go 实现**；同名 C++ 实现见 `tyke-cpp-master/`，双端共享同一套二进制协议，可跨语言互操作。

---

## 1. 项目简介

- **定位**：本地（同机）多进程微服务之间的高速通信中间件。
- **协议**：`[28B 协议头][JSON 元数据][二进制内容]`，小端序，帧头 `[4B 总长][1B 类型][载荷]`；大消息自动分片（64KB 块，1MB 上限），支持批量帧（单次投递多条子消息）。
- **并发模型**：协程池（High/Medium/Low 优先级）、分层时间轮、对象池（`component/object_pool.go`，供可复用场景）、`sync.Mutex/RWMutex/atomic`。
- **架构特性**：泛型路由器 + 过滤器链、请求存根（异步回调/Future 超时清理）、发布/订阅表、上下文体系。
- **R2/R3/G14 重构说明**：请求/响应对象**不再使用对象池**（直接构造，GC 管理）；请求处理超时回调改用**标准库 `context.WithTimeout`**；全仓库已合并为**单一 Go module**（`module tyke-go`）。

---

## 2. 目录结构

```
tyke-go-master/
├── go.mod / go.sum            # 单一 module: tyke-go（go 1.24）
├── common/                    # 共享类型：协议常量、Status/MessageType、Result[T]、UUID/时间戳、slog 日志
├── component/                 # 可复用组件：协程池、时间轮、对象池、单例、Context（兼容层）
├── core/                      # 框架内核：Framework、路由/分发、请求/响应、stub、pubsub、协议编解码
├── ipc/                       # 传输层：IPC 客户端/服务端、连接池、帧解析/分片/批量，_win/_linux 平台实现
├── cmd/
│   └── crosslang_test/        # 跨语言（Go↔C++）集成测试可执行程序
├── examples/
│   ├── client/  server/       # 四种请求模式演示
│   └── controllers/           # 示例路由控制器（init() 副作用注册）
└── build.py                   # 构建/测试/静态检查的 Python 包装脚本（可选）
```

---

## 3. 核心模块 / 包

| 包 | 目录 | 说明 |
|---|---|---|
| **common** | `common/` | 协议常量（`ProtocolHeaderSize=28`、`ProtocolMagic`、`MessageType` 0-12）、`StatusCode`、`ContentType` 双向映射、`Result[T]`/`BoolResult`（兼容层）、`GenerateUUID`/`GenerateTimestamp`/`IsValidUUID`、`slog` 便捷日志（`LogDebug/Info/Warn/Error`） |
| **component** | `component/` | `CoroutinePool`（三优先级 + 自动扩缩容 + panic 恢复）、`TimingWheel`（分层时间轮）、`ObjectPool[T]`（泛型对象池）、`Singleton[T]`、Context 体系（`CancelContext`/`TimerContext`/`ValueContext`，兼容壳） |
| **core** | `core/` | `Framework`（生命周期单例）、泛型 `RouterBase[T]` + `RouterGroup` + 过滤器接口、`Dispatcher`（请求/响应分发）、`RequestStub*`（回调/Future 存根与超时清理）、`PubSub`、`DataProc`（编解码）、`Request`/`Response`/`ResponseFuture` |
| **ipc** | `ipc/` | `IPCConnection`/`IPCClientSend*`、`IPCServer`、`ConnectionPool`、`FrameParser`（`ExtractFrame`/分片重组/批量解析）、平台实现 `ipc_platform_win.go`（命名管道）/`ipc_platform_linux.go` |

**关键类型 / 函数速览**

- `core.App()`：框架单例。`SetThreadPoolCount` → `SetLogConfig` → `Start(uuid)` → `Shutdown()`。
- `core.NewRequest()` / `core.NewResponse()`：直接构造请求/响应对象（R2 后无 `Acquire/Release`）。
- `(*Request).Send`（同步）、`SendAsync`（即发即弃）、`SendAsyncWithFunc`（回调）、`SendAsyncWithFuture` → `ResponseFuture`（`GetResponse`/`GetResponseWithTimeout`）；`Subscribe`/`Unsubscribe`/`PublishContent`。
- `core.GetRequestRouter()` / `core.GetResponseRouter()`：泛型路由（`routeTable map[string]*RouteEntry`，`GetRouteEntry` 返回真指针，R7）。
- `core.DataCallback`：IPC 数据回调入口，按消息类型分发；解码失败按 `dataSize` 区分"等待更多数据"与"无效数据丢弃"（X3 语义）。
- `ipc.ExtractFrame`：坏帧头只丢弃 4 字节、保留后续数据（X2 语义，与 C++ 严格一致）。

---

## 4. 编译构建

**依赖**

- Go ≥ 1.24
- 第三方：`github.com/Microsoft/go-winio`（Windows 命名管道）、`gopkg.in/natefinch/lumberjack.v2`（日志轮转）、`golang.org/x/sys`（间接）

**构建与测试**

```bash
cd tyke-go-master
go build ./...                 # 编译库、cmd、examples
go test ./...                  # 全量测试（component / core / ipc）
go vet ./...                   # 静态检查
gofmt -l .                     # 格式检查（应无输出）
```

**可选构建脚本**

```bash
python build.py --release      # Release 构建
python build.py --test         # 构建并跑测试
python build.py --lint         # golangci-lint（需自行安装）
```

---

## 5. 运行方法

1. **启动服务端**

   ```bash
   go run ./examples/server
   # 监听 UUID: 1879b1d8-8ab0-4542-8421-8d845eca6587，Ctrl+C 优雅关闭
   ```

2. **运行客户端**（演示同步 / 即发即弃 / 回调 / Future）

   ```bash
   go run ./examples/client
   ```

3. **跨语言互操作测试**（与 C++ 端 `tyke-cpp-master` 配合）

   ```bash
   # 终端 A：C++ 服务端 或 Go 服务端
   # 终端 B：Go 批量/大消息客户端
   go run ./cmd/crosslang_test/go_batch_client
   go run ./cmd/crosslang_test/go_large_client
   ```

---

## 6. 依赖项说明

- **运行时依赖**：仅操作系统 IPC 原语；Go 侧依赖 go-winio（Windows）/ `net`（Linux）。
- **第三方库**：`go-winio`、`lumberjack`、`golang.org/x/sys`（见 `go.mod`）。
- **跨语言**：协议层与 C++ 实现（`tyke-cpp-master/`）严格一致（28B 头、魔数、消息类型、分片/批量帧、溢出防护全部同步），可 Go ↔ C++ 直接互操作。
- **兼容层**：`common.Result[T]` 保留以维持跨语言 API 一致（与 C++ `nonstd::expected` 对齐）；新代码推荐 `(value, error)` 双返回。

---

## 7. 使用示例

```go
package main

import (
	"tyke-go/core"
)

func main() {
	f := core.App()
	f.SetThreadPoolCount(4)
	f.SetLogConfig("./app.log", "debug", 1024, 5)

	if r := f.Start("1879b1d8-8ab0-4542-8421-8d845eca6587"); !r.HasValue() {
		panic(r.Err)
	}
	defer f.Shutdown()

	// 注册请求路由
	root := core.GetRequestRouter().GetRoot()
	root.AddSubGroup("/api/user").AddRouteHandler("/login", func(req *core.Request, resp *core.Response) {
		resp.SetResult(int(common.StatusSuccess), "OK").
			SetContent(common.ContentTypeJson, []byte(`{"ok":true}`))
	})

	// 客户端：同步发送
	req := core.NewRequest()
	req.SetModule("user_service").SetRoute("/api/user/login")
	resp := core.NewResponse()
	if r := req.Send("1879b1d8-8ab0-4542-8421-8d845eca6587", resp); !r.HasValue() {
		panic(r.Err)
	}
	// resp 已填充服务端响应
}
```

---

## 8. 注意事项

- **协议安全**：IPC 传输为**明文**（自 2026-06 起不再加密），不得跨安全边界暴露；示例登录接口使用硬编码凭据，仅演示用。
- **对象生命周期**：R2 后请求/响应对象由 **GC 管理**——`NewRequest()`/`NewResponse()` 用完即弃，不要手动"归还"（无 `Release*` API）。`ResponseFuture` 消费的响应同样由 GC 回收。
- **超时回调**：`RequestHandler`/`RequestHandlerAsync` 用 `context.WithTimeout` + goroutine 监听 `ctx.Done()`；业务已发送响应时 `IsSent()` 为 true，超时回调的 `Send()` 会被 `isSend` CAS 安全跳过。
- **连接并发**：单个 `IPCConnection` 非线程安全；服务端每客户端一个读 goroutine（1MB 读缓冲），大量慢速客户端时注意内存占用。
- **坏帧恢复**：`ExtractFrame` 对损坏帧头只丢弃 4 字节、保留后续数据（X2，与 C++ 一致）；`decode` 对元数据解析失败返回 `dataSize>0` 表示丢弃整帧（X3）。
