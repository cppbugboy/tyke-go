# Tyke Go — 本地进程间通信（IPC）框架

Tyke 是一个 **Go 1.24** 的本地 IPC 框架：Windows 走**命名管道**（go-winio + 自写的多实例监听器），
Linux 走 **Unix 域抽象套接字**。提供同步请求-响应、即发即弃、回调、Future 四种发送模式，
以及发布/订阅、请求存根、泛型路由 + 过滤器链、连接池。

本目录是 **Go 实现**；同一套二进制协议另有一份独立的 **C++ 实现**（[`../tyke-cpp/`](../tyke-cpp/)），两端可跨语言互通。

| | 本仓库（Go） | C++ 实现 |
|---|---|---|
| 依赖 | 标准库 + `go-winio` + `lumberjack` | 系统 IPC 原语 + 3 个 header-only 库 |
| 并发模型 | 协程池 + 分层时间轮 | 优先级线程池 + 多级时间轮 |
| 对象生命周期 | GC（无对象池） | 对象池 RAII |

---

## 1. 项目简介

- **定位**：同一台机器上多进程微服务之间的高速通信中间件。
- **协议**：`[28B 协议头][JSON 元数据][二进制内容]`，小端序；传输帧为 `[4B 总长][1B 类型][载荷]`。
  超过 64 KB 的消息自动分片（每片 64 KB），另支持批量帧（单帧最多 1024 条子消息）。
  完整定义见 [`PROTOCOL.md`](PROTOCOL.md)，**协议是唯一权威**，两套实现都以此为准。
- **四个长度上限（互不相同，别混用）**：元数据段 256 KB、内容段 1 MB、单帧载荷 1 MB、
  分片重组后的整条逻辑消息 1 MB。与 C++ 实现完全一致，详见 `PROTOCOL.md` §8。
- **并发模型**：三优先级协程池（自动扩缩容 + panic 恢复）、分层时间轮、`sync`/`atomic`。
- **架构特性**：泛型路由器 + 过滤器链（洋葱模型）、请求存根（回调 / Future 超时清理）、
  发布/订阅表、请求级 `context.WithTimeout`、**读循环结束原因显式化**（`ReadLoopResult`）。
- **与 C++ 的刻意差异**：请求/响应对象**不走对象池**（直接构造，GC 管理）；超时用标准库
  `context` 而不是自造 Context 体系；读循环与连接管理在两平台之间共用同一份实现。

---

## 2. 快速开始（5 分钟）

```bash
# 1. 构建并跑测试
go build ./...
go test ./...

# 2. 起服务端（终端 A，Ctrl+C 优雅关闭）
go run ./examples/server

# 3. 跑客户端（终端 B）：演示四种发送模式
go run ./examples/client
```

最小可运行片段（已随编译验证）：

```go
package main

import (
	"tyke-go/common"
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

	// 服务端：注册路由
	core.GetRequestRouter().GetRoot().
		AddSubGroup("/api/user").
		AddRouteHandler("/login", func(req *core.Request, resp *core.Response) {
			resp.SetResult(int(common.StatusSuccess), "OK").
				SetContent(common.ContentTypeJson, []byte(`{"ok":true}`))
		})

	// 客户端：同步发送（阻塞到收到响应或超时）
	req := core.NewRequest()
	req.SetModule("user_service").SetRoute("/api/user/login")
	resp := core.NewResponse()
	if r := req.Send("1879b1d8-8ab0-4542-8421-8d845eca6587", resp); !r.HasValue() {
		panic(r.Err)
	}
}
```

> 结果类型是 `common.Result[T]`（不是 `error`）：用 `r.HasValue()` 判成功，`r.Err` 取原因。
> 这是为了与 C++ 侧的 `nonstd::expected` 保持形状一致。

---

## 3. 目录结构

```
tyke-go/
├── go.mod / go.sum            # 单一 module：tyke-go（go 1.24）
├── PROTOCOL.md                # 线协议唯一权威定义
├── common/                    # 协议常量、StatusCode/MessageType、Result[T]、UUID/时间戳、slog 日志
├── component/                 # 协程池、时间轮、对象池、单例
├── core/                      # Framework、路由/分发、Request/Response、stub、pubsub、编解码
├── ipc/                       # 传输层：客户端/服务端、连接池、帧解析，_win/_linux 平台实现
├── cmd/crosslang_test/        # 6 个跨语言对拍程序（配 tyke-cpp 使用）
├── examples/
│   ├── client/  server/       # 四种请求模式演示
│   └── controllers/           # 示例控制器（init() 副作用注册路由）
└── build.py                   # 构建/测试/静态检查的 Python 包装脚本（可选）
```

`ipc/` 的职责划分：

| 文件 | 内容 |
|---|---|
| `ipc_platform_common.go` | 服务端全部逻辑（连接管理、帧处理、背压、写队列）+ `ServerOptions` + `perConnDispatcher` |
| `ipc_client_common.go` | 客户端读循环（半帧保留、分片重组、结束原因），**两平台共用** |
| `ipc_platform_win.go` | 命名管道 listener / accept / Stop / 对端 pid |
| `ipc_platform_linux.go` | Unix 域套接字 listener / accept / Stop / `SO_PEERCRED` |
| `ipc_frame.go` | 帧、分片、批量帧的编解码 |

> 读循环与服务端逻辑在各平台文件中只保留一份共享实现；平台文件仅承载
> listener / accept / Stop / 对端身份等平台相关部分。

---

## 4. 核心模块

| 包 | 目录 | 主要内容 |
|---|---|---|
| **common** | `common/` | 协议常量（`ProtocolHeaderSize=28`、魔数、消息类型 0–12）、`StatusCode`（0–17）+ `IsRetryableStatus`、`ContentType` 双向映射、`Result[T]`/`BoolResult`、UUID / 时间戳 / 服务名校验、`slog` 便捷日志 |
| **component** | `component/` | `CoroutinePool`（三优先级 + 自动扩缩容 + panic 恢复）、`TimingWheel`（分层时间轮）、`ObjectPool[T]`（泛型对象池，核心路径已改用 GC 直构造）、`Singleton[T]` |
| **core** | `core/` | `Framework`（生命周期单例）、泛型 `RouterBase[T]` + `RouterGroup` + 过滤器接口、`Dispatcher`、`RequestStub*`（回调 / Future 与超时清理）、`PubSub`、`DataProc`（编解码）、`Request`/`Response`/`ResponseFuture` |
| **ipc** | `ipc/` | `IPCConnection` / `IPCClientSend*`、`IPCServer`、`ConnectionPool`、`ExtractFrame` / 分片 / 批量解析、`ReadLoopResult` |

**关键类型**

- `core.App()`：框架单例。`SetThreadPoolCount` → `SetLogConfig` → `Start(name)` → `Shutdown()`。
  关闭顺序与 C++ 一致：**定时器 → 时间轮 → 协程池 → IPC 服务端 → 日志**（顺序不可调，见 §10）。
- `core.NewRequest()` / `core.NewResponse()`：直接构造，用完即弃，没有 `Acquire/Release`。
- `(*Request).Send`（同步）、`SendAsync`（即发即弃）、`SendAsyncWithFunc`（回调）、
  `SendAsyncWithFuture` → `ResponseFuture`（`GetResponse` / `GetResponseWithTimeout`）；
  发布/订阅用 `Subscribe` / `Unsubscribe` / `PublishContent`。
- `core.GetRequestRouter()` / `core.GetResponseRouter()`：泛型路由，`GetRouteEntry` 返回表内真指针；
  `AddSubGroup` 同名复用同一个分组（与 C++ 行为一致）。
- `ipc.ReadLoopResult`：`ReadLoop` 的返回值，用 `Status()` / `IsPeerClosed()` / `IsClosedByLocal()`
  区分五种结束原因；`Err` / `Error()` 提供失败描述。
- `core.DataCallback`：IPC 数据回调入口，按消息类型分发；解码失败用 `dataSize` 区分
  "等待更多数据"与"无效数据丢弃"。
- `ipc.ExtractFrame`：坏帧头只丢 4 字节、保留后续数据（与 C++ 严格一致）。
- `core.FrameworkOptions` / `Framework.Server()`：`AllowNonUUIDName`（可读服务名）、
  `ServerOptions` 透传，以及拿到内部 `*ipc.IPCServer` 做连接回调注册。

---

## 5. 编译构建

### 5.1 依赖

- **Go ≥ 1.24**
- **第三方**：`github.com/Microsoft/go-winio`（Windows 命名管道）、`gopkg.in/natefinch/lumberjack.v2`（日志轮转）、
  `golang.org/x/sys`（`ipc_platform_win_pipe.go` 直接 import）

### 5.2 构建与测试

```bash
go build ./...                                # 编译库、cmd、examples
go test ./...                                 # 全量测试（common/component/core/ipc）
go test ./... -race -count=1                  # 竞态检测（需要 C 工具链，见下）
go test ./ipc/ -bench . -benchtime=200x       # IPC 基准（时间制会跑很久）
go vet ./...                                  # 静态检查
gofmt -l .                                    # 格式检查（应无输出）
```

> **`-race` 需要 cgo**：Windows 上需要 gcc/clang（例如 MSYS2 的 UCRT64 工具链，把
> `<msys2>\ucrt64\bin` 加进 PATH 即可），Linux 上需要 gcc。没有 C 工具链时会报
> `cgo: C compiler "gcc" not found`。

### 5.3 可选构建脚本

```bash
python build.py --release      # Release 构建（实际执行 go build ./...）
python build.py --test         # 构建并跑测试
python build.py --cover        # 带覆盖率
python build.py --bench        # 基准
python build.py --lint         # golangci-lint（需自行安装）
```

> 脚本只做 `go build ./...` / `go test ./...`，**不产出二进制**；需要可执行文件请用 `go build -o`。

---

## 6. 运行与测试

### 6.1 示例

```bash
go run ./examples/server    # 监听 UUID 1879b1d8-8ab0-4542-8421-8d845eca6587
go run ./examples/client    # 演示同步 / 即发即弃 / 回调 / Future
```

### 6.2 测试

| 包 | 测试重点 |
|---|---|
| `common` | UUID 形状与唯一性、时间戳格式、临时目录、服务名校验 |
| `component` | 协程池扩缩容/停机排空、时间轮、对象池 |
| `core` | 编解码三态、协议版本协商、协议头偏移契约、路由并发注册、stub 超时与 panic 收敛、pubsub、日志隔离 |
| `ipc` | 端到端回显、分片与批量、服务端选项/回调/背压、连接池、**跨语言一致性回归**（`consistency_test.go`） |

`ipc/consistency_test.go` 是本轮新增的重点：半帧跨读超时保留、连接级关闭不丢已收消息、
分片 `total_size` 中途变化必须拒绝、连接池 `IdleTimeoutMs=0` 不回收、`ReadLoopResult` 五态、
空逻辑消息交付、坏帧头后同一次读内恢复。

### 6.3 全量测试（含 C++ 侧与跨语言）

```bash
python3 ../tyke-cpp/tests/run_all.py                  # 全部 12 项
python3 ../tyke-cpp/tests/run_all.py --only go        # 只跑 Go 单测 + -race
python3 ../tyke-cpp/tests/run_all.py --only cross     # 只跑跨语言
```

### 6.4 跨语言对拍（手工）

`cmd/crosslang_test/` 下有 6 个程序，与 `../tyke-cpp/examples/crosslang_test.cpp` 的 4 个模式配对：

| Go 程序 | 对端 |
|---|---|
| `go_large_echo_server` / `go_large_client` | C++ `cpp-client` / `cpp-echo-server` |
| `go_batch_echo_server` / `go_batch_client` | C++ `cpp-batch-client` / `cpp-batch-server` |
| `go_pingpong_client`（1000 条保序） | C++ `cpp-echo-server` |
| `go_stress_client`（并发压测） | C++ `cpp-echo-server` |

```bash
# 终端 A：C++ 服务端
../tyke-cpp/build/examples/tyke_crosslang_test cpp-echo-server echo_tyke
# 终端 B：Go 客户端
go run ./cmd/crosslang_test/go_large_client echo_tyke
```

---

## 7. 服务端可调参数

三层入口，从粗到细：

```go
// 1) 通过 Framework 透传（推荐）
f := core.App().SetOptions(core.FrameworkOptions{
    AllowNonUUIDName: true,                       // 允许可读服务名
    ServerOptions:    ipc.DefaultServerOptions(), // 在下面这个结构上改
})

// 2) 直接配置 IPCServer
srv := ipc.NewIPCServer()
opts := ipc.DefaultServerOptions()
opts.MaxConnections = 256
srv.SetOptions(opts)

// 3) 不经过 Framework、自己起服务端（同一进程可监听多个地址）
```

| 字段 | 默认 | 说明 | 平台 |
|---|---|---|---|
| `MaxConnections` | `1024` | 最大并发连接数，0 = 不限制；在 accept 处判定 | 两平台 |
| `MaxPendingPerClient` | `4096` | 每连接待派发**条数**上限，超限关闭该连接 | 两平台 |
| `MaxPendingBytesPerClient` | `64 MB` | 每连接待派发**字节**上限 | 两平台 |
| `MaxPendingWriteBytesPerClient` | `4 MB` | 每连接**待写**字节上限，对端不读时超限关闭 | 两平台 |
| `ReadChunkSize` | `64 KB` | 单次读缓冲大小 | 两平台 |
| `IdleTimeoutMs` | `0`（不踢线） | 连接静默多久视为无效 | 两平台 |
| `ServerWriteTimeoutMs` | `10 s` | 服务端写单个客户端的超时 | 两平台 |
| `ListenBacklog` | `128` | 命名管道的并发 Accept 槽位数 | 仅 Windows；Linux 由内核 `listen()` backlog 承担 |

> **`MaxConnections = 0` 在 Go 与 C++ 都表示"不限制"**（不是"一个都不建"）。
> `SetOptions` 对这类"0 有语义"的字段不做归一化，只有读块大小与写超时会把 0 补成默认值。
>
> **`ListenBacklog` 为什么存在**：命名管道没有内核 backlog，go-winio 的 listener 任一时刻
> 只维护 1 个可连接实例。tyke 维持 `ListenBacklog` 个并发 Accept 槽位，达到与 C++
> `listen_backlog` 相同的效果；默认 128 槽位。

连接池（`ipc.ConnectionPool`）的配置项独立：

| 字段 | 默认 | 说明 |
|---|---|---|
| `MaxConnections` | `4` | 池内连接上限（含 idle），0 = 不限制 |
| `MinIdleConnections` | `1` | 回收时保留的最小空闲数（不主动预热） |
| `IdleTimeoutMs` | `30000` | 空闲回收阈值；**0 = 不回收且不起清理 goroutine**（与 C++ 一致） |
| `ConnectTimeoutMs` / `RwTimeoutMs` / `AcquireTimeoutMs` | `5000` / `5000` / `3000` | 建连 / 读写 / 取连接超时 |

---

## 8. 依赖与跨语言

- **运行期依赖**：Windows 上 `go-winio`（命名管道的薄封装），Linux 上只用标准库 `net`。
- **协议版本**：`ProtocolHeader.Reserved[0]` 承载版本号（`common.ProtocolVersion = 1`），必须
  **严格等于**当前版本；其它值（包括未版本化的 `0`）由服务端主动回 `StatusVersionMismatch(14)`，
  而不是静默丢帧让对端超时。这条策略与 C++ 侧逐字节一致。
- **跨语言**：协议层与 C++ 实现逐字节兼容（28B 头、魔数、消息类型、分片/批量帧、严格的分片连续性
  校验全部同步）。但元数据 JSON 的**键序**两端不同（C++ 按字母序、Go 按声明序），语义等价——
  **不要用整条消息的哈希做跨语言一致性校验**，要解析后逐字段比。
- **兼容层**：`common.Result[T]` 保留以维持与 C++ `nonstd::expected` 的形状一致；
  新代码若不需要跨语言对称，可用 Go 惯用的 `(value, error)`。

---

## 9. 四种发送模式

```go
// 1. 同步：阻塞到收到响应或超时
resp := core.NewResponse()
req.Send(serverUUID, resp, 5000)

// 2. 即发即弃：不等待响应
req.SendAsync(serverUUID)

// 3. 回调：响应到达时调用
req.SendAsyncWithFunc(serverUUID, func(r *core.Response) {
    // r.GetResult(); r.GetContent()
})

// 4. Future：自己决定何时等
future, err := req.SendAsyncWithFuture(serverUUID)
if err == nil {
    resp := future.GetResponse()                      // 默认 30s
    // 或 resp, err := future.GetResponseWithTimeout(2000)
}
```

发布/订阅：

```go
// 订阅：服务端会往下述 listener UUID 推送事件（同步等待 ACK）
if r := req.Subscribe(serverUUID, myListenerUUID, "topic/orders", 5000); !r.HasValue() {
    log.Printf("subscribe failed: %s", r.Err)
}

// 发布：即发即弃，服务端广播给该 topic 的所有订阅者
req.PublishContent(serverUUID, "topic/orders", common.ContentTypeJson, payload, 5000)

// 取消订阅
req.Unsubscribe(serverUUID, myListenerUUID, "topic/orders", 5000)
```

事件的投递地址是订阅时声明的 `listenerUUID`，不是订阅用的那条连接——所以订阅方需要在
`listenerUUID` 上起一个服务端并注册响应路由。

---

## 10. 注意事项

- **传输是明文**（自 2026-06 起不再加密，也没有对端身份校验）。信任边界是"同机的所有进程"，
  **不得跨安全域暴露**；敏感数据请在业务层做端到端加密。需要按进程做策略时，服务端可用
  `SetCredentialsCallback` 拿到对端 pid/uid/gid（Linux `SO_PEERCRED`、Windows `GetNamedPipeClientProcessId`）。
- **对象生命周期**：请求/响应由 **GC 管理**——`NewRequest()` / `NewResponse()` 用完即弃，
  不要手动"归还"（没有 `Release*` API）。
- **超时回调**：`RequestHandler` / `RequestHandlerAsync` 用 `context.WithTimeout` + goroutine 监听
  `ctx.Done()`；业务已发送响应时 `IsSent()` 为 true，超时回调的 `Send()` 会被 `isSend` CAS 安全跳过。
- **连接并发**：单个 `IPCConnection` 非线程安全；`ReadLoop` 内部有并发读守卫，误用会返回
  `ReadLoopError` 而不是静默错乱。服务端每客户端一个读 goroutine，读缓冲默认 64 KB。
- **关闭顺序不可调**：`Shutdown()` 固定为 定时器 → 时间轮 → 协程池 → IPC 服务端 → 日志。
  先把协程池优雅排空、再停服务端，才能保证在途回调不会访问已停止的服务端。
- **服务端事件**：`SetConnectedCallback` / `SetDisconnectedCallback` / `SetCredentialsCallback`
  分别提供"连接建立""连接断开（含主动 Stop）""对端身份"三类事件，与 C++ 侧逐条对齐。
- **坏帧恢复**：`ExtractFrame` 对损坏帧头只丢 4 字节、保留后续数据；`decode` 对元数据解析失败
  返回 `dataSize > 0` 表示丢弃整帧。
- **平台支持**：仅 **Windows** 与 **Linux**（`ipc_platform_win.go` / `ipc_platform_linux.go` 带 build tag）。
  其它平台会因缺少 `createClientConnectionImpl` 而编译失败。
- **协议变更记录**：见 `PROTOCOL.md` 末尾的变更日志；任何改动都必须同步到 C++ 实现。

---

相关文档：[`PROTOCOL.md`](PROTOCOL.md)（线协议）、
[`../CODE_REVIEW_REPORT.md`](../CODE_REVIEW_REPORT.md)（历史审查与测试/性能数据）。
