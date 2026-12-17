package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
)

// TestClaimRewardWebEndpoint 领奖走 Web 域（workbuddy.cn）、任务码在路径里、无 body。
// 这是与 CLI 域（copilot.tencent.com/v2/.../reward/claim，task_code 在 body）的关键区别——
// 后者路径不存在，曾导致长期 400 "task not completed" 误判为"上游不支持领取"。
func TestClaimRewardWebEndpoint(t *testing.T) {
	var gotPath, gotMethod, gotBody string
	var gotPlatform, gotReferer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		gotPlatform = r.Header.Get("x-client-platform")
		gotReferer = r.Header.Get("Referer")
		buf := make([]byte, 64)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.Write([]byte(`{"code":0,"msg":"OK","data":{"already_claimed":false,"credit":100,"energy":5}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	a := &auth.Auth{AccessToken: "at", UID: "u1"}

	credit, energy, err := c.ClaimReward(a, "Model_chat_GLM5.2")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if credit != 100 || energy != 5 {
		t.Errorf("credit/energy = %d/%d, want 100/5", credit, energy)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method=%s want POST", gotMethod)
	}
	if want := "/activity/growth/tasks/Model_chat_GLM5.2/claim"; gotPath != want {
		t.Errorf("path=%q want %q（任务码必须在路径里）", gotPath, want)
	}
	if gotBody != "" {
		t.Errorf("claim 不应携带 body，got %q", gotBody)
	}
	if gotPlatform != "web" {
		t.Errorf("x-client-platform=%q want web", gotPlatform)
	}
	if !strings.Contains(gotReferer, "workbuddy.cn") {
		t.Errorf("Referer=%q 应指向 workbuddy.cn", gotReferer)
	}
}

// TestClaimRewardAlreadyClaimed 重复领取：上游返回 already_claimed=true，
// 本地应视为"无新增奖励但不报错"（幂等语义）。
func TestClaimRewardAlreadyClaimed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"msg":"OK","data":{"already_claimed":true}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), WebBaseCN: srv.URL}
	credit, energy, err := c.ClaimReward(&auth.Auth{AccessToken: "at", UID: "u1"}, "chat_5")
	if err != nil {
		t.Fatalf("already_claimed should not error: %v", err)
	}
	if credit != 0 || energy != 0 {
		t.Errorf("already claimed should yield 0/0, got %d/%d", credit, energy)
	}
}

// TestClaimRewardNotCompleted 未达标：上游 400 + task not completed 应作为错误透出。
func TestClaimRewardNotCompleted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]any{"code": 400, "msg": "task not completed"})
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), WebBaseCN: srv.URL}
	if _, _, err := c.ClaimReward(&auth.Auth{AccessToken: "at", UID: "u1"}, "chat_5"); err == nil {
		t.Fatal("want error for not-completed task")
	}
}

// TestListTasksRetriesSoftRate 任务列表撞 429 软限流后退避重试；重试成功返回任务。
func TestListTasksRetriesSoftRate(t *testing.T) {
	oldDelays, oldGap := taskListRetryDelays, taskListMinGap
	taskListRetryDelays = []time.Duration{time.Millisecond}
	taskListMinGap = 0
	t.Cleanup(func() { taskListRetryDelays, taskListMinGap = oldDelays, oldGap })

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error_msg":"Too Many Requests"}`))
			return
		}
		w.Write([]byte(`{"code":0,"msg":"OK","data":{"tasks":[{"task_code":"chat_5","target":5,"current":3,"accept_status":"accepted"}]}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	tasks, err := c.ListTasks(&auth.Auth{AccessToken: "at", UID: "u1"})
	if err != nil {
		t.Fatalf("ListTasks after 429: %v", err)
	}
	if len(tasks) != 1 || tasks[0].TaskCode != "chat_5" {
		t.Fatalf("tasks = %+v, want [chat_5]", tasks)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("calls = %d, want 2（首次 429 + 重试一次）", got)
	}
}

// TestTaskListRetryWaitHonorsRetryAfter 上游明示 Retry-After 时按它等，而不是用
// 本地退避序列——上游比本地更清楚窗口还剩多久。
func TestTaskListRetryWaitHonorsRetryAfter(t *testing.T) {
	old := taskListRetryDelays
	taskListRetryDelays = []time.Duration{10 * time.Second}
	t.Cleanup(func() { taskListRetryDelays = old })

	err := &Error{Kind: ErrSoftRate, Status: 429, Msg: "rate limit", RetryAfter: 3 * time.Second}
	if got := taskListRetryWait(0, err); got != 3*time.Second {
		t.Errorf("RetryAfter=3s → wait=%v, want 3s", got)
	}
	// 超上限截断：列表查询只是刷新视图，不值得替上游等几分钟。
	big := &Error{Kind: ErrSoftRate, Status: 429, Msg: "rate limit", RetryAfter: 5 * time.Minute}
	if got := taskListRetryWait(0, big); got != taskListRetryAfterCap {
		t.Errorf("RetryAfter=5m → wait=%v, want %v（截断）", got, taskListRetryAfterCap)
	}
}

// TestTaskListRetryWaitJittersLocalBackoff 无 Retry-After 时走本地退避序列，且必须
// 带抖动：多账号齐步重试会在同一时刻再次聚团触发下一轮限流。
func TestTaskListRetryWaitJittersLocalBackoff(t *testing.T) {
	old := taskListRetryDelays
	taskListRetryDelays = []time.Duration{2 * time.Second}
	t.Cleanup(func() { taskListRetryDelays = old })

	plain := &Error{Kind: ErrSoftRate, Status: 429, Msg: "rate limit"}
	lo, hi := 2*time.Second*3/4, 2*time.Second*5/4
	distinct := make(map[time.Duration]bool)
	for i := 0; i < 200; i++ {
		d := taskListRetryWait(0, plain)
		if d < lo || d > hi {
			t.Fatalf("wait=%v 超出 [%v,%v]（±25%% 抖动区间）", d, lo, hi)
		}
		distinct[d] = true
	}
	if len(distinct) < 10 {
		t.Errorf("200 次采样只有 %d 个不同取值，抖动疑似未生效", len(distinct))
	}
}

// TestListTasksHonorsRetryAfterHeader 端到端：上游 429 带 Retry-After 头时，第二记
// 请求必须落在该时刻之后——这正是「上游明示优先」要保证的行为。
func TestListTasksHonorsRetryAfterHeader(t *testing.T) {
	oldDelays, oldGap := taskListRetryDelays, taskListMinGap
	taskListRetryDelays = []time.Duration{time.Hour} // 本地退避设成 1h，确保不会被它救场
	taskListMinGap = 0
	t.Cleanup(func() { taskListRetryDelays, taskListMinGap = oldDelays, oldGap })

	var calls int32
	var secondAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error_msg":"Too Many Requests"}`))
			return
		}
		secondAt = time.Now()
		w.Write([]byte(`{"code":0,"msg":"OK","data":{"tasks":[{"task_code":"chat_5"}]}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}

	start := time.Now()
	if _, err := c.ListTasks(&auth.Auth{AccessToken: "at", UID: "u1"}); err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if elapsed := secondAt.Sub(start); elapsed < 900*time.Millisecond {
		t.Errorf("第二记请求在 %v 后发出，应至少等到 Retry-After=1s", elapsed)
	}
}
