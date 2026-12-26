// Package core implements the Tyke framework kernel.
//
// This file provides wire-format encoding and decoding for Request and Response
// objects using the Tyke protocol header + JSON metadata + raw content layout.
package core

import (
	"encoding/binary"
	"encoding/json"
	"unicode/utf8"

	"github.com/cppbugboy/tyke-go/common"
)

// EncodeRequest serializes a Request into the Tyke wire format.
func EncodeRequest(request *Request) ([]byte, error) {
	common.LogDebug("Encoding request", "route", request.GetRoute())
	return encodeRequest(request)
}

// DecodeRequest deserializes a byte slice into a Request. On success, dataSize is set
// to the number of bytes consumed.
func DecodeRequest(dataVec []byte, request *Request, dataSize *uint32) bool {
	common.LogDebug("Decoding request", "size", len(dataVec))
	return decode(dataVec, request, dataSize)
}

// EncodeResponse serializes a Response into the Tyke wire format.
func EncodeResponse(response *Response) ([]byte, error) {
	common.LogDebug("Encoding response", "route", response.GetRoute())
	return encodeResponse(response)
}

// DecodeResponse deserializes a byte slice into a Response. On success, dataSize is set
// to the number of bytes consumed.
func DecodeResponse(dataVec []byte, response *Response, dataSize *uint32) bool {
	common.LogDebug("Decoding response", "size", len(dataVec))
	return decode(dataVec, response, dataSize)
}

// encodeRequest marshals request metadata to JSON and delegates to encodeCommon.
func encodeRequest(request *Request) ([]byte, error) {
	metadataBytes, err := json.Marshal(&request.metadata)
	if err != nil {
		return nil, common.NewCodedErrorf(common.TransportErrorEncodeFailed,
			"metadata serialization failed: %v", err).WithCause(err)
	}
	return encodeCommon(&request.protocolHeader, string(metadataBytes), request.content)
}

// encodeResponseLocked 与 encodeResponse 等价，但要求调用方已持有 response.mu。
//
// Response.Send / SendAsync 需要"持锁 → 判定 isSend → 编码 → 发送"整体原子，
// 因此不能再走会重复加锁的公开入口。
func encodeResponseLocked(response *Response) ([]byte, error) {
	metadataBytes, err := json.Marshal(&response.metadata)
	if err != nil {
		return nil, common.NewCodedErrorf(common.TransportErrorEncodeFailed,
			"metadata serialization failed: %v", err).WithCause(err)
	}
	return encodeCommon(&response.protocolHeader, string(metadataBytes), response.content)
}

// encodeResponse marshals response metadata to JSON and delegates to encodeCommon.
func encodeResponse(response *Response) ([]byte, error) {
	metadataBytes, err := json.Marshal(&response.metadata)
	if err != nil {
		return nil, common.NewCodedErrorf(common.TransportErrorEncodeFailed,
			"metadata serialization failed: %v", err).WithCause(err)
	}
	return encodeCommon(&response.protocolHeader, string(metadataBytes), response.content)
}

// encodeCommon builds a complete Tyke protocol frame: [header][metadata bytes][content bytes].
// All integer fields are little-endian.
func encodeCommon(ph *common.ProtocolHeader, metadataString string, content []byte) ([]byte, error) {
	metaBytes := []byte(metadataString)
	contentBytes := content

	// 编码侧必须与解码侧同口径做容量校验（与 C++ DataProc::Encode 对齐）。
	// 上限统一来自 common 包，避免与 ipc 层的定义各写一份。
	if len(metaBytes) > common.MaxMetadataLen {
		return nil, common.NewCodedErrorf(common.TransportErrorMessageTooLarge,
			"metadata exceeds protocol limit (256KiB): %d bytes", len(metaBytes))
	}
	if len(contentBytes) > common.MaxContentLen {
		return nil, common.NewCodedErrorf(common.TransportErrorMessageTooLarge,
			"content exceeds protocol limit (1MiB): %d bytes", len(contentBytes))
	}
	if common.ProtocolHeaderSize+len(metaBytes)+len(contentBytes) > common.MaxMessageLen {
		return nil, common.NewCodedErrorf(common.TransportErrorMessageTooLarge,
			"message exceeds protocol limit (1MiB including header and metadata): %d bytes",
			common.ProtocolHeaderSize+len(metaBytes)+len(contentBytes))
	}

	headerSize := uint32(common.ProtocolHeaderSize)
	metaSize := uint32(len(metaBytes))
	contentSize := uint32(len(contentBytes))
	totalSize := headerSize + metaSize + contentSize

	ph.MetadataLen = metaSize
	ph.ContentLen = contentSize

	dataVec := make([]byte, totalSize)

	offset := uint32(0)
	copy(dataVec[offset:offset+4], ph.Magic[:])
	offset += 4
	binary.LittleEndian.PutUint32(dataVec[offset:], uint32(ph.MsgType))
	offset += 4
	ph.Reserved[0] = common.ProtocolVersion
	for i := 0; i < 3; i++ {
		binary.LittleEndian.PutUint32(dataVec[offset:], ph.Reserved[i])
		offset += 4
	}
	binary.LittleEndian.PutUint32(dataVec[offset:], ph.MetadataLen)
	offset += 4
	binary.LittleEndian.PutUint32(dataVec[offset:], ph.ContentLen)
	offset += 4

	if metaSize > 0 {
		copy(dataVec[headerSize:], metaBytes)
	}
	if contentSize > 0 {
		copy(dataVec[headerSize+metaSize:], contentBytes)
	}

	common.LogDebug("Encode completed", "header", headerSize, "metadata", metaSize, "content", contentSize, "total", totalSize)
	return dataVec, nil
}

type decodable interface {
	setProtocolHeader(common.ProtocolHeader)
	setMetadataFromJson(string) error
	clearMetadata()
	setContent([]byte)
}

func (r *Request) setProtocolHeader(ph common.ProtocolHeader) { r.protocolHeader = ph }
func (r *Request) setMetadataFromJson(s string) error         { return r.metadata.FromJsonString(s) }
func (r *Request) clearMetadata()                             { r.metadata = NewRequestMetadata() }
func (r *Request) setContent(c []byte)                        { r.content = c }

func (r *Response) setProtocolHeader(ph common.ProtocolHeader) { r.protocolHeader = ph }
func (r *Response) setMetadataFromJson(s string) error         { return r.metadata.FromJsonString(s) }
func (r *Response) clearMetadata()                             { r.metadata = NewResponseMetadata() }
func (r *Response) setContent(c []byte)                        { r.content = c }

// decode parses a byte slice into a decodable message (Request or Response).
// It validates magic, length fields, and handles integer overflow checks.
//
// 返回值 + dataSize 的语义约定:
//   - 返回 true  : 解码成功,dataSize = header+metadata+content 已消费字节数。
//   - 返回 false : 解码失败。此时 dataSize 表示"数据已确定无效,至少应丢弃这么多字节":
//   - 若报头长度字段已成功解析(数据长度足够),dataSize = header+meta+content(整帧丢弃);
//   - 若只是数据不完整(字节数不足),dataSize = 0(应等待更多数据)。
//     调用方可据此区分"需要更多数据"与"无效数据应丢弃",避免坏数据导致的死等
func decode(dataVec []byte, msg decodable, dataSize *uint32) bool {
	*dataSize = 0
	vecSize := uint64(len(dataVec))
	headerSize := uint32(common.ProtocolHeaderSize)

	if vecSize < uint64(headerSize) {
		common.LogError("Data too short for header", "expected", headerSize, "got", vecSize)
		return false
	}

	var ph common.ProtocolHeader
	offset := uint32(0)
	copy(ph.Magic[:], dataVec[offset:offset+4])
	offset += 4
	ph.MsgType = common.MessageType(binary.LittleEndian.Uint32(dataVec[offset:]))
	offset += 4
	for i := 0; i < 3; i++ {
		ph.Reserved[i] = binary.LittleEndian.Uint32(dataVec[offset:])
		offset += 4
	}
	ph.MetadataLen = binary.LittleEndian.Uint32(dataVec[offset:])
	offset += 4
	ph.ContentLen = binary.LittleEndian.Uint32(dataVec[offset:])
	offset += 4

	if ph.Magic != common.ProtocolMagic() {
		common.LogError("Protocol magic mismatch")
		// 报头非法:已消耗 headerSize 字节,让调用方丢弃报头而非死等。
		*dataSize = headerSize
		return false
	}

	if peerVersion := ph.Reserved[0]; !common.AcceptableProtocolVersion(peerVersion) {
		common.LogError("Protocol version mismatch", "peer", peerVersion, "local", common.ProtocolVersion)
		// 头部已完整且版本明确不兼容：整帧作废。
		//
		// 但声明长度来自**不可信输入**，可能远大于实际缓冲区（甚至溢出
		// uint32）。契约要求 dataSize ≤ len(dataVec)，因此这里按实际可用
		// 字节截断：已收到的这段数据属于一个无法解析的版本，只能整体丢弃，
		// 不能返回一个大于缓冲区的"应丢弃字节数"让调用方越界。
		if declared := uint64(headerSize) + uint64(ph.MetadataLen) + uint64(ph.ContentLen); declared > vecSize {
			*dataSize = uint32(vecSize)
		} else {
			*dataSize = uint32(declared)
		}
		return false
	}

	metaLen := ph.MetadataLen
	contLen := ph.ContentLen

	const maxMetadataLen = uint32(common.MaxMetadataLen) // 256KiB
	const maxContentLen = uint32(common.MaxContentLen)   // 1MiB

	if metaLen > maxMetadataLen {
		common.LogError("Metadata length exceeds limit", "len", metaLen, "max", maxMetadataLen)
		// 长度字段非法:数据已确认无效,丢弃整帧。
		*dataSize = headerSize
		return false
	}

	if contLen > maxContentLen {
		common.LogError("Content length exceeds limit", "len", contLen, "max", maxContentLen)
		*dataSize = headerSize
		return false
	}

	// Guard against integer overflow when adding metaLen and contLen.
	if uint64(metaLen)+uint64(contLen) > uint64(^uint32(0)) {
		common.LogError("Metadata + content length overflow", "meta", metaLen, "content", contLen)
		*dataSize = headerSize
		return false
	}

	// 逻辑消息总长（28B 头 + metadata + content）不得超过 MaxMessageLen。
	// 与编码侧同一口径：用 64 位算术先校验边界，再判断完整性/分配内存。
	totalLen := uint64(headerSize) + uint64(metaLen) + uint64(contLen)
	if totalLen > uint64(common.MaxMessageLen) {
		common.LogError("Message length exceeds limit", "len", totalLen, "max", common.MaxMessageLen)
		*dataSize = headerSize
		return false
	}

	if vecSize < totalLen {
		// 数据不完整:等待更多字节(dataSize 保持 0)。
		common.LogDebug("Data incomplete", "expected", totalLen, "got", vecSize)
		return false
	}

	if metaLen == 0 {
		// 空元数据：替换为空的默认元数据，不得残留上一次解码的字段/headers，
		// 也不得残留上一次的内容（§6.1 "重新解码的陈旧状态"）。
		msg.clearMetadata()
	}

	if metaLen > 0 {
		metaBytes := dataVec[headerSize : headerSize+metaLen]
		// 元数据是 JSON 文本，必须是合法 UTF-8（RFC 8259 §8.1）。
		//
		// 为什么必须显式校验：Go 的 encoding/json 会把字符串里的非法字节
		// **静默替换成 U+FFFD** 而不报错，而 C++（nlohmann）与 Rust（serde_json）
		// 都会拒收。不校验的话，同一份 wire 数据会在 Go 服务端被接受、
		// 在 C++/Rust 服务端被断连——三语言契约出现分歧。
		// 复现与回归：tyke-cpp/tests/wire/cases.json 的 meta_invalid_utf8。
		if !utf8.Valid(metaBytes) {
			common.LogError("Metadata is not valid UTF-8", "len", metaLen)
			*dataSize = headerSize + metaLen + contLen
			return false
		}
		if err := msg.setMetadataFromJson(string(metaBytes)); err != nil {
			common.LogError("Metadata deserialization failed", "error", err)
			// 元数据已完整但 JSON 解析失败:数据确定无效,丢弃整帧而非死等。
			// 语义与 C++ 端 DataProc::Decode 一致:
			// 长度字段均已校验且帧数据完整,此时 dataSize 必须 >0,
			// 调用方据此判定"无效数据,丢弃",而非"数据不完整,继续等待"。
			*dataSize = headerSize + metaLen + contLen
			return false
		}
	}

	if contLen > 0 {
		contentStart := headerSize + metaLen
		content := make([]byte, contLen)
		copy(content, dataVec[contentStart:contentStart+contLen])
		msg.setContent(content)
	} else {
		msg.setContent(nil)
	}

	*dataSize = uint32(totalLen)
	msg.setProtocolHeader(ph)

	common.LogDebug("Decode completed", "header", headerSize, "metadata", metaLen, "content", contLen, "total", *dataSize)
	return true
}
