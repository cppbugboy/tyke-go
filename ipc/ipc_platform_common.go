// Package ipc 提供进程间通信层。
//
// 本文件承载两个平台实现（Windows 命名管道 / Linux 抽象域套接字）共用的
// 服务端逻辑，避免同一份语义在两处各写一遍而逐渐跑偏
//
// 主要包括：
//   - ServerOptions：服务端可调参数（最大连接数、每连接队列上限、读块大小等），
//     与 C++ 侧的 tyke::ServerOptions 一一对应
//   - perConnDispatcher：每连接串行派发器
//   - PeerCredentials：对端身份
package ipc

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/protocol"
)

const (
	// ServerReadChunkSize 是服务端单次读的缓冲区大小
	ServerReadChunkSize = 64 * 1024

	// DefaultMaxConnectionsPerServer 是服务端默认最大并发连接数
	//
	// 0 表示不限制。默认 1024，对应最坏内存占用约 1024 × 64KB ≈ 64MB。
	DefaultMaxConnectionsPerServer = 1024

	// DefaultMaxPendingPerClient 是每连接待派发消息队列的默认上限
	//
	// 单个客户端狂发而回调处理不过来时，队列会无限增长；超过上限就关闭
	// 那个连接，只影响它自己。
	DefaultMaxPendingPerClient = 4096

	// DefaultMaxPendingBytesPerClient 是每连接待派发消息的**总字节**默认上限
	//
	// MaxPendingPerClient 数的是"条数"，而单条逻辑消息上限
	// 是 protocol.MaxMessageSize（1MB）。于是 4096 条 = 最坏 4GB/连接；默认
	// MaxConnections 1024 时进程级最坏 4096GB。
	//
	// 只按条数限制不足以约束内存：单条逻辑消息上限 1MB，4096 条就是最坏
	// 4GB/连接。按字节限制后，进程级上界为 max_connections × 本上限。
	//
	// 默认 64MB：够 64 条 1MB，也够 65536 条 1KB。
	DefaultMaxPendingBytesPerClient = 64 * 1024 * 1024

	// DefaultMaxPendingWriteBytesPerClient 是每连接**待写**数据的字节上限
	//
	// 服务端 SendToClient 把帧追加进待写缓冲；对端不读时缓冲会无限增长。
	// 超过本上限直接关闭该连接——"读不动"的客户端不该让服务端替它缓冲。
	DefaultMaxPendingWriteBytesPerClient = 4 * 1024 * 1024

	// DefaultListenBacklog 是 Windows 命名管道的并发 Accept 槽位数
	//
	// 与 C++ 侧 `kIpcDefaultListenBacklog = 128` 取同一个值：命名管道没有内核
	// backlog，客户端只有在"存在空闲实例"时才能连上，128 能吸收瞬时上百条的
	// 突发，同时每槽位只占一个句柄。Linux 上该值不生效（内核 backlog 兜底）。
	DefaultListenBacklog = 128
)

// CoreOptions 是两平台/两实现共有的服务端参数（可移植子集）。
//
// 这些字段在 C++ 与 Go 两个实现里语义与默认值一致，跨语言迁移配置时可以直接
// 照搬。平台/实现专属项见 PlatformOptions。
type CoreOptions struct {
	// MaxConnections 是最大并发连接数，0 表示不限制。
	MaxConnections int
	// MaxPendingPerClient 是每连接待派发队列上限，超限关闭该连接；0 表示不限制。
	MaxPendingPerClient int
	// MaxPendingBytesPerClient 是每连接待派发消息的**总字节**上限
	// 超限关闭该连接；0 表示不限制（强烈不推荐）。
	MaxPendingBytesPerClient int
	// MaxPendingWriteBytesPerClient 是每连接**待写**数据的字节上限
	MaxPendingWriteBytesPerClient int
	// MaxPendingBytes 是服务端级**待派发**字节预算（跨连接共享），0 表示不限制。
	// 与 C++ `ServerOptions::max_pending_bytes`、Rust `os::ServerOptions::max_pending_bytes` 对齐。
	MaxPendingBytes int
	// MaxPendingWriteBytes 是服务端级**待写**字节预算（跨连接共享），0 表示不限制。
	// 与 C++ `ServerOptions::max_pending_write_bytes`、Rust `os::ServerOptions::max_pending_write_bytes` 对齐。
	MaxPendingWriteBytes int
	// ReadChunkSize 是单次读缓冲大小（字节）。
	ReadChunkSize int
}

// PlatformOptions 是 Go 实现专属的服务端参数。
//
// C++ 侧没有对应实现（C++ 用的是 I/O worker 模型），因此这些字段不能假设
// 可跨语言通用。
type PlatformOptions struct {
	// ListenBacklog 是 Windows 命名管道的并发 Accept 槽位数
	//
	// 命名管道没有内核 backlog：go-winio 的 listener 在任一时刻只维护
	// **一个**可连接实例（listenerRoutine 收到 Accept 请求才建下一个并阻塞在
	// ConnectNamedPipe）。因此"同时有 N 个客户端发起连接"时，只有 1 个能成功，
	// 其余在默认 2s 内反复撞 ERROR_PIPE_BUSY，并发越高失败越严重。
	//
	// C++ 侧的解法是预建并维持 listen_backlog 个管道实例
	// 这里用 N 个并发 Accept goroutine 达到同样效果。默认 128 与 C++ 对齐。
	//
	// 仅 Windows 生效；Linux 由内核 listen() backlog 承担。
	ListenBacklog int
}

// ServerOptions 是服务端可调参数 = 共有参数 + 平台专属参数。
//
// 用内嵌把两类参数分开表达，同时保持 options.MaxConnections 这类既有访问方式
// 不变。只关心可移植子集的代码可以只接收 CoreOptions。
type ServerOptions struct {
	CoreOptions
	PlatformOptions
}

// DefaultServerOptions 返回推荐默认值。
func DefaultServerOptions() ServerOptions {
	return ServerOptions{
		CoreOptions: CoreOptions{
			MaxConnections:                DefaultMaxConnectionsPerServer,
			MaxPendingPerClient:           DefaultMaxPendingPerClient,
			MaxPendingBytesPerClient:      DefaultMaxPendingBytesPerClient,
			MaxPendingWriteBytesPerClient: DefaultMaxPendingWriteBytesPerClient,
			ReadChunkSize:                 ServerReadChunkSize,
		},
		PlatformOptions: PlatformOptions{
			ListenBacklog: DefaultListenBacklog,
		},
	}
}

// serverWriteTimeout 是服务端向单个客户端写一帧的上限。
//
// 对端只发不收时，写者不能永久阻塞——超时后按写失败处理（关闭该连接）。
const serverWriteTimeout = 10 * time.Second

// normalize 把零值补齐为推荐默认值。
//
// `MaxConnections` / `MaxPending*` 的 0 在文档与 C++ 侧都表示
// "不限制"（C++ 用 `limit != 0` 判定），所以这里**不能**把 0 改写成默认值
// —— 否则用户按 C++ 习惯写 0，Go 侧会变成"最多 1024 条"，两端语义相反。
// 只有"0 不构成合法配置"的字段（读块大小）才补默认值。
func (o ServerOptions) normalize() ServerOptions {
	if o.ReadChunkSize <= 0 {
		o.ReadChunkSize = ServerReadChunkSize
	}
	return o
}

// PeerCredentials 是对端进程身份
type PeerCredentials struct {
	// Valid 表示是否成功取到身份。
	Valid bool
	// Pid 是对端进程 ID。
	Pid uint32
	// Uid / Gid 仅 POSIX 可用，Windows 恒为 0。
	Uid uint32
	Gid uint32
}

// isTimeoutError 判断读错误是否来自我们主动设置的 deadline
//
// 需要区分是因为两者的处置完全不同：
//   - 空闲超时：我们自己踢的，记 INFO，与"对端断开"区分开；
//   - 对端断开/读错误：记 ERROR，属于异常。
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

// connState 是一条服务端连接上**与平台无关**的全部状态。
//
// 两个平台实现（命名管道 / Unix 域套接字）各嵌入一份，读写循环、
// 帧处理、背压、写队列、关闭语义都只写一份实现在这里。
// 平台文件只保留连接建立/拆除与 I/O 原语
type connState struct {
	cid          ClientId
	conn         net.Conn
	rawRecvBuf   []byte
	writeMu      sync.Mutex
	pendingWrite []byte
	// pendingWriteBytes 是 pendingWrite 的字节数，由 writeMu 保护。
	pendingWriteBytes int
	writeNotify       chan struct{}
	// writeDone 在写 goroutine 退出后关闭，供 Stop/drainAllClients 有界等待。
	writeDone chan struct{}
	// writeClosed 标记连接已关闭：写 goroutine 看到它不再尝试排空。
	// 由 writeMu 保护（与 pendingWrite 同一临界区，避免和 append 竞争）。
	writeClosed bool
	// closing 标记连接已进入"过载回包排空后关闭"：不再接受新写入
	// （SendToClient 返回 PeerClosed），写 goroutine 把 pendingWrite 写空后关闭连接。
	// 由 writeMu 保护。
	closing bool
	// reserved 是该连接当前已占用的跨连接/进程写预算字节（仅非豁免连接、非过载回包计费）。
	// 由 writeMu 保护；实际发送或关闭时按字节归还。
	reserved int
	// exempt 标记该连接豁免跨连接/进程预算（逃生路径，仍受每连接限额约束）。
	exempt atomic.Bool
	// frameState 是协议层私有的每连接状态（分片重组等），传输层只持有句柄。
	frameState common.FrameState
	dispatcher perConnDispatcher
	// 单次读缓冲，按 options.ReadChunkSize 分配。
	readBuf []byte
	// 对端身份在 accept 时取一次并缓存。
	creds PeerCredentials
}

// serverState 是服务端**与平台无关**的全部状态
//
// 平台实现（serverImplWin / serverImplLinux）嵌入它，并只负责：
//   - Start：校验名字、创建平台 listener、启动 accept 循环；
//   - accept 循环：Accept + 连接数上限 + 构造 connState；
//   - Stop：关闭 listener、等待 accept goroutine。
//
// 其余（handleClient / processFrames / dispatch / writeLoop /
// closeClient / SendToClient / 断开回调）全部在这里，避免两平台继续跑偏。
type serverState struct {
	// frames 是协议层帧消费者：传输层只搬字节，帧/分片/批量判定全在 protocol 层。
	//
	// 由 framesOnce 惰性初始化：processFrames 会被每条连接的 goroutine 并发
	// 调用，直接写字段会让 -race 报出真实的数据竞争。
	frames     common.FrameConsumer
	framesOnce sync.Once
	// clientIdCounter 是 ClientId 分配器放下层不放进 serverBase：
	// 它必须跨 Stop/Start 单调递增，永不复用。
	clientIdCounter atomic.Uint64

	// serverBase 提供选项与三类生命周期回调
	serverBase

	mu         sync.Mutex
	clients    map[ClientId]*connState
	callbackMu sync.RWMutex
	callback   ServerRecvDataCallback
	// connected 记录"已建立连接"的数量
	connected atomic.Int64
	// budget 是服务端级容量预算（待派发 / 待写分开计费），每服务端实例一份。
	// 包含原子计数，必须通过指针访问（serverState 始终以 *serverState 使用）。
	budget ServerBudget
}

func newServerState() *serverState {
	return &serverState{clients: make(map[ClientId]*connState)}
}

// SetOptions 设置服务端参数须在 Start 前调用，并同步服务端级预算上限。
//
// 覆盖内嵌 serverBase.SetOptions：除保存参数外，把 MaxPendingBytes /
// MaxPendingWriteBytes 应用到本服务端实例的两个预算计数器（0 = 不限制）。
func (s *serverState) SetOptions(opts ServerOptions) {
	s.serverBase.SetOptions(opts)
	o := s.serverBase.GetOptions()
	s.budget.Dispatch.SetLimit(int64(o.MaxPendingBytes))
	s.budget.Write.SetLimit(int64(o.MaxPendingWriteBytes))
}

// isClosing 报告连接是否已进入"过载回包排空后关闭"。由 writeMu 保护。
func (ctx *connState) isClosing() bool {
	ctx.writeMu.Lock()
	closing := ctx.closing
	ctx.writeMu.Unlock()
	return closing
}

// SetConnectionExempt 设置某连接是否豁免跨连接/进程预算（逃生路径）。
//
// 豁免只跳过服务端级/进程级预算，仍受每连接条数/字节/写队列限额约束。
// 返回 false 表示连接不存在。与 C++ `IpcServer::SetConnectionExempt`、
// Rust `Server::set_connection_exempt` 同构。
func (s *serverState) SetConnectionExempt(id ClientId, exempt bool) bool {
	s.mu.Lock()
	ctx, ok := s.clients[id]
	s.mu.Unlock()
	if !ok {
		return false
	}
	ctx.exempt.Store(exempt)
	return true
}

// GetBudgetSnapshot 返回服务端级预算快照（审计/诊断用）。
func (s *serverState) GetBudgetSnapshot() ServerBudgetSnapshot {
	return s.budget.Snapshot()
}

// setCallback 设置服务端数据回调（线程安全）。
func (s *serverState) setCallback(cb ServerRecvDataCallback) {
	s.callbackMu.Lock()
	s.callback = cb
	s.callbackMu.Unlock()
}

// currentCallback 读取当前数据回调（线程安全）。
func (s *serverState) currentCallback() ServerRecvDataCallback {
	s.callbackMu.RLock()
	cb := s.callback
	s.callbackMu.RUnlock()
	return cb
}

// registerClient 分配 ClientId、登记连接上下文，并触发凭据/连接建立回调。
// 返回 false 表示超过连接数上限（调用方应关闭 conn）。
func (s *serverState) registerClient(conn net.Conn, lookup func(net.Conn) PeerCredentials) (ClientId, *connState, bool) {
	opts := s.currentOptions()
	// 连接数上限的判定与占用必须是**一个原子步骤**。
	if opts.MaxConnections > 0 {
		for {
			current := s.connected.Load()
			if current >= int64(opts.MaxConnections) {
				common.LogWarn("Connection limit reached, rejecting new connection", "limit", opts.MaxConnections)
				return 0, nil, false
			}
			if s.connected.CompareAndSwap(current, current+1) {
				break
			}
		}
	} else {
		s.connected.Add(1)
	}
	ctx := &connState{
		conn: conn,
		// 读缓冲按 options.ReadChunkSize 分配（默认 64KB，非 1MB）。
		readBuf: make([]byte, opts.ReadChunkSize),
		// 写通道与退出信号在连接建立时创建，写 goroutine 在
		// 连接进入 clients 表之前启动（见下方 go s.writeLoop(ctx)）。
		writeNotify: make(chan struct{}, 1),
		writeDone:   make(chan struct{}),
	}
	cid := ClientId(s.clientIdCounter.Add(1))
	ctx.cid = cid
	s.mu.Lock()
	s.clients[cid] = ctx
	s.mu.Unlock()
	go s.writeLoop(ctx)

	// 取对端身份（Linux: SO_PEERCRED / Windows: GetNamedPipeClientProcessId，
	// 均由内核填写、对端不可伪造）。
	s.notifyCredentials(cid, func() PeerCredentials {
		creds := lookup(conn)
		ctx.creds = creds
		return creds
	})
	// 连接建立事件上抛（此时尚未收到任何业务数据）。
	s.notifyConnected(cid)
	return cid, ctx, true
}

// handleClient 是每条连接的读循环，两个平台共用。
//
// 按 Go io.Reader 契约：Read 同时返回 n>0 与 err 时先消费全部有效字节
// （解析/派发完整帧），再处理错误；对端发送数据后立即关闭连接不会丢最后一批消息。
func (s *serverState) handleClient(cid ClientId, ctx *connState, running func() bool) {
	common.LogInfo("Server handling client connection", "client_id", cid)
	for running() {
		if ctx.isClosing() {
			// 过载回包已入队：不再读取后续帧，由写 goroutine 写完回包后关闭。
			return
		}
		// 服务端不设读超时（阻塞等对端数据），与 C++ 侧的无限等待一致。
		if len(ctx.readBuf) == 0 {
			ctx.readBuf = make([]byte, s.currentOptions().ReadChunkSize)
		}
		n, err := ctx.conn.Read(ctx.readBuf)
		if n > 0 {
			common.LogDebug("Server read from client", "client_id", cid, "bytes", n)
			ctx.rawRecvBuf = append(ctx.rawRecvBuf, ctx.readBuf[:n]...)
			if !s.processFrames(cid, ctx) {
				common.LogError("Server processFrames failed for client", "client_id", cid)
				if ctx.isClosing() {
					// 过载回包已入队（或连接已被写 goroutine 关闭），
					// 不能在这里 closeClient，否则回包会被丢弃。
					return
				}
				s.closeClient(cid)
				return
			}
			if ctx.isClosing() {
				return
			}
		}
		if err != nil {
			// 过载回包尚在写出时对端关闭读端：交给写 goroutine 收尾。
			if ctx.isClosing() {
				return
			}
			// 对端有序关闭（EOF / net.ErrClosed）是正常生命周期，不该记 ERROR。
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				common.LogDebug("Client closed connection", "client_id", cid)
				s.closeClient(cid)
				return
			}
			common.LogError("Server read error for client", "client_id", cid, "error", err)
			s.closeClient(cid)
			return
		}
		if n == 0 {
			if ctx.isClosing() {
				return
			}
			s.closeClient(cid)
			return
		}
	}
	// running 已置 false：Stop() 负责关闭与回调，这里直接退出。
}

// serverDispatch 把协议层的投递出口接到本端的派发队列（含背压）。
type serverDispatch struct {
	s   *serverState
	cid ClientId
	ctx *connState
}

// OnMessage 交付一条完整逻辑消息。
func (d serverDispatch) OnMessage(_ common.ClientId, message []byte) bool {
	return d.s.dispatch(d.cid, d.ctx, message, false)
}

// OnBatch 交付一整条批量帧载荷（由派发器按整帧判定上限后拆）。
func (d serverDispatch) OnBatch(_ common.ClientId, batchPayload []byte) bool {
	return d.s.dispatch(d.cid, d.ctx, batchPayload, true)
}

// frameConsumer 返回进程级的服务端帧消费者（首次调用时创建，并发安全）。
func (s *serverState) frameConsumer() common.FrameConsumer {
	s.framesOnce.Do(func() {
		s.frames = protocol.NewServerFrameConsumer()
	})
	return s.frames
}

// processFrames 把读缓冲里的字节交给协议层消费（传输层不解析协议）。
func (s *serverState) processFrames(cid ClientId, ctx *connState) bool {
	frames := s.frameConsumer()
	if ctx.frameState == nil {
		ctx.frameState = frames.NewConnection()
	}
	return frames.ConsumeServer(ctx.frameState, cid, &ctx.rawRecvBuf, serverDispatch{s: s, cid: cid, ctx: ctx})
}

// safeRunHandler 调用用户回调并吞掉 panic——用户的 bug 不该掀翻服务端。
func safeRunHandler(handler func([]byte) *uint32, data []byte) (consumed *uint32, panicked bool) {
	if handler == nil {
		return nil, false
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Server data callback panicked", "panic", r)
			consumed = nil
			panicked = true
		}
	}()
	return handler(data), false
}

// serverBase 承载两个平台实现共用的服务端状态与回调
type serverBase struct {
	optMu   sync.RWMutex
	options ServerOptions

	cbMu       sync.RWMutex
	onConn     func(ClientId)
	onDisc     func(ClientId)
	onCreds    func(ClientId, PeerCredentials)
	peerLookup func(any) PeerCredentials
	onOverload ClientOverloadCallback
	// callbackGIDs 记录正在执行服务端回调的 goroutine，用于拒绝回调内 Stop。
	callbackGIDs map[uint64]int
	// overloadTargets 记录正在执行过载回调的 goroutine → 被回调的 ClientId，
	// 供 SendToClient 识别"过载回包"（免跨连接/进程写预算，入队后连接进入
	// closing）。由 cbMu 保护；与 C++ g_overload_target、Rust 过载回调作用域同构。
	overloadTargets map[uint64]ClientId
}

// initBase 初始化内嵌的共用状态。
func (b *serverBase) initBase() {
	b.options = DefaultServerOptions()
}

// SetOptions 设置服务端参数须在 Start 前调用。
func (b *serverBase) SetOptions(opts ServerOptions) {
	b.optMu.Lock()
	b.options = opts.normalize()
	b.optMu.Unlock()
}

// GetOptions 读取当前服务端参数。
func (b *serverBase) GetOptions() ServerOptions {
	b.optMu.RLock()
	defer b.optMu.RUnlock()
	return b.options
}

func (b *serverBase) currentOptions() ServerOptions {
	return b.GetOptions()
}

// SetConnectedCallback 注册连接建立回调
func (b *serverBase) SetConnectedCallback(cb func(ClientId)) {
	b.cbMu.Lock()
	b.onConn = cb
	b.cbMu.Unlock()
}

// SetDisconnectedCallback 注册连接断开回调
//
// 主动 Stop 也会为每个存量连接触发一次。
func (b *serverBase) SetDisconnectedCallback(cb func(ClientId)) {
	b.cbMu.Lock()
	b.onDisc = cb
	b.cbMu.Unlock()
}

// SetCredentialsCallback 注册对端身份回调
func (b *serverBase) SetCredentialsCallback(cb func(ClientId, PeerCredentials)) {
	b.cbMu.Lock()
	b.onCreds = cb
	b.cbMu.Unlock()
}

// SetOverloadCallback 注册背压回调
func (b *serverBase) SetOverloadCallback(cb ClientOverloadCallback) {
	b.cbMu.Lock()
	b.onOverload = cb
	b.cbMu.Unlock()
}

// notifyOverload 触发背压回调（带 recover 保护）；未注册时返回 false。
func (b *serverBase) notifyOverload(cid ClientId, rawMsg []byte) bool {
	b.cbMu.RLock()
	cb := b.onOverload
	b.cbMu.RUnlock()
	if cb == nil {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Overload callback panicked", "client_id", cid, "panic", r)
		}
	}()
	b.enterCallback()
	defer b.leaveCallback()
	gid := currentGoroutineID()
	if gid != 0 {
		b.cbMu.Lock()
		if b.overloadTargets == nil {
			b.overloadTargets = make(map[uint64]ClientId)
		}
		prev, existed := b.overloadTargets[gid]
		b.overloadTargets[gid] = cid
		b.cbMu.Unlock()
		defer func() {
			b.cbMu.Lock()
			if existed {
				b.overloadTargets[gid] = prev
			} else {
				delete(b.overloadTargets, gid)
			}
			b.cbMu.Unlock()
		}()
	}
	cb(cid, rawMsg)
	return true
}

// isOverloadTarget 报告当前 goroutine 是否正在为该 clientId 执行过载回调。
func (b *serverBase) isOverloadTarget(cid ClientId) bool {
	gid := currentGoroutineID()
	if gid == 0 {
		return false
	}
	b.cbMu.Lock()
	target, ok := b.overloadTargets[gid]
	b.cbMu.Unlock()
	return ok && target == cid
}

// notifyConnected 触发连接建立回调，带 recover 保护。
func (b *serverBase) notifyConnected(cid ClientId) {
	b.cbMu.RLock()
	cb := b.onConn
	b.cbMu.RUnlock()
	if cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Connected callback panicked", "client_id", cid, "panic", r)
		}
	}()
	b.enterCallback()
	defer b.leaveCallback()
	cb(cid)
}

// notifyDisconnected 触发断开回调，带 recover 保护。
func (b *serverBase) notifyDisconnected(cid ClientId) {
	b.cbMu.RLock()
	cb := b.onDisc
	b.cbMu.RUnlock()
	if cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Disconnected callback panicked", "client_id", cid, "panic", r)
		}
	}()
	b.enterCallback()
	defer b.leaveCallback()
	cb(cid)
}

// notifyCredentials 触发对端身份回调，带 recover 保护。
//
// 只有注册了回调才调用 peerLookup——避免在没人关心时付系统调用的代价。
func (b *serverBase) notifyCredentials(cid ClientId, lookup func() PeerCredentials) {
	b.cbMu.RLock()
	cb := b.onCreds
	b.cbMu.RUnlock()
	if cb == nil {
		return
	}
	var creds PeerCredentials
	if lookup != nil {
		creds = lookup()
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Credentials callback panicked", "client_id", cid, "panic", r)
		}
	}()
	b.enterCallback()
	defer b.leaveCallback()
	cb(cid, creds)
}
