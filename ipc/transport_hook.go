package ipc

// 本文件把传输层能力登记到 common 的钩子上（见 common/transport_hook.go）。
//
// 依赖方向是单向的：common 只声明变量，ipc 在 init 里填入实现，core 调用
// common 的包装函数。因此 core 的实现文件不需要 import ipc，也就不会把
// 传输层实现细节拖进业务层。
//
// 与 C++ 侧 `src/tyke/ipc/ipc_transport_hook.cpp` 一一对应。

import "github.com/cppbugboy/tyke-go/common"

func init() {
	common.TransportSendBytes = func(serverName string, request []byte, callback common.ByteRecvCallback,
		timeoutMs uint32) common.BoolResult {
		return IPCClientSend(serverName, request, callback, timeoutMs)
	}
	common.TransportSendBytesAsync = func(serverName string, request []byte, timeoutMs uint32) common.BoolResult {
		return IPCClientSendAsync(serverName, request, timeoutMs)
	}
	common.TransportSendBatch = func(serverName string, msgs [][]byte, timeoutMs uint32) common.BoolResult {
		return IPCClientSendBatch(serverName, msgs, timeoutMs)
	}
	common.TransportConnectedClients = func() int64 {
		return int64(GetGlobalIPCServer().ConnectedClientCount())
	}
	common.TransportWakeDeferredDispatch = func() {
		wakeDeferredDispatch()
	}
}
