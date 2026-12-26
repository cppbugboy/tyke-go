// Package common 提供共享类型定义。
//
// 本文件定义了泛型 Result[T] 类型，这是一种 Rust 风格的结果类型，
// 表示一个成功的值或一个错误字符串。
package common

import (
	"errors"
	"fmt"
)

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

	// 以下与 C++ InternalErrorCode 的 8..21 对齐（不参与线上协议，只是
	// SDK 内部/对外失败分类）。保持 0..7 与 C++ TransportErrorCode 的数值
	// 一一对应，arch_guard.py 的 0..7 对齐检查不受影响。
	TransportErrorInvalidArgument TransportErrorCode = 8  // 调用方参数非法（重试无效）
	TransportErrorNotInitialized  TransportErrorCode = 9  // 组件尚未初始化
	TransportErrorAlreadyStarted  TransportErrorCode = 10 // 重复启动
	TransportErrorAlreadyStopped  TransportErrorCode = 11 // 已停止/正在停止
	TransportErrorTimeout         TransportErrorCode = 12 // 等待超时（非读超时）
	TransportErrorCanceled        TransportErrorCode = 13 // 被取消
	TransportErrorNotFound        TransportErrorCode = 14 // 目标不存在（客户端/路由/键）
	TransportErrorNotSupported    TransportErrorCode = 15 // 当前实现不支持
	TransportErrorVersionMismatch TransportErrorCode = 16 // 协议版本不兼容
	TransportErrorInternal        TransportErrorCode = 17 // 内部错误
	TransportErrorEncodeFailed    TransportErrorCode = 18 // 编码失败
	TransportErrorDecodeFailed    TransportErrorCode = 19 // 解码失败
	TransportErrorMessageTooLarge TransportErrorCode = 20 // 超出协议长度上限
	TransportErrorOverloaded      TransportErrorCode = 21 // 背压拒绝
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
	case TransportErrorInvalidArgument:
		return "invalid_argument"
	case TransportErrorNotInitialized:
		return "not_initialized"
	case TransportErrorAlreadyStarted:
		return "already_started"
	case TransportErrorAlreadyStopped:
		return "already_stopped"
	case TransportErrorTimeout:
		return "timeout"
	case TransportErrorCanceled:
		return "canceled"
	case TransportErrorNotFound:
		return "not_found"
	case TransportErrorNotSupported:
		return "not_supported"
	case TransportErrorVersionMismatch:
		return "version_mismatch"
	case TransportErrorInternal:
		return "internal"
	case TransportErrorEncodeFailed:
		return "encode_failed"
	case TransportErrorDecodeFailed:
		return "decode_failed"
	case TransportErrorMessageTooLarge:
		return "message_too_large"
	case TransportErrorOverloaded:
		return "overloaded"
	default:
		return "unknown"
	}
}

// IsRetryableTransportError 判断某个传输错误是否值得重试。
func IsRetryableTransportError(code TransportErrorCode) bool {
	switch code {
	case TransportErrorReadTimeout, TransportErrorPeerClosed, TransportErrorPoolExhausted,
		TransportErrorTimeout, TransportErrorCanceled, TransportErrorOverloaded:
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

// ErrBoolWithCode 将具有分类码的结果包装成带前缀的新错误：
// 保留底层机器可读分类（result.Code），仅在底层未分类时使用 fallback。
//
// 用于 SDK 封装层（IPCServer.Start/SendToClient、IPCConnection.Write 等）
// 不再把 NotConnected/Overloaded/MessageTooLarge 等分类改写为固定值。
func ErrBoolWithCode(result BoolResult, fallback TransportErrorCode, prefix string) BoolResult {
	if result.HasValue() {
		return OkBool(result.Value)
	}
	code := result.Code
	if code == TransportErrorNone {
		code = fallback
	}
	return ErrBoolCode(code, prefix+result.Err)
}

// CodedError 是带机器可读分类码的 error（用于返回 error 而非 Result 的入口，
// 如 Request.SendAsyncWithFuture、编码函数）。调用方可用 errors.As 或
// ErrorCodeOf 取回分类码；Error() 保持与旧版 fmt.Errorf 相同的纯文本。
type CodedError struct {
	Code    TransportErrorCode
	Message string
	cause   error
}

// NewCodedError 创建一个带分类码的错误。
func NewCodedError(code TransportErrorCode, msg string) *CodedError {
	return &CodedError{Code: code, Message: msg}
}

// NewCodedErrorf 创建一个带分类码与格式化文案的错误。
func NewCodedErrorf(code TransportErrorCode, format string, args ...any) *CodedError {
	return &CodedError{Code: code, Message: formatError(format, args...)}
}

// Error 返回错误文案（与旧版 fmt.Errorf 文本一致，不含分类码前缀）。
func (e *CodedError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Unwrap 返回底层原因（若有）。
func (e *CodedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// WithCause 附加底层原因并返回自身。
func (e *CodedError) WithCause(cause error) *CodedError {
	e.cause = cause
	return e
}

// ErrorCodeOf 从 error 链中提取分类码；未分类返回 TransportErrorNone。
func ErrorCodeOf(err error) TransportErrorCode {
	if err == nil {
		return TransportErrorNone
	}
	var coded *CodedError
	if errorsAs(err, &coded) && coded != nil {
		return coded.Code
	}
	return TransportErrorNone
}

// errorsAs / formatError 小包装，避免在多个文件重复导入别名。
func errorsAs(err error, target **CodedError) bool {
	return errors.As(err, target)
}

func formatError(format string, args ...any) string {
	if len(args) == 0 {
		return format
	}
	return fmt.Sprintf(format, args...)
}
