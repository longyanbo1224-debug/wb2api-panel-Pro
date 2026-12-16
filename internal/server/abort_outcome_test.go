package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/reqlog"
)

func abortSSE(finish string) string {
	return "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"" + finish + "\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
}

// 上游以 HTTP 200 开流、末帧 finish_reason=abort/aborted 结束：SSE 原样透传，
// 但请求日志按流失败记账（不算成功），且不触发账号轮转重试。
func TestStreamAbortFinishReasonIsStreamError(t *testing.T) {
	for _, finish := range []string{"abort", "aborted"} {
		t.Run(finish, func(t *testing.T) {
			calls := 0
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				calls++
				return 200, abortSSE(finish), true
			})
			reqLog := reqlog.New(reqlog.Config{})
			h := NewHandler(Config{
				Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
				Upstream:   up,
				RequestLog: reqLog,
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), `"finish_reason":"`+finish+`"`) {
				t.Fatalf("SSE not passed through: %s", rec.Body)
			}
			if calls != 1 {
				t.Fatalf("upstream calls=%d want 1（abort 不触发轮转）", calls)
			}
			s := reqLog.Snapshot()
			if len(s.Recent) != 1 {
				t.Fatalf("recent=%+v", s.Recent)
			}
			e := s.Recent[0]
			if e.Outcome != reqlog.OutcomeStreamError || e.OK {
				t.Fatalf("outcome/ok=%q/%v want stream_error/false", e.Outcome, e.OK)
			}
			if e.FinishReason != finish {
				t.Fatalf("finish_reason=%q want %q", e.FinishReason, finish)
			}
			if s.Succeeded != 0 || s.Failed != 1 {
				t.Fatalf("succeeded/failed=%d/%d want 0/1", s.Succeeded, s.Failed)
			}
		})
	}
}

// 正常结束（stop/length）仍记成功，并记录 finish_reason。
func TestStreamNormalFinishReasonIsSuccess(t *testing.T) {
	for _, finish := range []string{"stop", "length"} {
		t.Run(finish, func(t *testing.T) {
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				return 200, abortSSE(finish), true
			})
			reqLog := reqlog.New(reqlog.Config{})
			h := NewHandler(Config{
				Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
				Upstream:   up,
				RequestLog: reqLog,
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			s := reqLog.Snapshot()
			if len(s.Recent) != 1 {
				t.Fatalf("recent=%+v", s.Recent)
			}
			e := s.Recent[0]
			if e.Outcome != reqlog.OutcomeSuccess || !e.OK {
				t.Fatalf("outcome/ok=%q/%v want success/true", e.Outcome, e.OK)
			}
			if e.FinishReason != finish {
				t.Fatalf("finish_reason=%q want %q", e.FinishReason, finish)
			}
		})
	}
}
