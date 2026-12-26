// Package core implements the Tyke framework kernel.
//
// This file defines MetadataBase, the common metadata fields shared by both
// RequestMetadata and ResponseMetadata, along with JSON helper functions.
package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"unicode/utf8"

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

// strictJSONStringField extracts a required string known field from a raw JSON
// map. A missing key yields "". A present key that is null or not a JSON string
// is a protocol violation (PROTOCOL.md §6.1).
func strictJSONStringField(raw map[string]json.RawMessage, key string) (string, error) {
	v, ok := raw[key]
	if !ok {
		return "", nil
	}
	tv := bytes.TrimSpace(v)
	if len(tv) == 0 || tv[0] != '"' {
		return "", fmt.Errorf("known field %q must be a JSON string", key)
	}
	var s string
	if err := json.Unmarshal(tv, &s); err != nil {
		return "", fmt.Errorf("known field %q is not a valid JSON string: %v", key, err)
	}
	return s, nil
}

// strictJSONUint64Field extracts a required non-negative integer known field.
// Missing yields 0; null/non-integer/out-of-range is a protocol violation.
func strictJSONUint64Field(raw map[string]json.RawMessage, key string) (uint64, error) {
	tok, present, err := strictJSONIntegerToken(raw, key)
	if err != nil || !present {
		return 0, err
	}
	if tok[0] == '-' {
		// JSON 整数字面量 "-0" 的数值为 0，属于非负整数；其余负号 token 拒绝。
		if tok == "-0" {
			return 0, nil
		}
		return 0, fmt.Errorf("known field %q must be a non-negative integer", key)
	}
	n, perr := strconv.ParseUint(tok, 10, 64)
	if perr != nil {
		return 0, fmt.Errorf("known field %q out of range for uint64: %s", key, tok)
	}
	return n, nil
}

// strictJSONInt64Field extracts a required signed integer known field in
// [min, max]. Missing yields 0; null/non-integer/out-of-range is a violation.
func strictJSONInt64Field(raw map[string]json.RawMessage, key string, min, max int64) (int64, error) {
	tok, present, err := strictJSONIntegerToken(raw, key)
	if err != nil || !present {
		return 0, err
	}
	n, perr := strconv.ParseInt(tok, 10, 64)
	if perr != nil {
		return 0, fmt.Errorf("known field %q out of range for int64: %s", key, tok)
	}
	if n < min || n > max {
		return 0, fmt.Errorf("known field %q out of range [%d, %d]: %d", key, min, max, n)
	}
	return n, nil
}

// strictJSONIntegerToken returns the raw integer token of a known field.
// JSON floats (including 1.0/1e2) are not integers per §6.1's type rules.
func strictJSONIntegerToken(raw map[string]json.RawMessage, key string) (string, bool, error) {
	v, ok := raw[key]
	if !ok {
		return "", false, nil
	}
	tv := bytes.TrimSpace(v)
	if len(tv) == 0 || (tv[0] != '-' && (tv[0] < '0' || tv[0] > '9')) {
		return "", false, fmt.Errorf("known field %q must be a JSON integer, got %s", key, string(tv))
	}
	if err := common.ValidateJSONDocument(tv); err != nil {
		return "", false, fmt.Errorf("known field %q must be a JSON integer: %v", key, err)
	}
	for _, c := range tv {
		if c == '.' || c == 'e' || c == 'E' {
			return "", false, fmt.Errorf("known field %q must be a JSON integer, got %s", key, string(tv))
		}
	}
	return string(tv), true, nil
}

// decodeMetadataObject parses a metadata JSON document into a raw key map and
// validates strict domain rules (UTF-8, no lone surrogates, numbers in range,
// single JSON object, no trailing data). Returns a fresh map on success.
func decodeMetadataObject(data []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("metadata is not valid UTF-8")
	}
	if err := common.ValidateJSONDocument(data); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("metadata must be a JSON object")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, fmt.Errorf("metadata is not a JSON object: %v", err)
	}
	if raw == nil {
		return nil, fmt.Errorf("metadata must be a JSON object")
	}
	return raw, nil
}
