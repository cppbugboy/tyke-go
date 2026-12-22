package common

import "testing"

// TestProtocolMagicIsImmutable 验证协议魔数只能读取副本，无法被外部改写。
func TestProtocolMagicIsImmutable(t *testing.T) {
	first := ProtocolMagic()
	if string(first[:]) != "TYKE" {
		t.Fatalf("magic = %q, want TYKE", string(first[:]))
	}
	// 改写副本不影响后续读取。
	first[0] = 'X'
	if second := ProtocolMagic(); string(second[:]) != "TYKE" {
		t.Fatalf("magic was mutated through a copy: %q", string(second[:]))
	}
}

// TestContentTypeMappings 验证内容类型映射双向一致，未知值回落 Text，
// 且 TryParseContentType 能区分"命中"与"回落"。
func TestContentTypeMappings(t *testing.T) {
	cases := []struct {
		ct   ContentType
		name string
	}{
		{ContentTypeText, "text"},
		{ContentTypeJson, "json"},
		{ContentTypeBinary, "binary"},
	}
	for _, c := range cases {
		if got := ContentTypeString(c.ct); got != c.name {
			t.Errorf("ContentTypeString(%d) = %q, want %q", c.ct, got, c.name)
		}
		if got := ParseContentType(c.name); got != c.ct {
			t.Errorf("ParseContentType(%q) = %d, want %d", c.name, got, c.ct)
		}
		if got, ok := TryParseContentType(c.name); !ok || got != c.ct {
			t.Errorf("TryParseContentType(%q) = (%d, %v), want (%d, true)", c.name, got, ok, c.ct)
		}
	}
	if got := ParseContentType("unknown-type"); got != ContentTypeText {
		t.Errorf("ParseContentType(unknown) = %d, want %d", got, ContentTypeText)
	}
}

// TestTryParseContentTypeReportsFallback 验证 ParseContentType 与
// TryParseContentType 对"未知/空串"的表达差异：
//
//   - ParseContentType 按定位给出兜底值 Text（始终成功，不可用于判断合法性）；
//   - TryParseContentType 明确报告 ok == false，让调用方自己决定兜底值
//     （发布路径用 binary，与 C++ 侧一致）。
func TestTryParseContentTypeReportsFallback(t *testing.T) {
	for _, s := range []string{"", "unknown-type", "Text", "json "} {
		if _, ok := TryParseContentType(s); ok {
			t.Errorf("TryParseContentType(%q) reported ok, want false", s)
		}
	}
	// ParseContentType 仍是宽松的：这两个输入都落到 Text，不是错误。
	if got := ParseContentType(""); got != ContentTypeText {
		t.Errorf("ParseContentType(\"\") = %d, want %d", got, ContentTypeText)
	}
}
