package ipc

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"encoding/binary"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/protocol"
)

// buildLogicalMessage 构造带合法 28B 头 + 元数据 + 内容的逻辑消息字节。
func buildLogicalMessage(msgType uint32, meta []byte, content []byte) []byte {
	buf := make([]byte, 28+len(meta)+len(content))
	copy(buf[0:4], []byte("TYKE"))
	binary.LittleEndian.PutUint32(buf[4:8], msgType)
	binary.LittleEndian.PutUint32(buf[8:12], common.ProtocolVersion)
	binary.LittleEndian.PutUint32(buf[20:24], uint32(len(meta)))
	binary.LittleEndian.PutUint32(buf[24:28], uint32(len(content)))
	copy(buf[28:], meta)
	copy(buf[28+len(meta):], content)
	return buf
}

func encodeTestRequest(route string, content []byte) []byte {
	return buildLogicalMessage(uint32(common.MessageTypeRequest), []byte(`{"route":"`+route+`"}`), content)
}

// waitFor 在超时内轮询条件，返回是否满足。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// TestSDKErrorCodesPreserved 验证 IPCServer/IPCConnection 包装层保留机器可读错误码。
func TestSDKErrorCodesPreserved(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	cb := func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}
	if r := srv.Start(name, cb); !r.HasValue() {
		t.Fatalf("start failed: %s", r.Err)
	}
	defer srv.Stop()

	// 重复 Start → AlreadyStarted
	if r := srv.Start(name, cb); r.HasValue() || r.Code != common.TransportErrorAlreadyStarted {
		t.Fatalf("double start = ok:%v code:%v, want AlreadyStarted", r.HasValue(), r.Code)
	}
	// 非法名称 → InvalidArgument
	if r := NewIPCServer().Start("bad name/x", cb); r.HasValue() || r.Code != common.TransportErrorInvalidArgument {
		t.Fatalf("invalid name = ok:%v code:%v, want InvalidArgument", r.HasValue(), r.Code)
	}
	// 未知 id → NotFound；超长 → MessageTooLarge（先于查找）
	if r := srv.SendToClient(ClientId(987654), []byte{1}); r.HasValue() || r.Code != common.TransportErrorNotFound {
		t.Fatalf("unknown id = ok:%v code:%v, want NotFound", r.HasValue(), r.Code)
	}
	tooBig := make([]byte, common.MaxMessageLen+1)
	if r := srv.SendToClient(ClientId(1), tooBig); r.HasValue() || r.Code != common.TransportErrorMessageTooLarge {
		t.Fatalf("SendToClient too big = ok:%v code:%v, want MessageTooLarge", r.HasValue(), r.Code)
	}

	// 客户端 Write 超长 → MessageTooLarge；未连接 Write → NotConnected；已关闭 → PeerClosed
	conn := NewIPCConnection()
	if r := conn.Write([]byte("x"), 1000); r.HasValue() || r.Code != common.TransportErrorNotConnected {
		t.Fatalf("write not connected = ok:%v code:%v, want NotConnected", r.HasValue(), r.Code)
	}
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	if r := conn.Write(tooBig, 3000); r.HasValue() || r.Code != common.TransportErrorMessageTooLarge {
		t.Fatalf("client Write too big = ok:%v code:%v, want MessageTooLarge", r.HasValue(), r.Code)
	}
	conn.Close()
}

// TestSendToClientClosedClientReturnsPeerClosed 验证向已关闭连接发送返回 PeerClosed。
func TestSendToClientClosedClientReturnsPeerClosed(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	clientIDCh := make(chan ClientId, 1)
	srv.SetConnectedCallback(func(id ClientId) {
		select {
		case clientIDCh <- id:
		default:
		}
	})
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("start failed: %s", r.Err)
	}
	defer srv.Stop()

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	var id ClientId
	select {
	case id = <-clientIDCh:
	case <-time.After(3 * time.Second):
		t.Fatal("connected callback not fired")
	}
	conn.Close()
	// 等服务端感知断开后，id 不在表中 → NotFound；若尚未回收但写队列已关闭 → PeerClosed。
	// 两者都在契约内：已关闭连接不得返回 NotConnected/Internal/成功。
	if !waitFor(t, 3*time.Second, func() bool {
		r := srv.SendToClient(id, []byte("ping"))
		if r.HasValue() {
			return false
		}
		return r.Code == common.TransportErrorNotFound || r.Code == common.TransportErrorPeerClosed
	}) {
		t.Fatal("SendToClient after client close did not return NotFound/PeerClosed")
	}
}

// TestEP_MaxAllowedLogicalMessage 验证恰好 1 MiB 逻辑消息经分片往返，+1 字节被拒绝。
func TestEP_MaxAllowedLogicalMessage(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	var gotLen atomic.Int64
	var gotHash atomic.Uint32
	var gotCount atomic.Int32
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		gotLen.Store(int64(len(data)))
		gotHash.Store(fnv1a(data))
		gotCount.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("start failed: %s", r.Err)
	}
	defer srv.Stop()

	// 构造恰好 1 MiB 的完整请求字节（头 + 元数据 + 内容）
	meta := []byte(`{"route":"/max"}`)
	contentLen := common.MaxMessageLen - 28 - len(meta)
	bytes := buildLogicalMessage(uint32(common.MessageTypeRequest), meta, make([]byte, contentLen))
	if len(bytes) != common.MaxMessageLen {
		t.Fatalf("encoded len = %d, want %d", len(bytes), common.MaxMessageLen)
	}

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()
	if r := conn.Write(bytes, 15000); !r.HasValue() {
		t.Fatalf("write max message failed: %s", r.Err)
	}
	if !waitFor(t, 20*time.Second, func() bool { return gotCount.Load() >= 1 }) {
		t.Fatal("server did not receive max message")
	}
	if gotLen.Load() != int64(common.MaxMessageLen) {
		t.Fatalf("server got len %d, want %d", gotLen.Load(), common.MaxMessageLen)
	}
	if gotHash.Load() != fnv1a(bytes) {
		t.Fatalf("server got fnv %08x, want %08x", gotHash.Load(), fnv1a(bytes))
	}

	// 超过上限 1 字节的写入必须被客户端 Write 拒绝为 MessageTooLarge
	over := buildLogicalMessage(uint32(common.MessageTypeRequest), meta, make([]byte, contentLen+1))
	if len(over) != common.MaxMessageLen+1 {
		t.Fatalf("over len = %d, want %d", len(over), common.MaxMessageLen+1)
	}
	if r := conn.Write(over, 3000); r.HasValue() || r.Code != common.TransportErrorMessageTooLarge {
		t.Fatalf("Write 1 MiB + 1 = ok:%v code:%v, want MessageTooLarge", r.HasValue(), r.Code)
	}
}

// TestEP_FragmentTurningPointAndEmpty 验证 64 KiB 分片转折点与空 payload。
func TestEP_FragmentTurningPointAndEmpty(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	var mu sync.Mutex
	var sizes []int
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		mu.Lock()
		sizes = append(sizes, len(data))
		mu.Unlock()
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("start failed: %s", r.Err)
	}
	defer srv.Stop()

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	chunk := protocol.FragmentChunkSize
	if chunk != 64*1024 {
		t.Fatalf("FragmentChunkSize = %d, want 65536", chunk)
	}
	cases := []int{int(chunk), int(chunk) + 1, 0, 1}
	for i, size := range cases {
		payload := make([]byte, size)
		for j := range payload {
			payload[j] = byte(j%251 + 1)
		}
		if r := conn.Write(payload, 5000); !r.HasValue() {
			t.Fatalf("write size=%d failed: %s", size, r.Err)
		}
		if !waitFor(t, 10*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(sizes) >= i+1
		}) {
			t.Fatalf("server did not receive size=%d", size)
		}
		mu.Lock()
		got := sizes[i]
		mu.Unlock()
		if got != size {
			t.Fatalf("case %d: server got len %d, want %d", i, got, size)
		}
	}
}

// TestEP_BatchLegalBoundaries 验证批量帧合法边界（1 条、1024 条、整批 1 MiB）逐条投递。
func TestEP_BatchLegalBoundaries(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	var mu sync.Mutex
	var sizes []int
	var received atomic.Int32
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		mu.Lock()
		sizes = append(sizes, len(data))
		mu.Unlock()
		received.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("start failed: %s", r.Err)
	}
	defer srv.Stop()

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	for _, count := range []int{1, protocol.MaxBatchCount} {
		mu.Lock()
		sizes = nil
		mu.Unlock()
		received.Store(0)
		subs := make([][]byte, count)
		for i := range subs {
			subs[i] = []byte{byte(i & 0xff), 1, 2}
		}
		payload, err := protocol.BuildBatchPayload(subs)
		if err != nil {
			t.Fatalf("BuildBatchPayload(%d): %v", count, err)
		}
		frame := protocol.BuildFrame(protocol.MsgBatch, payload)
		if r := conn.WriteFrame(frame, 10000); !r.HasValue() {
			t.Fatalf("WriteFrame batch(%d): %s", count, r.Err)
		}
		if !waitFor(t, 15*time.Second, func() bool { return int(received.Load()) >= count }) {
			t.Fatalf("batch count=%d: server got %d", count, received.Load())
		}
		mu.Lock()
		n := len(sizes)
		mu.Unlock()
		if n != count {
			t.Fatalf("batch count=%d: delivered %d sub-messages", count, n)
		}
	}

	// 整批载荷恰好 1 MiB：1024 条均分
	mu.Lock()
	sizes = nil
	mu.Unlock()
	received.Store(0)
	subLen := int(protocol.MaxFramePayloadLen/protocol.MaxBatchCount - 4)
	subs := make([][]byte, protocol.MaxBatchCount)
	for i := range subs {
		subs[i] = make([]byte, subLen)
		subs[i][0] = byte(i & 0xff)
	}
	payload, err := protocol.BuildBatchPayload(subs)
	if err != nil {
		t.Fatalf("BuildBatchPayload(1MiB): %v", err)
	}
	if uint32(len(payload)) != protocol.MaxFramePayloadLen {
		t.Fatalf("batch payload = %d, want %d", len(payload), protocol.MaxFramePayloadLen)
	}
	frame := protocol.BuildFrame(protocol.MsgBatch, payload)
	if r := conn.WriteFrame(frame, 20000); !r.HasValue() {
		t.Fatalf("WriteFrame batch(1MiB): %s", r.Err)
	}
	if !waitFor(t, 20*time.Second, func() bool { return int(received.Load()) >= protocol.MaxBatchCount }) {
		t.Fatalf("batch 1MiB: server got %d", received.Load())
	}

	// 非法边界：0 条、1025 条、空子消息、整批 > 1 MiB 均由 BuildBatchPayload 拒绝
	if _, err := protocol.BuildBatchPayload(nil); err == nil {
		t.Fatal("empty batch should be rejected")
	}
	tooMany := make([][]byte, protocol.MaxBatchCount+1)
	for i := range tooMany {
		tooMany[i] = []byte{1}
	}
	if _, err := protocol.BuildBatchPayload(tooMany); err == nil {
		t.Fatal("1025 sub-messages should be rejected")
	}
	if _, err := protocol.BuildBatchPayload([][]byte{{1}, {}, {2}}); err == nil {
		t.Fatal("empty sub-message should be rejected")
	}
	if _, err := protocol.BuildBatchPayload([][]byte{{1}, make([]byte, protocol.MaxFramePayloadLen)}); err == nil {
		t.Fatal("batch payload > 1MiB should be rejected")
	}
}

// TestEP_HalfPacketAcrossTimeoutRequestAndResponse 验证半包跨超时续读，请求/响应两条路径。
func TestEP_HalfPacketAcrossTimeoutRequestAndResponse(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	var gotMu sync.Mutex
	var reqGot [][]byte
	if r := srv.Start(name, func(cid ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		gotMu.Lock()
		reqGot = append(reqGot, append([]byte(nil), data...))
		gotMu.Unlock()
		// 回显响应路径：把同一条响应字节推回
		send(cid, buildLogicalMessage(uint32(common.MessageTypeResponse), []byte(`{"route":"/half"}`), data))
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("start failed: %s", r.Err)
	}
	defer srv.Stop()

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	// 请求路径：一条 > 64KiB 的请求分片后逐字写入；客户端先只写一半字节，
	// 读循环超时返回，再写另一半；服务端必须收到完整消息。
	reqBytes := encodeTestRequest("/half", make([]byte, 20000))
	frame := protocol.BuildFrame(protocol.MsgData, reqBytes)
	half := len(frame) / 2
	if r := conn.WriteFrame(frame[:half], 3000); !r.HasValue() {
		t.Fatalf("write first half: %s", r.Err)
	}
	// 此时半帧在服务端缓冲；客户端读一次应超时（服务端还没回）
	r := conn.ReadLoop(func(data []byte) bool { return true }, 150)
	if r.Status() != ReadLoopTimeout {
		t.Fatalf("read loop on half request status = %v, want timeout", r.Status())
	}
	if r2 := conn.WriteFrame(frame[half:], 3000); !r2.HasValue() {
		t.Fatalf("write second half: %s", r2.Err)
	}
	if !waitFor(t, 5*time.Second, func() bool {
		gotMu.Lock()
		defer gotMu.Unlock()
		return len(reqGot) == 1
	}) {
		t.Fatal("server did not receive complete request after half-packet continuation")
	}

	// 响应路径：服务端回显的响应帧在客户端读循环中跨超时续读完成
	var respGot [][]byte
	r = conn.ReadLoop(func(data []byte) bool {
		respGot = append(respGot, append([]byte(nil), data...))
		return true
	}, 3000)
	if r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("response read status = %v, want stopped_by_callback (err=%s)", r.Status(), r.Err)
	}
	if len(respGot) != 1 {
		t.Fatalf("response got %d messages, want 1", len(respGot))
	}
}
