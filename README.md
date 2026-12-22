# Tyke Go — 本地进程间通信（IPC）框架

Tyke 是一个 **Go 1.24** 的本地 IPC 框架：Linux 走 **Unix 域抽象套接字**；
Windows 优先走 **AF_UNIX**（Windows 10 1803+），不支持时自动回退到**命名管道**
（go-winio + 自写的多实例监听器）。提供同步请求-响应、即发即弃、回调、Future 四种发送模式，
以及发布/订阅、请求存根、泛型路由 + 过滤器链、连接池。

本仓库是 **Go 实现**；同一套二进制协议另有一份独立的 **C++ 实现**
（单独仓库，仓库名 `tyke-cpp`），两端可跨语言互通。
本仓库根目录即是 Go module 根，`go get github.com/cppbugboy/tyke-go` 直接可用。

| | 本仓库（Go） | C++ 实现 |
|---|---|---|
| 依赖 | 标准库 + `go-winio` + `lumberjack` | 系统 IPC 原语 + 3 个 header-only 库 |
| 并发模型 | 协程池 + 分层时间轮 | 单队列线程池 + 多级时间轮 |
| 对象生命周期 | GC（无对象池） | 对象池 RAII |

---

## 1. 项目简介

- **定位**：同一台机器上多进程微服务之间的高速通信中间件。
- **协议**：`[28B 协议头][JSON 元数据][二进制内容]`，小端序；传输帧为 `[4B 总长][1B 类型][载荷]`。
  超过 64 KB 的消息自动分片（每片 64 KB），另支持批量帧（单帧最多 1024 条子消息）。
  完整定义见 [`../PROTOCOL.md`](../PROTOCOL.md)，**协议是唯一权威**，三套实现都以此为准。
- **四个长度上限（互不相同，别混用）**：元数据段 256 KB、内容段 1 MB、单帧载荷 1 MB、
  分片重组后的整条逻辑消息 1 MB。与 C++ 实现完全一致，详见 `../PROTOCOL.md` §8。
- **并发模型**：单队列协程池（FIFO + 自动扩缩容 + panic 恢复）、分层时间轮（高层刻度由 `Init()` 按
  `tick[i] = tick[i-1] × slot[i-1]` 逐层推导，匹配级联语义）、`sync`/`atomic`。
- **架构特性**：泛型路由器 + 过滤器链（洋葱模型）、请求存根（回调 / Future 超时清理）、
  发布/订阅表、请求级 `context.WithTimeout`、**读循环结束原因显式化**（`ReadLoopResult`）。
- **与 C++ 的刻意差异**：请求/响应对象**不走对象池**（直接构造，GC 管理）；超时用标准库
  `context` 而不是自造 Context 体系；读循环与连接管理在两平台之间共用同一份实现。

---

## 2. 快速开始（5 分钟）

作为依赖引入（模块路径 `github.com/cppbugboy/tyke-go`）：

```bash
go get github.com/cppbugboy/tyke-go
```

```go
import (
	"github.com/cppbugboy/tyke-go/core"
	"github.com/cppbugboy/tyke-go/ipc"
)
```

在本仓库内开发：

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
	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/core"
)

func main() {
	f := core.App()
	f.SetThreadPoolCount(4)
	f.SetLogConfig("./app.log", "debug", 1024, 5)

	if r := f.Start("1879b1d8-8ab0-4542-8421-8d845eca6587"); !r.HasValue() {
		panic(r.Err)
	}
	defer func() { _ = f.Shutdown() }()

	// 服务端：注册路由
	core.GetRequestRouter().GetRoot().
		AddSubGroup("/api/user").
		AddRouteHandler("/login", func(req *core.Request, resp *core.Response) {
			resp.SetResult(common.StatusSuccess, "OK").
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
> 这是为了与 C++ 侧的 `Result<T>` 保持形状一致（C++ 侧同为"成功值或错误"）。

---

## 3. 目录结构

```
├── go.mod / go.sum            # 单一 module：github.com/cppbugboy/tyke-go（go 1.24）
├── common/                    # 协议常量、StatusCode/MessageType、Result[T]、UUID/时间戳、slog 日志
├── component/                 # 协程池（单队列 FIFO + 扩缩容）、分层时间轮
├── core/                      # Framework、路由/分发、Request/Response、stub、pubsub、编解码
├── protocol/                  # 协议层：帧/分片/批量编解码 + FrameConsumer（字节 ↔ 逻辑消息）
├── ipc/                       # 传输层+门面：客户端/服务端、连接池、派发策略，_win/_linux 平台实现
├── examples/                  # 9 个示例（参数与 tyke-cpp/examples 一致）
│   ├── server/  client/       # 完整功能：路由/过滤器/四种发送模式/pubsub
│   ├── echo_server/ echo_client/   # ipc 层回显（长连接 / 短连接 / 大消息）
│   ├── batch_server/ batch_client/ # 批量帧
│   ├── pingpong_client/       # 同连接保序校验
│   ├── stress_client/         # 并发压测
│   ├── pool_client/           # 连接池
│   └── internal/exampleutil/  # 示例共用：等待 Ctrl+C
└── build.py                   # 构建/测试/静态检查的 Python 包装脚本（可选）
```

`ipc/` 的职责划分：

| 文件 | 内容 |
|---|---|
| `ipc_platform_common.go` | 服务端逻辑（连接管理、写队列、背压）+ `ServerOptions`；帧处理只经 `FrameConsumer` |
| `ipc_client_common.go` | 客户端读循环（半帧保留、结束原因），**两平台共用**；分片重组交给 `FrameConsumer` |
| `dispatch_policy.go` | 每连接派发策略（队列上限、字节账本、批量帧原子入队）——本文件是"传输可感知协议"的唯一豁免 |
| `ipc_platform_win.go` | 命名管道 listener / accept / Stop / 对端 pid |
| `ipc_platform_linux.go` | Unix 域套接字 listener / accept / Stop / `SO_PEERCRED` |
| `protocol/frame.go` | 帧、分片、批量帧的编解码 |
| `protocol/frame_consumer.go` | `FrameConsumer` 实现：把读缓冲变成逻辑消息（分片/批量判定都在这里） |

> 读循环与服务端逻辑在各平台文件中只保留一份共享实现；平台文件仅承载
> listener / accept / Stop / 对端身份等平台相关部分。

**分层与依赖方向（单向，由 `tyke-cpp/tests/arch_guard.py` 上锁）**

```
common ──▶ protocol ──▶ ipc(传输+门面) ──▶ core(业务)
```

- 传输层**不解析协议**：帧边界/分片重组/批量原子性都在 `protocol/`，
  平台与读循环文件只能通过 `common.FrameConsumer` 调用它。
- `core` 不再 import `ipc`（唯一例外 `core/framework.go` 管服务端启停）：
  `ClientId` 用 `common.ClientId`，发送走 `common.TransportSendBytes*` 钩子。
- `protocol` 不得 import `ipc`/`core`，保证它能被离线工具单独复用。

---

## 4. 核心模块

| 包 | 目录 | 主要内容 |
|---|---|---|
| **common** | `common/` | 协议常量（`ProtocolHeaderSize=28`、魔数、消息类型 0–12）、`StatusCode`（0–17）+ `IsRetryableStatus`、`ContentType` 双向映射、`Result[T]`/`BoolResult`、UUID / 时间戳 / 服务名校验、`slog` 便捷日志 |
| **component** | `component/` | `CoroutinePool`（单队列 FIFO + 自动扩缩容 + panic 恢复）、`TimingWheel`（分层时间轮） |
| **core** | `core/` | `Framework`（生命周期单例）、泛型 `RouterBase[T]` + `RouterGroup` + 过滤器接口、`Dispatcher`、`RequestStub*`（回调 / Future 与超时清理）、`PubSub`、`DataProc`（编解码）、`Request`/`Response`/`ResponseFuture` |
| **protocol** | `protocol/` | `BuildFrame` / `ExtractFrame`、分片重组 `FragmentReassembly`、批量帧 `Build/ParseBatchPayload`、`FrameConsumer`（字节→逻辑消息） |
| **ipc** | `ipc/` | `IPCConnection` / `IPCClientSend*`、`IPCServer`、`ConnectionPool`、派发策略、`ReadLoopResult`（只搬字节） |

**关键类型**

- `core.App()`：框架单例。`SetThreadPoolCount` → `SetLogConfig` → `Start(name)` → `Shutdown()`。
  关闭顺序与 C++ 一致：**定时器 → 时间轮 → 协程池 → IPC 服务端 → 连接池工厂 → 日志**（顺序不可调，见本 README §10 注意事项）。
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

> **上线部署**（守护进程、健康探针、容量、故障处置）见 C++ 仓库根目录的
> `DEPLOYMENT.md`。

## 6. 运行与测试

### 6.1 示例

每个示例的服务名/模式/条数都通过命令行参数指定，与 C++ 仓库的 `examples/`
参数形式保持一致（两仓库各自独立，跨语言对拍见 §6.4）。

每个示例的源文件顶部有「这个示例想说明什么 / 运行方式」两段说明，正文按
"1. 读请求 → 2. 写响应 → 3. 路由注册 → 4. 连接回调"这样的顺序分节，可以直接
当教程读。`examples/internal/exampleutil` 只放与框架无关的琐事（等待 Ctrl+C），
让示例正文专注 tyke 本身的用法。

建议阅读顺序：`echo_server`/`echo_client`（ipc 层原语）→ `server`/`client`
（Framework 全能力）→ `batch_*` / `pingpong_client` / `stress_client` /
`pool_client`（各专项）。

| 程序 | 参数 | 说明 |
|---|---|---|
| `examples/server` | `-addr <服务名>` | 完整功能服务端：路由分组 + 过滤器链、同步/异步/超时、响应路由器、发布订阅、连接回调与主动推送 |
| `examples/client` | `-addr <服务名> -listener <本端监听名>` | 客户端：同步 / JSON / 路由不存在 / 超时 / 即发即弃 / 回调 / Future / 发布订阅 |
| `examples/echo_server` | `-addr <服务名> -max-conn <N>` | ipc 层回显服务端（连接、断开、身份回调） |
| `examples/echo_client` | `-addr <服务名> -mode long\|short\|large -count <N>` | 长连接 / 短连接 / 大消息（64 KiB 分片） |
| `examples/batch_server` | `-addr <服务名>` | 批量帧服务端（逐条回调子消息） |
| `examples/batch_client` | `-addr <服务名> -count <N>` | 批量帧客户端（1..1024 条子消息） |
| `examples/pingpong_client` | `-addr <服务名> -count <N>` | 同一连接上的保序校验 |
| `examples/stress_client` | `-addr <服务名> -clients <N> -messages <M>` | 并发压测 |
| `examples/pool_client` | `-addr <服务名> -io <N> -min-idle <N> -idle-ms <N>` | 连接池获取/归还/空闲回收 |

```bash
# 完整功能（终端 A / B）
go run ./examples/server -addr tyke_demo_server
go run ./examples/client -addr tyke_demo_server -listener tyke_demo_client

# ipc 层回显：长连接 / 短连接 / 大消息
go run ./examples/echo_server -addr tyke_demo_echo
go run ./examples/echo_client -addr tyke_demo_echo -mode long -count 20
go run ./examples/echo_client -addr tyke_demo_echo -mode short -count 20
go run ./examples/echo_client -addr tyke_demo_echo -mode large

# 批量帧
go run ./examples/batch_server -addr tyke_demo_batch
go run ./examples/batch_client -addr tyke_demo_batch -count 8
```

### 6.2 测试

| 包 | 测试重点 |
|---|---|
| `common` | UUID 形状与唯一性、时间戳格式、临时目录、服务名校验 |
| `component` | 协程池扩缩容/停机排空、时间轮、对象池 |
| `core` | 编解码三态、协议版本协商、协议头偏移契约、路由并发注册、stub 超时与 panic 收敛、pubsub、日志隔离 |
| `ipc` | 端到端回显、分片与批量、服务端选项/回调/背压、连接池、**读循环一致性**（`read_loop_consistency_test.go`） |

`ipc/read_loop_consistency_test.go` 覆盖：半帧跨读超时保留、连接级关闭不丢已收消息、
分片 `total_size` 中途变化必须拒绝、连接池 `IdleTimeoutMs=0` 不回收、`ReadLoopResult` 五态、
空逻辑消息交付、坏帧头后同一次读内恢复。

### 6.3 全量测试

本仓库内：

```bash
go test ./... -count=1              # 单测
go test ./core ./ipc -race          # 竞态检测（Windows 需 cgo 工具链）
python build.py --test             # 构建 + 单测的包装脚本
```

跨语言对拍需要把 C++ 仓库与本仓库放在**同一父目录**（例如 `workspace/tyke-cpp`
与 `workspace/tyke-go`），然后运行 C++ 仓库里的总驱动：

```bash
python ../tyke-cpp/tests/run_all.py               # 全部套件
python ../tyke-cpp/tests/run_all.py --only go     # 只跑 Go 单测 + -race
python ../tyke-cpp/tests/run_all.py --only cross  # 只跑跨语言
```

> 驱动脚本按相对路径定位两个目录，所以并排放置是前提；本仓库单独使用时
> 不需要 C++ 仓库，`go test ./...` 即可完整验证 Go 侧。

### 6.4 跨语言对拍（手工）

两侧示例的参数一致，任一侧作服务端、另一侧作客户端即可跨语言互通：

需要两个仓库并排放在同一父目录（下文以 `workspace/` 为例）：

```bash
# Go 服务端 + C++ 客户端（大消息）
go run ./examples/echo_server -addr tyke_cross                                  # 终端 A（本仓库）
../tyke-cpp/build/examples/tyke_echo_client -addr tyke_cross -mode large        # 终端 B

# C++ 服务端 + Go 客户端（批量帧）
../tyke-cpp/build/examples/tyke_batch_server -addr tyke_cross                   # 终端 A
go run ./examples/batch_client -addr tyke_cross -count 8                        # 终端 B（本仓库）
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

// 2) 直接配置 IPCServer（Framework 用的也是这个全局实例）
srv := ipc.GetGlobalIPCServer()
opts := ipc.DefaultServerOptions()
opts.MaxConnections = 256
srv.SetOptions(opts)

// 3) 不经过 Framework、自己起服务端
//
// 注意：经 Framework 使用时**一个进程只有一个** IPC 服务端
// （ipc.GetGlobalIPCServer()，与 C++ 的 GetGlobalIpcServer() 同构）。
// 确实需要额外监听地址时，才用 ipc.NewIPCServer() 自建实例并自己管理
// Start/Stop——不要靠多个 Framework 实例来做多地址，它们的线程池/时间轮/
// 日志是共享的，任一 Shutdown 会连带停掉另一个。
```

| 字段 | 默认 | 说明 | 平台 |
|---|---|---|---|
| `MaxConnections` | `1024` | 最大并发连接数，0 = 不限制；在 accept 处判定 | 两平台 |
| `MaxPendingPerClient` | `4096` | 每连接待派发**条数**上限，超限关闭该连接 | 两平台 |
| `MaxPendingBytesPerClient` | `64 MB` | 每连接待派发**字节**上限 | 两平台 |
| `MaxPendingWriteBytesPerClient` | `4 MB` | 每连接**待写**字节上限，对端不读时超限关闭 | 两平台 |
| `ReadChunkSize` | `64 KB` | 单次读缓冲大小 | 两平台 |
| `ListenBacklog` | `128` | 命名管道的并发 Accept 槽位数 | 仅 Windows；Linux 由内核 `listen()` backlog 承担 |

> **`MaxConnections = 0` 在 Go 与 C++ 都表示"不限制"**（不是"一个都不建"）。
> `SetOptions` 对这类"0 有语义"的字段不做归一化，只有读块大小会把 0 补成默认值。
>
> **服务端没有空闲超时，也不暴露写超时**：服务端阻塞等对端数据（与 C++
> 的 epoll/重叠 I/O 一致）；写超时固定 10 秒内部生效，对端只发不收时由
> `MaxPendingWriteBytesPerClient` 把它踢掉——两个实现行为一致，不做成可配项。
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
- **兼容层**：`common.Result[T]` 保留以维持与 C++ `Result<T>` 的形状一致；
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

### 9.1 事件处理器：按 topic 注册

```go
// 全局处理器：所有"没有专属处理器"的 topic 走这里（兜底）。
core.SetGlobalEventHandler(func(topic string, content []byte) {
    fmt.Printf("[global] %s: %s\n", topic, content)
})

// 按 topic 注册：精确匹配，重复注册覆盖旧处理器。
core.SubscribeEventHandler("topic/orders", func(topic string, content []byte) {
    fmt.Printf("[orders] %s\n", content)
})

// 注销后该 topic 重新回落到全局处理器。
core.UnsubscribeEventHandler("topic/orders")
```

规则：**topic 专属处理器优先，全局处理器只兜底**。处理器在每连接串行派发的协程里
同步调用（与业务请求处理器同一约束），不要在里面做长阻塞操作。

### 9.2 运行指标导出

```go
// 注册后框架每 5 秒推送一次快照；传 nil 取消注册。
core.SetMetricsSink(func(s core.MetricsSnapshot) {
    fmt.Printf("tasks=%d queue=%d active=%d conns=%d stubs=%d\n",
        s.TasksCompleted, s.QueueSize, s.ActiveWorkers, s.ConnectedClients, s.PendingStubs)
})

// 也可以按需采集一次（不注册 sink）。
snapshot := core.CollectMetrics(framework.Server())
```

字段与 C++ 侧 `tyke::MetricsSnapshot` 一一对应；tyke 不绑定任何后端，宿主在回调里
自行转成 Prometheus / OTLP / 日志。连接数用 `framework.Server().ConnectedClientCount()`。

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
- **关闭顺序不可调**：`Shutdown()` 固定为 定时器 → 时间轮 → 协程池 → IPC 服务端 → 连接池工厂 → 日志。
  先把协程池优雅排空、再停服务端，才能保证在途回调不会访问已停止的服务端。
- **健康检查**：`IPCServer.IsListening()`（是否在监听）、`Framework.IsRunning()`（存活：
  框架未关闭）与 `Framework.IsReady()`（就绪：框架在跑且服务端在监听）。存活探针失败
  该重启进程，就绪探针失败只该摘流量——见 `examples/server` 的「5. 健康检查」一节。
- **服务端事件**：`SetConnectedCallback` / `SetDisconnectedCallback` / `SetCredentialsCallback`
  分别提供"连接建立""连接断开（含主动 Stop）""对端身份"三类事件，与 C++ 侧逐条对齐。
- **坏帧恢复**：`ExtractFrame` 对损坏帧头只丢 4 字节、保留后续数据；`decode` 对元数据解析失败
  返回 `dataSize > 0` 表示丢弃整帧。
- **平台支持**：仅 **Windows** 与 **Linux**（`ipc_platform_win.go` / `ipc_platform_linux.go` 带 build tag）。
  其它平台会因缺少 `createClientConnectionImpl` 而编译失败。
- **协议变更记录**：见 `../PROTOCOL.md` 末尾的变更日志；任何改动都必须同步到 C++ 与 Rust 实现。

---

相关文档：[`../PROTOCOL.md`](../PROTOCOL.md)（线协议，仓库根目录，三实现共有）。结构约定见本 README 的
「3. 目录结构」与「10. 注意事项」，跨实现契约只有仓库根目录的 `PROTOCOL.md` 这一份。
