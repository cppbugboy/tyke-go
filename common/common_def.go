// Package common 为 Tyke 框架提供共享类型定义。
//
// 本文件定义了 JsonValueHolder 类型，用于在元数据键值对中
// 表示 JSON 原始值，以及相关的转换辅助函数。
//
// 元数据保真契约（PROTOCOL.md §6.1–§6.3，TYKE-PROTO-META-002）：
//   - 既有标量入口 NewJsonValue[T]/NewJsonNilValue/Value 保持原签名与语义；
//   - 任意 JSON 值（嵌套对象、数组、null、精确整数、浮点、字符串）以原生 Go 值
//     结构化保留，禁止字符串化；
//   - 超过 2^53 的规范内整数以 json.Number 精确保留（不经 float64 近似）；
//   - 解析与编码共用严格校验：孤立代理项、越界整数/浮点不在协议支持域内。
package common

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"unicode/utf8"
)

// JsonValue 是有效 JSON 原始值类型的类型约束。
type JsonValue interface {
	bool | int | int64 | float64 | string
}

// JsonValueHolder 包装一个 JSON 值，用于元数据映射中。
//
// 既有标量调用通过 NewJsonValue/NewJsonNilValue 构造；任意 JSON 值通过
// NewJsonRawValue/NewJsonAnyValue 构造，或由解码路径（JsonToVariant /
// ParseJsonValue）产生。解析失败时保持原值不丢失，但编码会失败（EncodeFailed）。
type JsonValueHolder struct {
	value  any
	errMsg string
}

// NewJsonValue 从 JSON 原始值创建一个 JsonValueHolder。
// 对于 nil 值请使用 NewJsonNilValue，因为 nil 不在 JsonValue 约束中。
func NewJsonValue[T JsonValue](v T) JsonValueHolder {
	return JsonValueHolder{value: v}
}

// NewJsonNilValue 创建一个包含 nil 值的 JsonValueHolder。
func NewJsonNilValue() JsonValueHolder {
	return JsonValueHolder{value: nil}
}

// NewJsonRawValue 从一段 JSON 文本创建一个 JsonValueHolder。
//
// 文本按协议域严格校验（合法 UTF-8、无孤立代理项、规范内整数与有限浮点）。
// 校验失败时不丢失原文，但 Value 返回 nil 且编码返回错误。
func NewJsonRawValue(raw json.RawMessage) JsonValueHolder {
	h, err := ParseJsonValue(raw)
	if err != nil {
		return JsonValueHolder{errMsg: err.Error()}
	}
	return h
}

// NewJsonAnyValue 从任意 Go 值创建一个 JsonValueHolder。
//
// 支持 nil、bool、各宽度整数、float32/float64、json.Number、string、
// map[string]any、[]any、json.RawMessage 以及可被 encoding/json 序列化的其它值
// （例如结构体）。编码时校验非有限浮点、越界数、非法 UTF-8 字符串与键。
func NewJsonAnyValue(v any) JsonValueHolder {
	return JsonValueHolder{value: v}
}

// Value 返回 JsonValueHolder 持有的底层值。
//
// 既有标量构造返回原生 Go 类型（bool/int/int64/float64/string/nil）；
// 任意 JSON 值返回结构化表示（map[string]any / []any / json.Number 等）。
func (j JsonValueHolder) Value() any {
	if j.errMsg != "" {
		return nil
	}
	return j.value
}

// Err 返回构造/解析时记录的错误文本；合法值为空串。
func (j JsonValueHolder) Err() string {
	return j.errMsg
}

// IsValid 报告该值是否来自一次成功的严格解析。
func (j JsonValueHolder) IsValid() bool {
	return j.errMsg == ""
}

// EncodeJSON 把持有的值编码为协议支持域内的 JSON 文本。
//
// 非有限浮点、超出 int64/uint64 的整数、非法 UTF-8 字符串/键等
// 不在协议支持域内的值会返回错误（调用方映射为 EncodeFailed=18）。
func (j JsonValueHolder) EncodeJSON() (json.RawMessage, error) {
	if j.errMsg != "" {
		return nil, errors.New(j.errMsg)
	}
	return encodeJSONValue(j.value)
}

// TransformJsonValue 是 JsonToVariant 的严格版本：解析失败返回错误。
//
// 整数 token 在 |n| ≤ 2^53 时归一化为 int64（与既有标量行为一致），
// 超过 2^53 的规范内整数保留为 json.Number（精确值），浮点归一化为 float64。
func ParseJsonValue(data json.RawMessage) (JsonValueHolder, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return JsonValueHolder{}, errors.New("empty JSON value")
	}
	if err := ValidateJSONDocument(trimmed); err != nil {
		return JsonValueHolder{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return JsonValueHolder{}, fmt.Errorf("invalid JSON value: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return JsonValueHolder{}, errors.New("trailing data after JSON value")
	}
	value, err := normalizeDecodedValue(raw)
	if err != nil {
		return JsonValueHolder{}, err
	}
	return JsonValueHolder{value: value}, nil
}

// ValidateJSONDocument 校验一段文本是单个合法 JSON 值且所有标量都在协议支持域内：
//   - 合法 UTF-8，语法正确，不允许尾随数据；
//   - 字符串（含键）不允许孤立 UTF-16 代理项转义（\ud800 / \udc00）；
//   - 整数 token 必须落在 int64 或 uint64 范围内；
//   - 浮点 token 解析后必须有限（1e400 溢出为无穷 → 拒绝）。
func ValidateJSONDocument(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("JSON text is not valid UTF-8")
	}
	if err := scanStringEscapes(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("invalid JSON: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return validateDecodedValue(raw)
}

// normalizeDecodedValue 把 Decoder(UseNumber) 的结果转换为 JsonValueHolder 的表示。
func normalizeDecodedValue(v any) (any, error) {
	switch val := v.(type) {
	case nil, bool, string:
		return val, nil
	case json.Number:
		return normalizeNumberToken(string(val))
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			nv, err := normalizeDecodedValue(item)
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			nv, err := normalizeDecodedValue(item)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported JSON value type %T", v)
	}
}

// validateDecodedValue 递归校验所有数值 token 是否在协议支持域内。
func validateDecodedValue(v any) error {
	switch val := v.(type) {
	case nil, bool, string:
		return nil
	case json.Number:
		return validateNumberToken(string(val))
	case map[string]any:
		for k, item := range val {
			if !utf8.ValidString(k) {
				return errors.New("JSON object key is not valid UTF-8")
			}
			if err := validateDecodedValue(item); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for _, item := range val {
			if err := validateDecodedValue(item); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported JSON value type %T", v)
	}
}

// normalizeNumberToken 按 §6.1 规则归一化一个已通过校验的数字 token。
func normalizeNumberToken(token string) (any, error) {
	isInt, err := classifyNumberToken(token)
	if err != nil {
		return nil, err
	}
	if isInt {
		if token[0] == '-' {
			iv, perr := strconv.ParseInt(token, 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("integer out of range: %s", token)
			}
			if iv >= -(1<<53) && iv <= (1<<53) {
				return iv, nil
			}
			return json.Number(token), nil
		}
		iv, perr := strconv.ParseInt(token, 10, 64)
		if perr == nil {
			if iv <= (1 << 53) {
				return iv, nil
			}
			return json.Number(token), nil
		}
		// 超过 int64 但校验阶段已确认落在 uint64 范围内。
		return json.Number(token), nil
	}
	f, perr := strconv.ParseFloat(token, 64)
	if perr != nil && math.IsInf(f, 0) {
		return nil, fmt.Errorf("number out of range: %s", token)
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, fmt.Errorf("number out of range: %s", token)
	}
	// 与既有标量行为一致：可精确表示为 int64 的整值浮点归一化为 int64。
	if f >= -9223372036854775808.0 && f < 9223372036854775808.0 {
		if iv := int64(f); float64(iv) == f {
			return iv, nil
		}
	}
	return f, nil
}

// validateNumberToken 校验一个 JSON 数字 token 是否在协议支持域内。
func validateNumberToken(token string) error {
	isInt, err := classifyNumberToken(token)
	if err != nil {
		return err
	}
	if isInt {
		if token[0] == '-' {
			if _, perr := strconv.ParseInt(token, 10, 64); perr != nil {
				return fmt.Errorf("integer out of range: %s", token)
			}
			return nil
		}
		if _, perr := strconv.ParseInt(token, 10, 64); perr == nil {
			return nil
		}
		if _, perr := strconv.ParseUint(token, 10, 64); perr != nil {
			return fmt.Errorf("integer out of range: %s", token)
		}
		return nil
	}
	f, perr := strconv.ParseFloat(token, 64)
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return fmt.Errorf("number out of range: %s", token)
	}
	if perr != nil && !errors.Is(perr, strconv.ErrRange) {
		return fmt.Errorf("invalid number: %s", token)
	}
	return nil
}

// classifyNumberToken 检查 token 是否为合法 JSON 数字语法，并区分整数与浮点写法。
func classifyNumberToken(token string) (bool, error) {
	if token == "" {
		return false, errors.New("empty JSON number")
	}
	i := 0
	n := len(token)
	if token[i] == '-' {
		i++
	}
	if i >= n {
		return false, fmt.Errorf("invalid JSON number: %s", token)
	}
	if token[i] == '0' {
		i++
	} else if token[i] >= '1' && token[i] <= '9' {
		for i < n && token[i] >= '0' && token[i] <= '9' {
			i++
		}
	} else {
		return false, fmt.Errorf("invalid JSON number: %s", token)
	}
	isInt := true
	if i < n && token[i] == '.' {
		isInt = false
		i++
		start := i
		for i < n && token[i] >= '0' && token[i] <= '9' {
			i++
		}
		if i == start {
			return false, fmt.Errorf("invalid JSON number: %s", token)
		}
	}
	if i < n && (token[i] == 'e' || token[i] == 'E') {
		isInt = false
		i++
		if i < n && (token[i] == '+' || token[i] == '-') {
			i++
		}
		start := i
		for i < n && token[i] >= '0' && token[i] <= '9' {
			i++
		}
		if i == start {
			return false, fmt.Errorf("invalid JSON number: %s", token)
		}
	}
	if i != n {
		return false, fmt.Errorf("invalid JSON number: %s", token)
	}
	return isInt, nil
}

// scanStringEscapes 扫描 JSON 文本中的字符串，拒绝孤立 UTF-16 代理项转义。
//
// Go 的 encoding/json 会把 \ud800 / \udc00 静默替换为 U+FFFD 而不报错，
// 而协议要求解析结论为 invalid（三侧一致：nlohmann 与 serde_json 均拒绝）。
func scanStringEscapes(data []byte) error {
	n := len(data)
	for i := 0; i < n; i++ {
		if data[i] != '"' {
			continue
		}
		i++
		for i < n {
			c := data[i]
			if c == '"' {
				break
			}
			if c != '\\' {
				i++
				continue
			}
			if i+1 >= n {
				return errors.New("invalid JSON: unterminated escape")
			}
			esc := data[i+1]
			if esc != 'u' {
				i += 2
				continue
			}
			if i+5 >= n {
				return errors.New("invalid JSON: truncated unicode escape")
			}
			r1, ok := parseHex4(data[i+2 : i+6])
			if !ok {
				return fmt.Errorf("invalid JSON: bad unicode escape %.6q", data[i:i+6])
			}
			i += 6
			if r1 >= 0xD800 && r1 <= 0xDBFF {
				// 高代理项必须紧跟一个低代理项转义。
				if i+5 >= n || data[i] != '\\' || data[i+1] != 'u' {
					return fmt.Errorf("unpaired high surrogate escape \\u%04x", r1)
				}
				r2, ok := parseHex4(data[i+2 : i+6])
				if !ok || r2 < 0xDC00 || r2 > 0xDFFF {
					return fmt.Errorf("unpaired high surrogate escape \\u%04x", r1)
				}
				i += 6
			} else if r1 >= 0xDC00 && r1 <= 0xDFFF {
				return fmt.Errorf("unpaired low surrogate escape \\u%04x", r1)
			}
		}
		if i >= n {
			return errors.New("invalid JSON: unterminated string")
		}
	}
	return nil
}

func parseHex4(b []byte) (rune, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// encodeJSONValue 把 Go 值编码为协议支持域内的 JSON 文本。
func encodeJSONValue(v any) (json.RawMessage, error) {
	switch val := v.(type) {
	case nil:
		return json.RawMessage("null"), nil
	case bool:
		if val {
			return json.RawMessage("true"), nil
		}
		return json.RawMessage("false"), nil
	case int:
		return json.RawMessage(strconv.FormatInt(int64(val), 10)), nil
	case int8:
		return json.RawMessage(strconv.FormatInt(int64(val), 10)), nil
	case int16:
		return json.RawMessage(strconv.FormatInt(int64(val), 10)), nil
	case int32:
		return json.RawMessage(strconv.FormatInt(int64(val), 10)), nil
	case int64:
		return json.RawMessage(strconv.FormatInt(val, 10)), nil
	case uint:
		return json.RawMessage(strconv.FormatUint(uint64(val), 10)), nil
	case uint8:
		return json.RawMessage(strconv.FormatUint(uint64(val), 10)), nil
	case uint16:
		return json.RawMessage(strconv.FormatUint(uint64(val), 10)), nil
	case uint32:
		return json.RawMessage(strconv.FormatUint(uint64(val), 10)), nil
	case uint64:
		return json.RawMessage(strconv.FormatUint(val, 10)), nil
	case json.Number:
		tok := string(val)
		if err := validateNumberToken(tok); err != nil {
			return nil, err
		}
		return json.RawMessage(tok), nil
	case float32:
		return encodeFloat64(float64(val))
	case float64:
		return encodeFloat64(val)
	case string:
		return encodeString(val)
	case map[string]any:
		if val == nil {
			return json.RawMessage("null"), nil
		}
		obj := make(map[string]json.RawMessage, len(val))
		for k, item := range val {
			if !utf8.ValidString(k) {
				return nil, errors.New("JSON object key is not valid UTF-8")
			}
			raw, err := encodeJSONValue(item)
			if err != nil {
				return nil, fmt.Errorf("value for key %q: %w", k, err)
			}
			obj[k] = raw
		}
		out, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		return out, nil
	case map[string]json.RawMessage:
		if val == nil {
			return json.RawMessage("null"), nil
		}
		obj := make(map[string]json.RawMessage, len(val))
		for k, item := range val {
			if !utf8.ValidString(k) {
				return nil, errors.New("JSON object key is not valid UTF-8")
			}
			if err := ValidateJSONDocument(item); err != nil {
				return nil, fmt.Errorf("value for key %q: %w", k, err)
			}
			obj[k] = bytes.TrimSpace(item)
		}
		out, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		return out, nil
	case []any:
		if val == nil {
			return json.RawMessage("null"), nil
		}
		arr := make([]json.RawMessage, len(val))
		for i, item := range val {
			raw, err := encodeJSONValue(item)
			if err != nil {
				return nil, fmt.Errorf("array element %d: %w", i, err)
			}
			arr[i] = raw
		}
		out, err := json.Marshal(arr)
		if err != nil {
			return nil, err
		}
		return out, nil
	case []json.RawMessage:
		if val == nil {
			return json.RawMessage("null"), nil
		}
		arr := make([]json.RawMessage, len(val))
		for i, item := range val {
			if err := ValidateJSONDocument(item); err != nil {
				return nil, fmt.Errorf("array element %d: %w", i, err)
			}
			arr[i] = bytes.TrimSpace(item)
		}
		out, err := json.Marshal(arr)
		if err != nil {
			return nil, err
		}
		return out, nil
	case json.RawMessage:
		if val == nil {
			return json.RawMessage("null"), nil
		}
		if err := ValidateJSONDocument(val); err != nil {
			return nil, err
		}
		return bytes.TrimSpace(val), nil
	default:
		out, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		if err := ValidateJSONDocument(out); err != nil {
			return nil, err
		}
		return out, nil
	}
}

func encodeFloat64(v float64) (json.RawMessage, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, fmt.Errorf("non-finite floating point value: %v", v)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func encodeString(s string) (json.RawMessage, error) {
	if !utf8.ValidString(s) {
		return nil, errors.New("string is not valid UTF-8")
	}
	out, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VariantToJson 将 JsonValueHolder 转换为其 JSON 表示形式。
//
// 既有标量行为保持不变；对不在协议支持域内的值返回 "null"（编码路径
// 使用 EncodeJSON 取得错误并映射为 EncodeFailed=18，不走本函数）。
func VariantToJson(v JsonValueHolder) json.RawMessage {
	raw, err := v.EncodeJSON()
	if err != nil {
		return json.RawMessage("null")
	}
	return raw
}

// JsonToVariant 将原始 JSON 消息转换为 JsonValueHolder。
//
// 嵌套对象/数组/null 按原生 Go 值结构化保留（不再字符串化）；
// 超过 2^53 的规范内整数保留为 json.Number；解析失败时返回不可编码的 holder。
func JsonToVariant(data json.RawMessage) JsonValueHolder {
	h, err := ParseJsonValue(data)
	if err != nil {
		return JsonValueHolder{errMsg: err.Error()}
	}
	return h
}
