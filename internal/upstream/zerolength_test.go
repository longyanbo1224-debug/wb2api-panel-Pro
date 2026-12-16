package upstream

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 零输出守卫：200 流正文/思考/工具调用全空且 finish_reason=length → 哨兵错误，
// 客户端一个字节都没收到（帧全部被扣住），调用方可以换号重发。
func TestStreamZeroLengthOutputGuard(t *testing.T) {
	in := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	err := StreamHint(rec, strings.NewReader(in), nil)
	if !IsZeroLengthOutputError(err) {
		t.Fatalf("err=%v want ErrZeroLengthOutput", err)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("body=%q want empty (frames must stay held)", rec.Body.String())
	}
}

// 有真实正文时照常放行（含 finish_reason=length 也不再触发守卫）。
func TestStreamRealOutputIsNotHeld(t *testing.T) {
	in := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(in), nil); err != nil {
		t.Fatalf("err=%v want nil", err)
	}
	if !strings.Contains(rec.Body.String(), "\"hi\"") {
		t.Fatalf("body=%q missing content", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("body=%q missing [DONE]", rec.Body.String())
	}
}

// 空流但 finish_reason 非 length：保持既有行为（帧照常转发，不触发零输出守卫）。
func TestStreamZeroOutputStopIsForwarded(t *testing.T) {
	in := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	err := StreamHint(rec, strings.NewReader(in), nil)
	if err != nil {
		t.Fatalf("err=%v want nil", err)
	}
	if rec.Body.Len() == 0 {
		t.Fatalf("body empty: non-length stream should still be forwarded")
	}
}

// 6020 渠道排队（data.retry_after）必须归 ErrUpstreamBusy，且能取到 retry_after。
func TestClassify6020QueueWaiting(t *testing.T) {
	body := `{"code":6020,"msg":"queue.waiting.title","requestId":"r1","data":{"retry_after":40,"position":2502}}`
	if got := Classify(http.StatusTooManyRequests, body); got != ErrUpstreamBusy {
		t.Fatalf("Classify=%v want ErrUpstreamBusy", got)
	}
	if d := bodyRetryAfter(body); d.Seconds() != 40 {
		t.Fatalf("bodyRetryAfter=%v want 40s", d)
	}
}
