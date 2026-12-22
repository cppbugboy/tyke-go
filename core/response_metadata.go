// Package core implements the Tyke framework kernel.
//
// This file defines ResponseMetadata, which extends MetadataBase with status/reason
// fields and JSON serialization for response messages.
package core

import (
	"encoding/json"

	"github.com/cppbugboy/tyke-go/common"
)

// ResponseMetadata holds the metadata fields for an outgoing response, including
// status code and reason string.
type ResponseMetadata struct {
	MetadataBase
	Status int    `json:"status"`
	Reason string `json:"reason"`
}

// NewResponseMetadata creates a new ResponseMetadata with an initialized MetadataBase.
func NewResponseMetadata() ResponseMetadata {
	return ResponseMetadata{MetadataBase: NewMetadataBase()}
}

// MarshalJSON 将元数据编码为协议要求的 JSON（含自定义 headers）。
func (r ResponseMetadata) MarshalJSON() ([]byte, error) {
	raw := map[string]any{
		"module":       r.Module,
		"async_uuid":   r.AsyncUUID,
		"msg_uuid":     r.MsgUUID,
		"route":        r.Route,
		"content_type": r.ContentType,
		"timestamp":    r.Timestamp,
		"timeout":      r.Timeout,
		"status":       r.Status,
		"reason":       r.Reason,
		"topic":        r.Topic,
	}
	for k, v := range r.HeadersMap {
		if _, exists := raw[k]; !exists {
			raw[k] = v.Value()
		}
	}
	return json.Marshal(raw)
}

func (r *ResponseMetadata) UnmarshalJSON(data []byte) error {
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
	r.Status = jsonIntField(raw, "status")
	r.Reason = jsonStringField(raw, "reason")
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

// GetStatus 返回响应状态码。
func (r *ResponseMetadata) GetStatus() int {
	return r.Status
}

// SetStatus 设置响应状态码，并返回 r 以支持链式调用。
func (r *ResponseMetadata) SetStatus(status int) *ResponseMetadata {
	r.Status = status
	return r
}

// GetReason 返回状态原因文本。
func (r *ResponseMetadata) GetReason() string {
	return r.Reason
}

// SetReason 设置状态原因文本，并返回 r 以支持链式调用。
func (r *ResponseMetadata) SetReason(reason string) *ResponseMetadata {
	r.Reason = reason
	return r
}

// ResponseMetadataKnownKeys lists the JSON keys that are reserved for known fields.
var responseMetadataKnownKeys = map[string]bool{
	"module": true, "async_uuid": true, "msg_uuid": true, "route": true,
	"content_type": true, "timestamp": true, "timeout": true, "status": true, "reason": true, "topic": true,
}

// FromJsonString 从 JSON 字符串解码元数据。
func (r *ResponseMetadata) FromJsonString(jsonStr string) error {
	return json.Unmarshal([]byte(jsonStr), r)
}
