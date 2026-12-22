// Package core implements the Tyke framework kernel.
//
// This file defines RequestMetadata, which extends MetadataBase with JSON
// serialization that separates known fields from custom header entries.
package core

import (
	"encoding/json"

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
func (r RequestMetadata) MarshalJSON() ([]byte, error) {
	raw := map[string]any{
		"module":       r.Module,
		"async_uuid":   r.AsyncUUID,
		"msg_uuid":     r.MsgUUID,
		"route":        r.Route,
		"content_type": r.ContentType,
		"timestamp":    r.Timestamp,
		"timeout":      r.Timeout,
		"topic":        r.Topic,
	}
	for k, v := range r.HeadersMap {
		if _, exists := raw[k]; !exists {
			raw[k] = v.Value()
		}
	}
	return json.Marshal(raw)
}

func (r *RequestMetadata) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.Module = jsonStringField(raw, "module")
	r.AsyncUUID = jsonStringField(raw, "async_uuid")
	r.MsgUUID = jsonStringField(raw, "msg_uuid")
	r.Route = jsonStringField(raw, "route")
	r.ContentType = jsonStringField(raw, "content_type")
	r.Timestamp = jsonStringField(raw, "timestamp")
	r.Timeout = jsonUint64Field(raw, "timeout")
	r.Topic = jsonStringField(raw, "topic")
	if r.HeadersMap == nil {
		r.HeadersMap = make(map[string]common.JsonValueHolder)
	}
	for k, v := range raw {
		if !isReservedMetadataKey(k) {
			r.HeadersMap[k] = common.JsonToVariant(v)
		}
	}
	return nil
}

// RequestMetadataKnownKeys lists the JSON keys that are reserved for known fields.
// Any keys not in this set are treated as custom header entries.
var requestMetadataKnownKeys = map[string]bool{
	"module": true, "async_uuid": true, "msg_uuid": true,
	"route": true, "content_type": true, "timestamp": true, "timeout": true, "topic": true,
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
