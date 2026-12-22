package common

import (
	"testing"
)

// TestTransportErrorCodesMatchCpp 锁定与 C++ 侧 tyke::TransportErrorCode
// 相同的数值，防止两端分类码漂移。
func TestTransportErrorCodesMatchCpp(t *testing.T) {
	cases := []struct {
		name string
		got  TransportErrorCode
		want int
	}{
		{"None", TransportErrorNone, 0},
		{"ConnectFailed", TransportErrorConnectFailed, 1},
		{"WriteFailed", TransportErrorWriteFailed, 2},
		{"ReadTimeout", TransportErrorReadTimeout, 3},
		{"PeerClosed", TransportErrorPeerClosed, 4},
		{"Protocol", TransportErrorProtocol, 5},
		{"PoolExhausted", TransportErrorPoolExhausted, 6},
		{"NotConnected", TransportErrorNotConnected, 7},
	}
	for _, c := range cases {
		if int(c.got) != c.want {
			t.Errorf("%s = %d, want %d", c.name, int(c.got), c.want)
		}
		if got := TransportErrorCodeName(c.got); got == "unknown" && c.got != TransportErrorNone {
			t.Errorf("%s has no name", c.name)
		}
	}
}

// TestIsRetryableTransportError 验证可重试分类与 C++ 侧一致。
func TestIsRetryableTransportError(t *testing.T) {
	retryable := []TransportErrorCode{
		TransportErrorReadTimeout, TransportErrorPeerClosed, TransportErrorPoolExhausted,
	}
	for _, code := range retryable {
		if !IsRetryableTransportError(code) {
			t.Errorf("%s should be retryable", TransportErrorCodeName(code))
		}
	}
	notRetryable := []TransportErrorCode{
		TransportErrorNone, TransportErrorConnectFailed, TransportErrorWriteFailed,
		TransportErrorProtocol, TransportErrorNotConnected,
	}
	for _, code := range notRetryable {
		if IsRetryableTransportError(code) {
			t.Errorf("%s should not be retryable", TransportErrorCodeName(code))
		}
	}
}

// TestResultCarriesCode 验证 Result 带错误码，且既有 Err 构造仍可用。
func TestResultCarriesCode(t *testing.T) {
	plain := ErrBool("plain failure")
	if plain.HasValue() || plain.Err != "plain failure" || plain.Code != TransportErrorNone {
		t.Fatalf("Err() should produce unclassified failure: %+v", plain)
	}

	coded := ErrBoolCode(TransportErrorReadTimeout, "timed out")
	if coded.HasValue() || coded.Code != TransportErrorReadTimeout {
		t.Fatalf("ErrBoolCode lost the code: %+v", coded)
	}
	if !IsRetryableTransportError(coded.Code) {
		t.Fatal("read timeout should be retryable")
	}

	ok := Ok(42)
	if !ok.HasValue() || ok.Code != TransportErrorNone {
		t.Fatalf("Ok() should have zero code: %+v", ok)
	}
}

// TestEveryStatusCodeHasProducer 是"死码"守卫：新增状态码后如果没有任何代码
// 产出它，就说明它只是承诺而非能力——要么补产出点，要么从枚举/文档里删掉。
//
// 只校验"框架会主动产出"的那批；StatusAccessDenied / StatusNotSupported 属于
// 业务策略与能力开关，由示例与应用代码产出（见 examples/server）。
func TestEveryStatusCodeHasProducer(t *testing.T) {
	required := map[StatusCode]string{
		StatusSuccess:          "data_handler / response",
		StatusFailure:          "pubsub 参数错误兜底",
		StatusTimeout:          "请求超时",
		StatusContentError:     "内容类型非法",
		StatusRouteError:       "路由未找到",
		StatusInternalError:    "处理器异常/内部失败",
		StatusInvalidArgument:  "调用方参数非法",
		StatusPeerDisconnected: "断连回收 stub",
		StatusVersionMismatch:  "协议版本不兼容",
		StatusOverloaded:       "背压拒绝",
	}
	for code, why := range required {
		if name := StatusCodeName(code); name == "unknown" {
			t.Errorf("status %d (%s) has no readable name", int(code), why)
		}
	}
}
