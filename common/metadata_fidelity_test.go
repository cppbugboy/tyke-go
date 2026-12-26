package common

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// TestJsonValueHolder_LegacyScalarCompat 锁定既有的标量构造与访问行为：
// NewJsonValue[T]/NewJsonNilValue 的 Value() 仍返回原生 Go 类型（PROTOCOL.md §6.2）。
func TestJsonValueHolder_LegacyScalarCompat(t *testing.T) {
	cases := []struct {
		name string
		h    JsonValueHolder
		want any
		raw  string
	}{
		{"bool", NewJsonValue(true), true, "true"},
		{"int", NewJsonValue(42), 42, "42"},
		{"int64", NewJsonValue(int64(1) << 40), int64(1) << 40, "1099511627776"},
		{"float64", NewJsonValue(1.5), 1.5, "1.5"},
		{"string", NewJsonValue("abc"), "abc", `"abc"`},
		{"nil", NewJsonNilValue(), nil, "null"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !c.h.IsValid() {
				t.Fatalf("legacy holder should be valid: %q", c.h.Err())
			}
			if got := c.h.Value(); got != c.want {
				t.Fatalf("Value() = %#v (%T), want %#v (%T)", got, got, c.want, c.want)
			}
			raw, err := c.h.EncodeJSON()
			if err != nil {
				t.Fatalf("EncodeJSON: %v", err)
			}
			if string(raw) != c.raw {
				t.Fatalf("EncodeJSON = %s, want %s", raw, c.raw)
			}
		})
	}
}

// TestJsonToVariant_PreservesArbitraryJSON 验证未知键的任意 JSON 值结构化保留：
// 不字符串化，空数组/显式 null/空串区分，超过 2^53 的规范内整数精确保留。
func TestJsonToVariant_PreservesArbitraryJSON(t *testing.T) {
	raw := json.RawMessage(`{"x-obj":{"a":[1,null,"\u4e2d\u6587",[]]},"x-empty":"","x-arr":[],"x-null":null}`)
	h := JsonToVariant(raw)
	if !h.IsValid() {
		t.Fatalf("valid JSON rejected: %s", h.Err())
	}
	obj, ok := h.Value().(map[string]any)
	if !ok {
		t.Fatalf("nested object must stay structured, got %T", h.Value())
	}
	if _, ok := obj["x-obj"].(map[string]any); !ok {
		t.Fatalf("nested value stringified: %T", obj["x-obj"])
	}
	if arr, ok := obj["x-arr"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("empty array must stay empty array, got %#v", obj["x-arr"])
	}
	if v, exists := obj["x-null"]; !exists || v != nil {
		t.Fatalf("explicit null must be retained as nil, got exists=%v v=%#v", exists, v)
	}
	if s, ok := obj["x-empty"].(string); !ok || s != "" {
		t.Fatalf("empty string lost: %#v", obj["x-empty"])
	}

	// null 与缺失不同：缺失键不在 map 中。
	if _, exists := obj["missing"]; exists {
		t.Fatal("missing key must not appear")
	}

	// 再编码后嵌套结构、null、空串保持等价。
	out, err := h.EncodeJSON()
	if err != nil {
		t.Fatalf("EncodeJSON: %v", err)
	}
	if strings.Contains(string(out), `"{\"`) {
		t.Fatalf("value was stringified on re-encode: %s", out)
	}
}

// TestParseJsonValue_ExactIntegers 验证规范内大整数不被 float64 近似。
func TestParseJsonValue_ExactIntegers(t *testing.T) {
	cases := []struct {
		token string
		want  string
		value any
	}{
		{"9007199254740993", "9007199254740993", json.Number("9007199254740993")},
		{"18446744073709551615", "18446744073709551615", json.Number("18446744073709551615")},
		{"-9223372036854775808", "-9223372036854775808", json.Number("-9223372036854775808")},
		{"9007199254740992", "9007199254740992", int64(9007199254740992)},
		{"-9007199254740993", "-9007199254740993", json.Number("-9007199254740993")},
		{"-0", "0", int64(0)},
	}
	for _, c := range cases {
		h, err := ParseJsonValue(json.RawMessage(c.token))
		if err != nil {
			t.Fatalf("ParseJsonValue(%s): %v", c.token, err)
		}
		if h.Value() != c.value {
			t.Fatalf("ParseJsonValue(%s).Value() = %#v (%T), want %#v", c.token, h.Value(), h.Value(), c.value)
		}
		out, err := h.EncodeJSON()
		if err != nil {
			t.Fatalf("EncodeJSON(%s): %v", c.token, err)
		}
		if string(out) != c.want {
			t.Fatalf("re-encode(%s) = %s, want %s", c.token, out, c.want)
		}
	}
}

// TestParseJsonValue_OutOfDomainRejected 验证不在协议支持域内的值解析失败且不可编码。
func TestParseJsonValue_OutOfDomainRejected(t *testing.T) {
	cases := []string{
		`18446744073709551616`,
		`-9223372036854775809`,
		`1e400`,
		`-1e400`,
		`{"a":1e400}`,
		`[18446744073709551616]`,
		`"\ud800"`,
		`"\udc00"`,
		`"\ud800\u0041"`,
		`{"\ud800":1}`,
		`1 2`,
		`{"a":1}}{`,
		``,
	}
	for _, tc := range cases {
		h := JsonToVariant(json.RawMessage(tc))
		if h.IsValid() {
			t.Errorf("JsonToVariant(%s) should be invalid", tc)
			continue
		}
		if h.Err() == "" {
			t.Errorf("JsonToVariant(%s) must record an error message", tc)
		}
		if _, err := h.EncodeJSON(); err == nil {
			t.Errorf("invalid holder for %s must fail to encode", tc)
		}
		if h.Value() != nil {
			t.Errorf("invalid holder for %s exposes non-nil Value()", tc)
		}
	}
}

// TestValidateJSONDocument_EscapedBackslashBeforeQuote 验证转义反斜杠不会吞掉后续字符串边界。
func TestValidateJSONDocument_EscapedBackslashBeforeQuote(t *testing.T) {
	okDoc := []byte(`{"a":"\\","b":"\ud83d\ude00"}`)
	if err := ValidateJSONDocument(okDoc); err != nil {
		t.Fatalf("valid doc rejected: %v", err)
	}
	badDoc := []byte(`{"a":"\\","b":"\ud800"}`)
	if err := ValidateJSONDocument(badDoc); err == nil {
		t.Fatal("lone surrogate after escaped backslash must be rejected")
	}
	if err := ValidateJSONDocument([]byte("{\"a\":\"\xff\"}")); err == nil {
		t.Fatal("invalid UTF-8 must be rejected")
	}
}

// TestNewJsonRawValue 验证原始文本入口：合法文本结构化，非法文本保持不可编码。
func TestNewJsonRawValue(t *testing.T) {
	h := NewJsonRawValue(json.RawMessage(`{"k":[1,2.5,"s"]}`))
	if !h.IsValid() {
		t.Fatalf("valid raw value rejected: %s", h.Err())
	}
	if _, ok := h.Value().(map[string]any); !ok {
		t.Fatalf("raw object not structured: %T", h.Value())
	}
	bad := NewJsonRawValue(json.RawMessage(`{"k":18446744073709551616}`))
	if bad.IsValid() || bad.Err() == "" {
		t.Fatal("overflow raw value must be recorded as invalid")
	}
}

// TestNewJsonAnyValue_EncodeValidation 验证编码侧对不在协议支持域内的值返回错误。
func TestNewJsonAnyValue_EncodeValidation(t *testing.T) {
	cases := []struct {
		name string
		v    any
	}{
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
		{"-Inf", math.Inf(-1)},
		{"float32 NaN", float32(math.NaN())},
		{"nested Inf", map[string]any{"a": []any{1.0, math.Inf(1)}}},
		{"overflow json.Number", json.Number("18446744073709551616")},
		{"overflow float json.Number", json.Number("1e400")},
		{"invalid UTF-8 string", string([]byte{0xff, 0xfe})},
		{"invalid UTF-8 key", map[string]any{string([]byte{0xff}): 1}},
		{"nested invalid UTF-8", []any{string([]byte{0x80})}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := NewJsonAnyValue(c.v)
			if _, err := h.EncodeJSON(); err == nil {
				t.Fatalf("EncodeJSON(%s) should fail", c.name)
			}
		})
	}

	// 合法值仍可编码。
	okCases := []struct {
		v    any
		want string
	}{
		{int(1), "1"},
		{int64(-5), "-5"},
		{uint64(math.MaxUint64), "18446744073709551615"},
		{json.Number("9007199254740993"), "9007199254740993"},
		{0.5, "0.5"},
		{map[string]any{"a": []any{nil, "", []any{}}}, `{"a":[null,"",[]]}`},
		{[]json.RawMessage{json.RawMessage(`{"z":1}`)}, `[{"z":1}]`},
	}
	for _, c := range okCases {
		h := NewJsonAnyValue(c.v)
		raw, err := h.EncodeJSON()
		if err != nil {
			t.Fatalf("EncodeJSON(%#v): %v", c.v, err)
		}
		if string(raw) != c.want {
			t.Fatalf("EncodeJSON(%#v) = %s, want %s", c.v, raw, c.want)
		}
	}
}

// TestInvalidUTF8StringFromRawJSON 验证 JSON 文本里的非法 UTF-8 字节被拒绝。
func TestInvalidUTF8StringFromRawJSON(t *testing.T) {
	raw := []byte("{\"x\":\"\xff\"}")
	if err := ValidateJSONDocument(raw); err == nil {
		t.Fatal("invalid UTF-8 JSON must be rejected")
	}
	if bytes.Equal(VariantToJson(JsonToVariant(raw)), []byte("null")) == false {
		t.Fatal("invalid holder should fall back to null in legacy VariantToJson")
	}
}
