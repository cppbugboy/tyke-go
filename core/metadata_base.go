// Package core implements the Tyke framework kernel.
//
// This file defines MetadataBase, the common metadata fields shared by both
// RequestMetadata and ResponseMetadata, along with JSON helper functions.
package core

import (
	"encoding/json"

	"github.com/cppbugboy/tyke-go/common"
)

// MetadataBase provides the common metadata fields and accessor methods for
// both request and response metadata: module, route, message UUID, content type,
// async UUID, timestamp, timeout, and a custom header map.
type MetadataBase struct {
	Module      string                            `json:"module"`
	AsyncUUID   string                            `json:"async_uuid"`
	MsgUUID     string                            `json:"msg_uuid"`
	Route       string                            `json:"route"`
	ContentType string                            `json:"content_type"`
	Timestamp   string                            `json:"timestamp"`
	Timeout     uint64                            `json:"timeout"`
	Topic       string                            `json:"topic"`
	HeadersMap  map[string]common.JsonValueHolder `json:"-"`
}

// NewMetadataBase creates a MetadataBase with an initialized headers map.
func NewMetadataBase() MetadataBase {
	return MetadataBase{HeadersMap: make(map[string]common.JsonValueHolder)}
}

// GetModule returns the module name (logical namespace of the message).
func (m *MetadataBase) GetModule() string {
	return m.Module
}

// SetModule sets the module name and returns m for chaining.
func (m *MetadataBase) SetModule(module string) *MetadataBase {
	m.Module = module
	return m
}

// GetAsyncUUID returns the async callback target UUID. Empty means the message
// is a synchronous request whose response must go back on the same connection.
func (m *MetadataBase) GetAsyncUUID() string {
	return m.AsyncUUID
}

// SetAsyncUUID sets the async callback target UUID and returns m for chaining.
func (m *MetadataBase) SetAsyncUUID(asyncUuid string) *MetadataBase {
	m.AsyncUUID = asyncUuid
	return m
}

// GetMsgUUID returns the unique identifier of this message.
func (m *MetadataBase) GetMsgUUID() string {
	return m.MsgUUID
}

// SetMsgUUID sets the message UUID and returns m for chaining.
func (m *MetadataBase) SetMsgUUID(msgUuid string) *MetadataBase {
	m.MsgUUID = msgUuid
	return m
}

// GetRoute returns the routing path used to dispatch the message.
func (m *MetadataBase) GetRoute() string {
	return m.Route
}

// SetRoute sets the routing path and returns m for chaining.
func (m *MetadataBase) SetRoute(route string) *MetadataBase {
	m.Route = route
	return m
}

// GetContentType returns the MIME-like content type of the binary payload.
func (m *MetadataBase) GetContentType() string {
	return m.ContentType
}

// SetContentType sets the content type and returns m for chaining.
func (m *MetadataBase) SetContentType(contentType string) *MetadataBase {
	m.ContentType = contentType
	return m
}

// GetTimestamp returns the message timestamp as stored in metadata.
func (m *MetadataBase) GetTimestamp() string {
	return m.Timestamp
}

// SetTimestamp sets the timestamp and returns m for chaining.
func (m *MetadataBase) SetTimestamp(timestamp string) *MetadataBase {
	m.Timestamp = timestamp
	return m
}

// GetTimeout returns the timeout hint in milliseconds (0 means "not set").
func (m *MetadataBase) GetTimeout() uint64 {
	return m.Timeout
}

// SetTimeout sets the timeout hint in milliseconds and returns m for chaining.
func (m *MetadataBase) SetTimeout(timeout uint64) *MetadataBase {
	m.Timeout = timeout
	return m
}

// GetTopic returns the pub/sub topic name, if any.
func (m *MetadataBase) GetTopic() string {
	return m.Topic
}

// SetTopic sets the pub/sub topic name and returns m for chaining.
func (m *MetadataBase) SetTopic(topic string) *MetadataBase {
	m.Topic = topic
	return m
}

// AddMetadata stores a custom key/value pair in the header map.
//
// An empty key is rejected; a nil map is lazily initialized so a zero-value
// MetadataBase remains usable. It does NOT enforce the protocol metadata size
// limit — encoding does that at send time.
func (m *MetadataBase) AddMetadata(key string, value common.JsonValueHolder) common.BoolResult {
	if key == "" {
		return common.ErrBool("Metadata key cannot be empty")
	}
	if m.HeadersMap == nil {
		m.HeadersMap = make(map[string]common.JsonValueHolder)
	}
	m.HeadersMap[key] = value
	return common.OkBool(true)
}

// GetMetadata returns the custom value for key and whether it exists.
func (m *MetadataBase) GetMetadata(key string) (common.JsonValueHolder, bool) {
	if m.HeadersMap == nil {
		return common.JsonValueHolder{}, false
	}
	v, ok := m.HeadersMap[key]
	return v, ok
}

// jsonStringField extracts a string value from a raw JSON map, or returns "" if not found/unparseable.
func jsonStringField(raw map[string]json.RawMessage, key string) string {
	if v, ok := raw[key]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			return s
		}
	}
	return ""
}

// jsonIntField extracts an int value from a raw JSON map, or returns 0 if not found/unparseable.
func jsonIntField(raw map[string]json.RawMessage, key string) int {
	if v, ok := raw[key]; ok {
		var n int
		if json.Unmarshal(v, &n) == nil {
			return n
		}
	}
	return 0
}

// jsonUint64Field extracts a uint64 value from a raw JSON map, or returns 0 if not found/unparseable.
func jsonUint64Field(raw map[string]json.RawMessage, key string) uint64 {
	if v, ok := raw[key]; ok {
		var n uint64
		if json.Unmarshal(v, &n) == nil {
			return n
		}
	}
	return 0
}
