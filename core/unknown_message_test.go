package core

import (
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
	"github.com/cppbugboy/tyke-go/protocol"
)

// rawTykeFrame 构造一条完整的 Tyke 逻辑消息帧（28B 协议头 + JSON 元数据 + 内容）。
func rawTykeFrame(msgType common.MessageType, metadata string, content []byte) []byte {
	meta := []byte(metadata)
	frame := make([]byte, common.ProtocolHeaderSize+len(meta)+len(content))
	magic := common.ProtocolMagic()
	copy(frame[0:4], magic[:])
	binary.LittleEndian.PutUint32(frame[4:8], uint32(msgType))
	binary.LittleEndian.PutUint32(frame[8:12], common.ProtocolVersion)
	binary.LittleEndian.PutUint32(frame[20:24], uint32(len(meta)))
	binary.LittleEndian.PutUint32(frame[24:28], uint32(len(content)))
	copy(frame[common.ProtocolHeaderSize:], meta)
	copy(frame[common.ProtocolHeaderSize+len(meta):], content)
	return frame
}

type captureUnknownSend struct {
	mu     sync.Mutex
	called int
}

func (c *captureUnknownSend) handler() SendDataHandler {
	return func(common.ClientId, []byte) bool {
		c.mu.Lock()
		c.called++
		c.mu.Unlock()
		return true
	}
}

// TestDataCallbackRejectsUnknownMessageTypes 验证未定义消息类型被消费整条且不回包。
func TestDataCallbackRejectsUnknownMessageTypes(t *testing.T) {
	for _, msgType := range []common.MessageType{13, 99} {
		t.Run(fmt.Sprintf("type_%d", msgType), func(t *testing.T) {
			raw := rawTykeFrame(msgType,
				fmt.Sprintf(`{"route":"/unknown","msg_uuid":"unknown-%d"}`, msgType), []byte("payload"))
			var capture captureUnknownSend
			consumed := DataCallback(ipc.ClientId(1), raw, capture.handler())
			if consumed == nil || int(*consumed) != len(raw) {
				t.Fatalf("consumed = %v, want %d", consumed, len(raw))
			}
			if capture.called != 0 {
				t.Fatalf("unknown type %d produced %d replies, want 0", msgType, capture.called)
			}
		})
	}
}

// TestUnknownMetadataIsPreservedAsCustomHeader 验证未知自定义 header 原样保留。
func TestUnknownMetadataIsPreservedAsCustomHeader(t *testing.T) {
	raw := rawTykeFrame(common.MessageTypeRequest,
		`{"route":"/r","msg_uuid":"11111111-1111-4111-8111-111111111111","x-id":"legacy/value"}`, nil)
	req := NewRequest()
	var used uint32
	if !DecodeRequest(raw, req, &used) {
		t.Fatal("request carrying custom header must still decode")
	}
	v, ok := req.GetMetadata("x-id")
	if !ok {
		t.Fatal("custom header should be preserved")
	}
	if got, _ := v.Value().(string); got != "legacy/value" {
		t.Fatalf("custom header = %#v, want legacy/value", v.Value())
	}
	if v, ok := req.GetMetadata("x-id"); !ok || v.Value() != "legacy/value" {
		t.Fatalf("custom header lost: %#v ok=%v", v.Value(), ok)
	}
}

func startUnknownFrameTestServer(t *testing.T) (*ipc.IPCServer, string) {
	t.Helper()
	name := fmt.Sprintf("tyke_unknown_%d", time.Now().UnixNano())
	srv := ipc.NewIPCServer()
	if r := srv.Start(name, func(clientId ipc.ClientId, data []byte, send ipc.ServerSendDataCallback) *uint32 {
		return DataCallback(clientId, data, send)
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	return srv, name
}

func validCheckRequest() []byte {
	req := NewRequest().
		SetMessageType(common.MessageTypeRequest).
		SetRoute("/unknown/check").
		SetMsgUUID("22222222-2222-4222-8222-222222222222")
	return mustEncodeRequest(req)
}

func mustEncodeRequest(req *Request) []byte {
	raw, err := EncodeRequest(req)
	if err != nil {
		panic(err)
	}
	return raw
}

// sendAndCollectResponses 在独立连接上写出 frames，并读取响应直到收到
// wantMsgUUID 对应的响应或超时；返回已收到的全部响应帧。
func sendAndCollectResponses(t *testing.T, name string, send func(*ipc.IPCConnection), wantMsgUUID string) [][]byte {
	t.Helper()
	conn := ipc.NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	send(conn)

	var responses [][]byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		res := conn.ReadLoop(func(data []byte) bool {
			responses = append(responses, append([]byte(nil), data...))
			resp := NewResponse()
			var used uint32
			if DecodeResponse(data, resp, &used) && resp.GetMsgUUID() == wantMsgUUID {
				return false
			}
			return true
		}, 3000)
		if res.Status() != ipc.ReadLoopStoppedByCallback {
			t.Logf("ReadLoop ended with status=%s err=%s", res.Status(), res.Err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		conn.Close()
		t.Fatal("timed out waiting for response")
	}
	return responses
}

func assertSingleValidResponse(t *testing.T, responses [][]byte, wantMsgUUID string) {
	t.Helper()
	if len(responses) != 1 {
		t.Fatalf("received %d responses, want exactly 1 (unknown message must not reply)", len(responses))
	}
	resp := NewResponse()
	var used uint32
	if !DecodeResponse(responses[0], resp, &used) {
		t.Fatal("failed to decode response")
	}
	if resp.GetMsgUUID() != wantMsgUUID {
		t.Fatalf("response msg_uuid = %q, want %q", resp.GetMsgUUID(), wantMsgUUID)
	}
}

// TestUnknownMessagesOverTransport 覆盖裸帧、分片重组与混合批量三种传输形态下
// 未定义消息类型的拒绝行为，并确认其后的合法请求仍按协议被处理。
func TestUnknownMessagesOverTransport(t *testing.T) {
	srv, name := startUnknownFrameTestServer(t)
	defer srv.Stop()

	const validUUID = "22222222-2222-4222-8222-222222222222"
	route := "/unknown/check"
	GetRequestRouter().GetRoot().AddRouteHandler(route, func(_ *Request, response *Response) {
		response.SetResult(common.StatusSuccess, "ok")
	})
	valid := validCheckRequest()

	for _, msgType := range []common.MessageType{13, 99} {
		t.Run(fmt.Sprintf("bare_type_%d", msgType), func(t *testing.T) {
			unknown := rawTykeFrame(msgType,
				fmt.Sprintf(`{"route":"/unknown","msg_uuid":"unknown-%d"}`, msgType), []byte("payload"))
			responses := sendAndCollectResponses(t, name, func(conn *ipc.IPCConnection) {
				if r := conn.Write(unknown, 3000); !r.HasValue() {
					t.Fatalf("write unknown frame failed: %s", r.Err)
				}
				if r := conn.Write(valid, 3000); !r.HasValue() {
					t.Fatalf("write valid request failed: %s", r.Err)
				}
			}, validUUID)
			assertSingleValidResponse(t, responses, validUUID)
		})
	}

	t.Run("fragmented_unknown_type", func(t *testing.T) {
		// 超过 64KiB 的内容触发传输分片；重组后仍应按未知消息拒绝。
		unknown := rawTykeFrame(99, `{"route":"/unknown","msg_uuid":"unknown-frag"}`, make([]byte, 128*1024))
		responses := sendAndCollectResponses(t, name, func(conn *ipc.IPCConnection) {
			if r := conn.Write(unknown, 3000); !r.HasValue() {
				t.Fatalf("write fragmented unknown frame failed: %s", r.Err)
			}
			if r := conn.Write(valid, 3000); !r.HasValue() {
				t.Fatalf("write valid request failed: %s", r.Err)
			}
		}, validUUID)
		assertSingleValidResponse(t, responses, validUUID)
	})

	t.Run("mixed_batch_unknown_and_valid", func(t *testing.T) {
		unknown := rawTykeFrame(13, `{"route":"/unknown","msg_uuid":"unknown-batch"}`, []byte("payload"))
		batchPayload, err := protocol.BuildBatchPayload([][]byte{unknown, valid})
		if err != nil {
			t.Fatalf("BuildBatchPayload: %v", err)
		}
		frame := protocol.BuildFrame(protocol.MsgBatch, batchPayload)
		if frame == nil {
			t.Fatal("BuildFrame returned nil")
		}
		responses := sendAndCollectResponses(t, name, func(conn *ipc.IPCConnection) {
			if r := conn.WriteFrame(frame, 3000); !r.HasValue() {
				t.Fatalf("WriteFrame failed: %s", r.Err)
			}
		}, validUUID)
		assertSingleValidResponse(t, responses, validUUID)
	})
}
