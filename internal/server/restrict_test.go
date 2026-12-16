package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
)

const restrictedBody = `{"code":11140,"msg":"request illegal"}`

// 11140 账号限制：命中即停手——一个客户端请求不再顺着轮转把整池号撞一遍。
func TestRestrictedAccountStopsRotation(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 403, restrictedBody, false
	})
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u3", AccessToken: "at3", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up, RestrictionHold: 30 * time.Second})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code == http.StatusOK {
		t.Fatalf("expected error, got 200")
	}
	total := 0
	for _, n := range calls {
		total += n
	}
	if total != 1 {
		t.Fatalf("upstream calls=%d want 1（11140 命中即停手，不再换号）", total)
	}
}

// 连坐保护：同域短窗 ≥2 个不同账号被 11140 限制 → 该域暂停派发（503 + Retry-After）。
func TestRestrictionWavePausesDispatch(t *testing.T) {
	oldMin, oldDiv, oldBase, oldMax := restrictionWaveMin, restrictionWaveDiv, restrictionHoldBase, restrictionHoldMax
	oldWindow, oldCalm := restrictionWaveWindow, restrictionCalmReset
	restrictionWaveMin, restrictionWaveDiv = 2, 0
	restrictionWaveWindow = 15 * time.Minute
	restrictionHoldBase, restrictionHoldMax = 30*time.Second, 10*time.Minute
	restrictionCalmReset = 30 * time.Minute
	t.Cleanup(func() {
		restrictionWaveMin, restrictionWaveDiv = oldMin, oldDiv
		restrictionHoldBase, restrictionHoldMax = oldBase, oldMax
		restrictionWaveWindow, restrictionCalmReset = oldWindow, oldCalm
	})

	upCalls := 0
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		upCalls++
		return 403, restrictedBody, false
	})
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u3", AccessToken: "at3", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up, RestrictionHold: 30 * time.Second})
	req := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
		return rec
	}
	req() // u1 被限制 → 停手
	req() // u2 被限制 → 达阈值，该域暂停
	if upCalls != 2 {
		t.Fatalf("upstream calls=%d want 2", upCalls)
	}
	rec := req()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("暂停期 code=%d want 503", rec.Code)
	}
	if upCalls != 2 {
		t.Fatalf("暂停期内仍打了上游: calls=%d", upCalls)
	}
	ra := rec.Header().Get("Retry-After")
	if n, err := strconv.Atoi(ra); err != nil || n <= 0 {
		t.Fatalf("Retry-After=%q 应为正整数秒", ra)
	}
	if h.RestrictionRemaining("cn") <= 0 {
		t.Fatal("暂停剩余时长应 > 0")
	}
	// 手动解除后恢复派发。
	rel := h.ReleaseRestriction()
	if len(rel) == 0 {
		t.Fatal("ReleaseRestriction 应返回被解除的域")
	}
	if h.RestrictionRemaining("cn") != 0 {
		t.Fatal("解除后剩余时长应为 0")
	}
}

// 孤立的一次 11140（不到阈值）只停手，不触发全池暂停。
func TestSingleRestrictionDoesNotPause(t *testing.T) {
	oldMin, oldDiv := restrictionWaveMin, restrictionWaveDiv
	restrictionWaveMin, restrictionWaveDiv = 2, 0
	t.Cleanup(func() { restrictionWaveMin, restrictionWaveDiv = oldMin, oldDiv })

	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 403, restrictedBody, false
	})
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up, RestrictionHold: 30 * time.Second})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if h.RestrictionRemaining("cn") != 0 {
		t.Fatal("单号 11140 不应触发该域暂停")
	}
}

// usage.quota 解析：percent 与 reset_at（unix 秒字符串）都要读到。
func TestChatStatsReaderParsesQuota(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Unix()
	stream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2,\"quota\":{\"model\":\"glm-5.2\",\"percent\":88,\"reset_at\":\"" + strconv.FormatInt(reset, 10) + "\"}}}\n\n" +
		"data: [DONE]\n\n"
	r := newChatStatsReaderSince(strings.NewReader(stream), time.Now())
	buf := make([]byte, 4096)
	for {
		if _, err := r.Read(buf); err != nil {
			break
		}
	}
	model, pct, resetAt, ok := r.Quota()
	if !ok {
		t.Fatal("应解析到 usage.quota")
	}
	if model != "glm-5.2" || pct != 88 {
		t.Fatalf("model=%q pct=%d want glm-5.2/88", model, pct)
	}
	if resetAt.Unix() != reset {
		t.Fatalf("resetAt=%d want %d", resetAt.Unix(), reset)
	}
}

// 流式成功后记录 TTFB EWMA（延迟感知选号的数据来源）。
func TestStreamSuccessRecordsLatency(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if got := p.LatencySnapshot("u1"); got <= 0 {
		st, _ := p.Status("u1")
		t.Fatalf("流式成功后应记录 TTFB EWMA: got=%d status=%+v", got, st)
	}
}
