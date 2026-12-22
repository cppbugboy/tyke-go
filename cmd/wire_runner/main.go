// Command wire_runner 是三方（C++/Go/Rust）字节级对拍用的 Go runner（协议层，零 I/O）。
//
// # CLI 契约（与 C++/Rust runner 逐字一致）
//
//	wire_runner decode --hex <HEX>
//
// 输出单行 JSON：
//
//	{"outcome":"ok","consumed":47,"discard":0,"msg_type":1,
//	 "metadata_len":17,"metadata_fnv":"0x…","content_len":10,"content_fnv":"0x…"}
//	{"outcome":"incomplete","consumed":0,"discard":0}
//	{"outcome":"invalid","consumed":0,"discard":28,"reason":"…"}
//
// 判定**只来自** core.DecodeRequest（被测的真实解码器）；指纹按 PROTOCOL.md 的
// 布局对输入原始切片计算（不做重新序列化，避免 JSON 转义差异干扰）。
//
// 退出码：0 正常；2 用法错误；3 hex 非法。
package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	"github.com/cppbugboy/tyke-go/core"
)

const headerSize = 28

// fnv1a64 与 C++/Rust 侧同款，保证指纹可比。
func fnv1a64(b []byte) uint64 {
	h := uint64(0xcbf29ce484222325)
	for _, c := range b {
		h ^= uint64(c)
		h *= 0x00000100000001b3
	}
	return h
}

func leU32(b []byte, off int) uint32 {
	return uint32(b[off]) | uint32(b[off+1])<<8 | uint32(b[off+2])<<16 | uint32(b[off+3])<<24
}

func fail(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(code)
}

func main() {
	if len(os.Args) < 4 || os.Args[1] != "decode" || os.Args[2] != "--hex" {
		fail(2, "usage: wire_runner decode --hex <HEX>")
	}

	data, err := hex.DecodeString(os.Args[3])
	if err != nil {
		fail(3, "invalid hex: %v", err)
	}

	request := core.NewRequest()
	size := uint32(0)
	ok := core.DecodeRequest(data, request, &size)

	type payload struct {
		Outcome     string `json:"outcome"`
		Consumed    uint32 `json:"consumed"`
		Discard     uint32 `json:"discard"`
		MsgType     uint32 `json:"msg_type,omitempty"`
		MetadataLen uint32 `json:"metadata_len,omitempty"`
		MetadataFNV string `json:"metadata_fnv,omitempty"`
		ContentLen  uint32 `json:"content_len,omitempty"`
		ContentFNV  string `json:"content_fnv,omitempty"`
		Reason      string `json:"reason,omitempty"`
	}

	out := payload{}
	switch {
	case ok:
		// 指纹取输入原始切片（布局由 PROTOCOL.md 固定）。
		metaLen := leU32(data, 20)
		contentLen := leU32(data, 24)
		metaStart := headerSize
		metaEnd := metaStart + int(metaLen)
		contentEnd := metaEnd + int(contentLen)
		if len(data) < contentEnd {
			fail(4, "decoder accepted a buffer shorter than declared length")
		}
		out = payload{
			Outcome:     "ok",
			Consumed:    size,
			MsgType:     leU32(data, 4),
			MetadataLen: metaLen,
			MetadataFNV: fmt.Sprintf("0x%016x", fnv1a64(data[metaStart:metaEnd])),
			ContentLen:  contentLen,
			ContentFNV:  fmt.Sprintf("0x%016x", fnv1a64(data[metaEnd:contentEnd])),
		}
	case size == 0:
		out = payload{Outcome: "incomplete"}
	default:
		out = payload{Outcome: "invalid", Discard: size, Reason: "decoder rejected the frame"}
	}

	line, err := json.Marshal(out)
	if err != nil {
		fail(5, "marshal: %v", err)
	}
	fmt.Println(string(line))
}
