// Package core implements the Tyke framework kernel.
//
// This file provides wire-format encoding and decoding for Request and Response
// objects using the Tyke protocol header + JSON metadata + raw content layout.
package core

import (
	"encoding/binary"
	"encoding/json"
	"fmt"

	"tyke-go/common"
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
		return nil, fmt.Errorf("metadata serialization failed: %w", err)
	}
	return encodeCommon(&request.protocolHeader, string(metadataBytes), request.content)
}

// encodeResponse marshals response metadata to JSON and delegates to encodeCommon.
func encodeResponse(response *Response) ([]byte, error) {
	metadataBytes, err := json.Marshal(&response.metadata)
	if err != nil {
		return nil, fmt.Errorf("metadata serialization failed: %w", err)
	}
	return encodeCommon(&response.protocolHeader, string(metadataBytes), response.content)
}

// encodeCommon builds a complete Tyke protocol frame: [header][metadata bytes][content bytes].
// All integer fields are little-endian.
func encodeCommon(ph *common.ProtocolHeader, metadataString string, content []byte) ([]byte, error) {
	metaBytes := []byte(metadataString)
	contentBytes := content

	// 编码侧必须与解码侧同口径做容量校验（与 C++ DataProc::Encode 对齐）。
	const maxMetaLen = 256 * 1024
	const maxContentLen = 1024 * 1024
	const maxMessageLen = 1024 * 1024
	if len(metaBytes) > maxMetaLen {
		return nil, fmt.Errorf("metadata exceeds protocol limit (256KiB): %d bytes", len(metaBytes))
	}
	if len(contentBytes) > maxContentLen {
		return nil, fmt.Errorf("content exceeds protocol limit (1MiB): %d bytes", len(contentBytes))
	}
	if common.ProtocolHeaderSize+len(metaBytes)+len(contentBytes) > maxMessageLen {
		return nil, fmt.Errorf("message exceeds protocol limit (1MiB including header and metadata): %d bytes",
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
	setContent([]byte)
}

func (r *Request) setProtocolHeader(ph common.ProtocolHeader) { r.protocolHeader = ph }
func (r *Request) setMetadataFromJson(s string) error         { return r.metadata.FromJsonString(s) }
func (r *Request) setContent(c []byte)                        { r.content = c }

func (r *Response) setProtocolHeader(ph common.ProtocolHeader) { r.protocolHeader = ph }
func (r *Response) setMetadataFromJson(s string) error         { return r.metadata.FromJsonString(s) }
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
	vecSize := uint32(len(dataVec))
	headerSize := uint32(common.ProtocolHeaderSize)

	if vecSize < headerSize {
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

	if ph.Magic != common.ProtocolMagic {
		common.LogError("Protocol magic mismatch")
		// 报头非法:已消耗 headerSize 字节,让调用方丢弃报头而非死等。
		*dataSize = headerSize
		return false
	}

	if peerVersion := ph.Reserved[0]; !common.AcceptableProtocolVersion(peerVersion) {
		common.LogError("Protocol version mismatch", "peer", peerVersion, "local", common.ProtocolVersion)
		// 头部已完整且版本明确不兼容：整帧作废。
		*dataSize = headerSize + ph.MetadataLen + ph.ContentLen
		return false
	}

	metaLen := ph.MetadataLen
	contLen := ph.ContentLen

	const maxMetadataLen uint32 = 256 * 1024     // 256KB
	const maxContentLen uint32 = 1 * 1024 * 1024 // 1MB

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

	if vecSize < headerSize+metaLen+contLen {
		// 数据不完整:等待更多字节(dataSize 保持 0)。
		common.LogDebug("Data incomplete", "expected", headerSize+metaLen+contLen, "got", vecSize)
		return false
	}

	if metaLen > 0 {
		metaStr := string(dataVec[headerSize : headerSize+metaLen])
		if err := msg.setMetadataFromJson(metaStr); err != nil {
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
	}

	*dataSize = headerSize + metaLen + contLen
	msg.setProtocolHeader(ph)

	common.LogDebug("Decode completed", "header", headerSize, "metadata", metaLen, "content", contLen, "total", *dataSize)
	return true
}
