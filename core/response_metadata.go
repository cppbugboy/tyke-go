// Package core implements the Tyke framework kernel.
//
// This file defines ResponseMetadata, which extends MetadataBase with status/reason
// fields and JSON serialization for response messages.
package core

import (
	"encoding/json"
	"fmt"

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
//
// 保留键集合（请求 7 键 ∪ 响应 9 键）永远以已知字段为准。status 越界
// 或 header 值不在协议支持域内返回 EncodeFailed(18)。
func (r ResponseMetadata) MarshalJSON() ([]byte, error) {
	if !statusInRange(r.Status) {
		return nil, common.NewCodedErrorf(common.TransportErrorEncodeFailed,
			"metadata field \"status\" out of range [0, %d]: %d", uint64(0xFFFFFFFF), r.Status)
	}
	raw := make(map[string]json.RawMessage, 9+len(r.HeadersMap))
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
		{"reason", r.Reason},
	}
	for _, f := range strFields {
		enc, err := encodeMetadataStringField(f.key, f.val)
		if err != nil {
			return nil, err
		}
		raw[f.key] = enc
	}
	raw["timeout"] = json.RawMessage(fmt.Sprintf("%d", r.Timeout))
	raw["status"] = json.RawMessage(fmt.Sprintf("%d", r.Status))
	if err := addHeaderFields(raw, r.HeadersMap); err != nil {
		return nil, err
	}
	return json.Marshal(raw)
}

// UnmarshalJSON 解码元数据 JSON：严格校验已知字段类型/范围与数值域；
// 未知键按任意 JSON 值结构化保留；上一次解码留下的 headers 被整体替换。
func (r *ResponseMetadata) UnmarshalJSON(data []byte) error {
	raw, err := decodeMetadataObject(data)
	if err != nil {
		return err
	}
	var module, asyncUUID, msgUUID, route, contentType, timestamp, reason string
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
	var status int64
	if status, err = strictJSONInt64Field(raw, "status", 0, 0xFFFFFFFF); err != nil {
		return err
	}
	if reason, err = strictJSONStringField(raw, "reason"); err != nil {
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
	r.Status = int(status)
	r.Reason = reason
	r.HeadersMap = headers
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
	"content_type": true, "timestamp": true, "timeout": true, "status": true, "reason": true,
}

// FromJsonString 从 JSON 字符串解码元数据。
func (r *ResponseMetadata) FromJsonString(jsonStr string) error {
	return json.Unmarshal([]byte(jsonStr), r)
}
