// Package common 提供共享类型定义。
//
// 本文件定义了泛型 Result[T] 类型，这是一种 Rust 风格的结果类型，
// 表示一个成功的值或一个错误字符串。
package common

// TransportErrorCode 是传输层错误的分类码。
//
// 与 C++ 侧 tyke::TransportErrorCode 使用同一张表，跨语言一致。
// 只在"能明确归因"的地方赋值；无法归因时保持 TransportErrorNone。
type TransportErrorCode int

const (
	TransportErrorNone          TransportErrorCode = 0 // 未分类
	TransportErrorConnectFailed TransportErrorCode = 1 // 连接建立失败
	TransportErrorWriteFailed   TransportErrorCode = 2 // 写入失败
	TransportErrorReadTimeout   TransportErrorCode = 3 // 读超时
	TransportErrorPeerClosed    TransportErrorCode = 4 // 对端关闭
	TransportErrorProtocol      TransportErrorCode = 5 // 协议错误
	TransportErrorPoolExhausted TransportErrorCode = 6 // 连接池耗尽
	TransportErrorNotConnected  TransportErrorCode = 7 // 连接未建立或已失效
)

// TransportErrorCodeName 返回错误码的可读名称（与 C++ 侧一致）。
func TransportErrorCodeName(code TransportErrorCode) string {
	switch code {
	case TransportErrorNone:
		return "none"
	case TransportErrorConnectFailed:
		return "connect_failed"
	case TransportErrorWriteFailed:
		return "write_failed"
	case TransportErrorReadTimeout:
		return "read_timeout"
	case TransportErrorPeerClosed:
		return "peer_closed"
	case TransportErrorProtocol:
		return "protocol_error"
	case TransportErrorPoolExhausted:
		return "pool_exhausted"
	case TransportErrorNotConnected:
		return "not_connected"
	default:
		return "unknown"
	}
}

// IsRetryableTransportError 判断某个传输错误是否值得重试。
func IsRetryableTransportError(code TransportErrorCode) bool {
	switch code {
	case TransportErrorReadTimeout, TransportErrorPeerClosed, TransportErrorPoolExhausted:
		return true
	default:
		return false
	}
}

// Result 表示一个操作结果，可以是成功值或错误。
// ok 字段跟踪结果是否为成功。
//
// Code 是传输层错误分类（与 C++ 侧 Error::code() 对应）；为零值时
// 表示未分类，调用方应回退到 Err 字符串判断。
type Result[T any] struct {
	Value T
	Err   string
	Code  TransportErrorCode
	ok    bool
}

// Ok 创建一个包含给定值的成功 Result。
func Ok[T any](value T) Result[T] {
	return Result[T]{Value: value, ok: true}
}

// Err 创建一个包含给定错误消息的失败 Result。
func Err[T any](err string) Result[T] {
	return Result[T]{Err: err}
}

// ErrCode 创建一个带分类码的失败 Result。
func ErrCode[T any](code TransportErrorCode, err string) Result[T] {
	return Result[T]{Err: err, Code: code}
}

// ErrBoolCode 是 ErrCode 在 BoolResult 上的便捷包装。
func ErrBoolCode(code TransportErrorCode, err string) BoolResult {
	return ErrCode[bool](code, err)
}

// HasValue 如果 Result 表示一个成功值则返回 true。
func (r Result[T]) HasValue() bool {
	return r.ok
}

// BoolResult 是用于布尔操作的 Result 别名。
type BoolResult = Result[bool]

// OkBool 创建一个成功的 BoolResult。
func OkBool(value bool) BoolResult {
	return Ok(value)
}

// ErrBool 创建一个失败的 BoolResult。
func ErrBool(err string) BoolResult {
	return Err[bool](err)
}
