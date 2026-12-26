// Package core implements the Tyke framework kernel.
//
// This file defines RequestMetadata, which extends MetadataBase with JSON
// serialization that separates known fields from custom header entries.
package core

import (
	"encoding/json"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/cppbugboy/tyke-go/common"
)

// RequestMetadata holds the metadata fields for an outgoing request.
type RequestMetadata struct {
	MetadataBase
}

// NewRequestMetadata creates a new RequestMetadata with an initialized MetadataBase.
func NewRequestMetadata() RequestMetadata {
	return RequestMetadata{MetadataBase: NewMetadataBase()}
}

// MarshalJSON 将元数据编码为协议要求的 JSON（含自定义 headers）。
//
// 保留键集合（请求 7 键 ∪ 响应 9 键）永远以已知字段为准，headers 中的
// 同名键不会被写出（PROTOCOL.md §6.1）。不在协议支持域内的 header 值
// （非有限浮点、越界数、非法 UTF-8 字符串）返回 EncodeFailed(18)。
func (r RequestMetadata) MarshalJSON() ([]byte, error) {
	raw := make(map[string]json.RawMessage, 7+len(r.HeadersMap))
	strFields := []struct {
		key string
		val string
	}{
		{"module", r.Module},
		{"async_uuid", r.AsyncUUID},
		{"msg_uuid", r.MsgUUID},
		{"route", r.Route},
		{"content_type", r.ContentType},
		{"timestamp", r.Timestamp},
	}
	for _, f := range strFields {
		enc, err := encodeMetadataStringField(f.key, f.val)
		if err != nil {
			return nil, err
		}
		raw[f.key] = enc
	}
	raw["timeout"] = json.RawMessage(fmt.Sprintf("%d", r.Timeout))
	if err := addHeaderFields(raw, r.HeadersMap); err != nil {
		return nil, err
	}
	return json.Marshal(raw)
}

// UnmarshalJSON 解码元数据 JSON：严格校验已知字段类型/范围与数值域；
// 未知键按任意 JSON 值结构化保留；上一次解码留下的 headers 被整体替换。
func (r *RequestMetadata) UnmarshalJSON(data []byte) error {
	raw, err := decodeMetadataObject(data)
	if err != nil {
		return err
	}
	var module, asyncUUID, msgUUID, route, contentType, timestamp string
	if module, err = strictJSONStringField(raw, "module"); err != nil {
		return err
	}
	if asyncUUID, err = strictJSONStringField(raw, "async_uuid"); err != nil {
		return err
	}
	if msgUUID, err = strictJSONStringField(raw, "msg_uuid"); err != nil {
		return err
	}
	if route, err = strictJSONStringField(raw, "route"); err != nil {
		return err
	}
	if contentType, err = strictJSONStringField(raw, "content_type"); err != nil {
		return err
	}
	if timestamp, err = strictJSONStringField(raw, "timestamp"); err != nil {
		return err
	}
	var timeout uint64
	if timeout, err = strictJSONUint64Field(raw, "timeout"); err != nil {
		return err
	}
	headers, err := decodeHeaderFields(raw)
	if err != nil {
		return err
	}

	r.Module = module
	r.AsyncUUID = asyncUUID
	r.MsgUUID = msgUUID
	r.Route = route
	r.ContentType = contentType
	r.Timestamp = timestamp
	r.Timeout = timeout
	r.HeadersMap = headers
	return nil
}

// encodeMetadataStringField validates and encodes a known string field.
func encodeMetadataStringField(key, val string) (json.RawMessage, error) {
	if !utf8.ValidString(val) {
		return nil, common.NewCodedErrorf(common.TransportErrorEncodeFailed,
			"metadata field %q is not valid UTF-8", key)
	}
	b, err := json.Marshal(val)
	if err != nil {
		return nil, common.NewCodedErrorf(common.TransportErrorEncodeFailed,
			"metadata field %q encode failed: %v", key, err)
	}
	return b, nil
}

// addHeaderFields encodes custom headers into raw, skipping the reserved key
// union (request 7 ∪ response 9) so reserved keys never leak into headers.
func addHeaderFields(raw map[string]json.RawMessage, headers map[string]common.JsonValueHolder) error {
	for k, v := range headers {
		if !utf8.ValidString(k) {
			return common.NewCodedErrorf(common.TransportErrorEncodeFailed,
				"metadata key is not valid UTF-8: %q", k)
		}
		if isReservedMetadataKey(k) {
			continue
		}
		if _, exists := raw[k]; exists {
			continue
		}
		enc, err := v.EncodeJSON()
		if err != nil {
			return common.NewCodedErrorf(common.TransportErrorEncodeFailed,
				"metadata value for key %q is not representable on the wire: %v", k, err)
		}
		raw[k] = enc
	}
	return nil
}

// decodeHeaderFields parses every non-reserved key into a fresh header map.
func decodeHeaderFields(raw map[string]json.RawMessage) (map[string]common.JsonValueHolder, error) {
	headers := make(map[string]common.JsonValueHolder)
	for k, v := range raw {
		if isReservedMetadataKey(k) {
			continue
		}
		holder, err := common.ParseJsonValue(v)
		if err != nil {
			return nil, fmt.Errorf("metadata header %q: %v", k, err)
		}
		headers[k] = holder
	}
	return headers, nil
}

// RequestMetadataKnownKeys lists the JSON keys that are reserved for known fields.
// Any keys not in this set are treated as custom header entries.
var requestMetadataKnownKeys = map[string]bool{
	"module": true, "async_uuid": true, "msg_uuid": true,
	"route": true, "content_type": true, "timestamp": true, "timeout": true,
}

// FromJsonString 从 JSON 字符串解码元数据。
func (r *RequestMetadata) FromJsonString(jsonStr string) error {
	return json.Unmarshal([]byte(jsonStr), r)
}

// isReservedMetadataKey 判断某个键是否属于"已知保留字段"。
//
// 保留集合不导出：它决定元数据里哪些键走已知字段解析、哪些进 headers。
// 运行期改写会让编解码两侧对同一消息产生不同理解。
func isReservedMetadataKey(key string) bool {
	return requestMetadataKnownKeys[key] || responseMetadataKnownKeys[key]
}

// clampStatusForEncode validates a response status value against the wire
// range [0, 2^32-1].
func statusInRange(status int) bool {
	return status >= 0 && int64(status) <= math.MaxUint32
}
