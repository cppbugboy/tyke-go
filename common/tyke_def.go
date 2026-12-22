// Package common 提供 Tyke 框架中使用的共享类型定义、常量和工具函数。
//
// 本文件定义核心 IPC 协议常量、内容/消息类型枚举以及协议头结构体。
package common

import "sync"

const (
	// DefaultTimeoutMs 默认请求超时时间（毫秒）。
	DefaultTimeoutMs = 5000
	// DefaultBufferSize 是通用 I/O 缓冲的参考大小（字节）。
	//
	// 服务端读取缓冲实际由 ServerOptions.ReadChunkSize（默认 64 KiB）决定。
	DefaultBufferSize = 4096
	// DefaultThreadPoolSize 默认工作协程数量。
	DefaultThreadPoolSize = 4
	// ProtocolHeaderSize Tyke 协议头的固定字节大小。
	ProtocolHeaderSize = 28

	// DefaultStubTimeoutMs 请求存根（func/future）的默认超时时间。
	DefaultStubTimeoutMs = 30000

	// ProtocolVersion 是当前线协议版本，写入 ProtocolHeader.Reserved[0]。
	//
	// 策略与 C++ 侧 tyke::kProtocolVersion 严格一致：
	//   - 编码侧一律写 ProtocolVersion；
	//   - 解码侧要求对端版本**严格等于** ProtocolVersion，否则整帧拒绝。
	//
	// 不再接受未版本化的旧对端（0）：跨版本互通需要双方都升级到当前协议。
	ProtocolVersion = 1
)

// ProtocolMagic 是 Tyke 协议的魔数 ("TYKE")。
//
// 用常量语义（返回副本）而不是可写全局：线协议魔数被任何包在运行期改写，
// 会让所有连接瞬间失配。C++ 侧是 constexpr。
var protocolMagic = [4]byte{'T', 'Y', 'K', 'E'}

// ProtocolMagic 返回协议魔数的副本。
func ProtocolMagic() [4]byte { return protocolMagic }

// ModuleName 是当前模块名称，通过 core.SetModuleName 设置。
//
// 读写必须走 SetModuleName / GetModuleName，否则并发发送与 SetModuleName
// 之间会构成数据竞争。语义上它应在启动期设置一次，之后只读。
var (
	moduleNameMu sync.RWMutex
	moduleName   string
)

// SetModuleName 设置进程级模块名（线程安全）。
func SetModuleName(name string) {
	moduleNameMu.Lock()
	moduleName = name
	moduleNameMu.Unlock()
}

// GetModuleName 读取进程级模块名（线程安全）。未设置时返回空串。
func GetModuleName() string {
	moduleNameMu.RLock()
	defer moduleNameMu.RUnlock()
	return moduleName
}

// StatusCode 表示请求/响应状态码。
type StatusCode int

const (
	StatusNone          StatusCode = 0
	StatusSuccess       StatusCode = 1
	StatusFailure       StatusCode = 2
	StatusTimeout       StatusCode = 3
	StatusContentError  StatusCode = 4
	StatusRouteError    StatusCode = 5
	StatusInternalError StatusCode = 6

	StatusInvalidArgument  StatusCode = 7  // 参数非法（调用方错误，重试无效）
	StatusPeerDisconnected StatusCode = 8  // 对端断开/连接已关闭（可重试）
	StatusAccessDenied     StatusCode = 9  // 无权限（策略拒绝）
	StatusVersionMismatch  StatusCode = 10 // 协议版本不兼容
	StatusOverloaded       StatusCode = 11 // 背压拒绝（可延后重试）
	StatusNotSupported     StatusCode = 12 // 当前实现不支持该操作
)

// 编号从 0 起连续，新增成员一律追加在末尾。数值是线上契约：
// 任何改动都必须在两个实现与 PROTOCOL.md 中同步（arch_guard.py 会校验）。

// IsRetryableStatus 判断状态码是否属于"可重试"类别
func IsRetryableStatus(status StatusCode) bool {
	switch status {
	case StatusTimeout, StatusPeerDisconnected, StatusOverloaded:
		return true
	default:
		return false
	}
}

// StatusCodeName 返回状态码的可读名称
func StatusCodeName(status StatusCode) string {
	switch status {
	case StatusNone:
		return "none"
	case StatusSuccess:
		return "success"
	case StatusFailure:
		return "failure"
	case StatusTimeout:
		return "timeout"
	case StatusContentError:
		return "content_error"
	case StatusRouteError:
		return "route_error"
	case StatusInternalError:
		return "internal_error"
	case StatusInvalidArgument:
		return "invalid_argument"
	case StatusPeerDisconnected:
		return "peer_disconnected"
	case StatusAccessDenied:
		return "access_denied"
	case StatusVersionMismatch:
		return "version_mismatch"
	case StatusOverloaded:
		return "overloaded"
	case StatusNotSupported:
		return "not_supported"
	default:
		return "unknown"
	}
}

// AcceptableProtocolVersion 判断对端声明的版本是否可接受
// 仅接受与当前协议完全相同的版本。
func AcceptableProtocolVersion(peerVersion uint32) bool {
	return peerVersion == ProtocolVersion
}

// ContentType 定义消息内容的编码格式。
type ContentType int

const (
	ContentTypeText   ContentType = iota // 纯文本
	ContentTypeJson                      // JSON 编码
	ContentTypeBinary                    // 原始二进制
)

// StringToContentType 与 ContentTypeString 是内容类型的双向映射。
//
// 对外只暴露查询函数（见 ContentTypeString / ParseContentType），底层表
// 不导出：内容类型属于线协议的一部分，运行期改写会让两端解析结果不一致。
var contentTypeToString = map[ContentType]string{
	ContentTypeText:   "text",
	ContentTypeJson:   "json",
	ContentTypeBinary: "binary",
}

var stringToContentType = map[string]ContentType{
	"text":   ContentTypeText,
	"json":   ContentTypeJson,
	"binary": ContentTypeBinary,
}

// MessageType 定义 IPC 消息类型枚举。它区分同步请求、
// 异步变体（发后即忘、回调、Future）及其对应的响应类型，
// 以及发布/订阅扩展（Subscribe/Unsubscribe/Publish/Event）。
type MessageType uint32

const (
	MessageTypeNone                MessageType = 0
	MessageTypeRequest             MessageType = 1
	MessageTypeRequestAsync        MessageType = 2
	MessageTypeRequestAsyncFunc    MessageType = 3
	MessageTypeRequestAsyncFuture  MessageType = 4
	MessageTypeResponse            MessageType = 5
	MessageTypeResponseAsync       MessageType = 6
	MessageTypeResponseAsyncFunc   MessageType = 7
	MessageTypeResponseAsyncFuture MessageType = 8
	// 发布/订阅扩展（与 C++ 端 MessageType 严格同步）。
	MessageTypeSubscribe   MessageType = 9
	MessageTypeUnsubscribe MessageType = 10
	MessageTypePublish     MessageType = 11
	MessageTypeEvent       MessageType = 12
)

// ProtocolHeader 是固定大小的 Tyke IPC 协议头（28 字节）。
// 包含魔数、消息类型、保留字段以及后续
// 元数据和内容部分的字节长度。
type ProtocolHeader struct {
	Magic       [4]byte     // 协议魔数，必须等于 ProtocolMagic
	MsgType     MessageType // 消息类型（请求、响应等）
	Reserved    [3]uint32
	MetadataLen uint32 // JSON 元数据部分的字节长度
	ContentLen  uint32 // 内容/载荷部分的字节长度
}

// ContentTypeString 返回内容类型的线协议字符串（text/json/binary）。
func ContentTypeString(ct ContentType) string {
	return contentTypeToString[ct]
}

// IsKnownContentType 判断字符串是否属于协议允许的内容类型（text / json / binary）。
//
// 空串视为"未指定"，返回 true：元数据里没有声明内容类型不影响解码。
// ParseContentType 对未知值会回落到 Text，因此**不能**用它判断合法性——
// 这个函数才是判断入口。
func IsKnownContentType(s string) bool {
	if s == "" {
		return true
	}
	_, ok := stringToContentType[s]
	return ok
}

// TryParseContentType 把线协议字符串解析为 ContentType，并报告是否命中。
//
// 与 ParseContentType 的区别只在**失败的表达方式**：这里用第二个返回值，
// 而不是悄悄给一个兜底值。需要自己决定"未知/空该怎么处理"的调用方
// （例如发布路径要把未知类型按 binary 交付，与 C++ 侧一致）应当用本函数：
//
//	ct := common.ContentTypeBinary // 默认：未知按二进制交付
//	if parsed, ok := common.TryParseContentType(s); ok {
//	    ct = parsed
//	}
//
// 注意空串与未知值都返回 ok == false（空串表示"未指定"，是否视为合法由
// 调用方用 IsKnownContentType 自行判断）。
func TryParseContentType(s string) (ContentType, bool) {
	ct, ok := stringToContentType[s]
	return ct, ok
}

// ParseContentType 把线协议字符串解析为 ContentType。
//
// 未知值回落 Text（与既有行为一致）。回落是**预期的宽松行为**，不是
// "解析失败"——要区分两者请用 TryParseContentType。
func ParseContentType(s string) ContentType {
	if ct, ok := TryParseContentType(s); ok {
		return ct
	}
	return ContentTypeText
}
