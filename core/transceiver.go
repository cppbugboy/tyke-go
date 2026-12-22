// Package core 实现 Tyke 框架内核。
//
// 本文件定义传输层抽象：core 的高层发送（Request.Send / SendAsync、
// Response.SendAsync 等）只依赖 Transceiver 接口，不直接调用 ipc 包。
// 生产环境使用 DefaultTransceiver（内部调用 common 的传输钩子，由 ipc 包在
// init 时登记实现），测试可注入替身，从而在不启动真实 IPC 服务端的情况下
// 覆盖 core 的发送分支。因此 core 的实现文件**不 import ipc**。
package core

import (
	"sync"

	"github.com/cppbugboy/tyke-go/common"
)

// Transceiver 是 core 层对传输能力的最小依赖。
//
// 只包含 core 实际使用的方法：
//   - Send：同步发送并等待对端响应，callback 返回 true 表示收到完整响应
//   - SendAsync：即发即弃，不等待响应
//
// 批量发送（ipc.IPCClientSendBatch）属于 ipc 层的用户 API，core 从不发起
// 批量请求，因此不在本接口内。
type Transceiver interface {
	// Send 同步发送一条已编码的请求，并把收到的数据交给 callback。
	// callback 返回 true 表示读循环结束（已收到完整响应）。
	Send(serverName string, request []byte, callback common.ByteRecvCallback, timeoutMs uint32) common.BoolResult

	// SendAsync 即发即弃地发送一条已编码的请求。
	SendAsync(serverName string, request []byte, timeoutMs uint32) common.BoolResult
}

// DefaultTransceiver 是生产实现，委托 common 的传输钩子（由 ipc 登记）。
type DefaultTransceiver struct{}

// Send 委托 common.SafeTransportSendBytes（实现由传输层登记）。
func (DefaultTransceiver) Send(serverName string, request []byte, callback common.ByteRecvCallback, timeoutMs uint32) common.BoolResult {
	return common.SafeTransportSendBytes(serverName, request, callback, timeoutMs)
}

// SendAsync 委托 common.SafeTransportSendBytesAsync（实现由传输层登记）。
func (DefaultTransceiver) SendAsync(serverName string, request []byte, timeoutMs uint32) common.BoolResult {
	return common.SafeTransportSendBytesAsync(serverName, request, timeoutMs)
}

var (
	transceiverMu sync.RWMutex
	transceiver   Transceiver = DefaultTransceiver{}
)

// GetTransceiver 返回当前传输实例（线程安全）。
func GetTransceiver() Transceiver {
	transceiverMu.RLock()
	defer transceiverMu.RUnlock()
	return transceiver
}

// SetTransceiver 覆盖当前传输实例，返回旧实例。
//
// 传入 nil 等价于 ResetTransceiver：恢复默认实现，而不是把 nil 装进去。
// 典型用法是测试注入与 defer 恢复：
//
//	old := SetTransceiver(fake)
//	defer SetTransceiver(old)
func SetTransceiver(t Transceiver) Transceiver {
	transceiverMu.Lock()
	defer transceiverMu.Unlock()
	old := transceiver
	if t == nil {
		transceiver = DefaultTransceiver{}
	} else {
		transceiver = t
	}
	return old
}

// ResetTransceiver 恢复默认的生产实现。
func ResetTransceiver() {
	transceiverMu.Lock()
	defer transceiverMu.Unlock()
	transceiver = DefaultTransceiver{}
}
