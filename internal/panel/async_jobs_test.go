package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/pool"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

// TestAsyncJobSemantics 后台任务进度：占位互斥、tick 自增、finish 补齐、快照可读。
func TestAsyncJobSemantics(t *testing.T) {
	var j asyncJob
	if !j.begin(3) {
		t.Fatal("首次 begin 应为 true")
	}
	if j.begin(3) {
		t.Fatal("已在跑时 begin 应为 false（单飞，不重复打上游）")
	}
	run, done, total := j.snapshot()
	if !run || done != 0 || total != 3 {
		t.Fatalf("开始后快照 = (%v,%d,%d)，期望 (true,0,3)", run, done, total)
	}
	j.tick()
	j.progress(2, 0)
	if _, done, _ := j.snapshot(); done != 2 {
		t.Fatalf("progress 后 done = %d, want 2", done)
	}
	j.finish()
	run, done, total = j.snapshot()
	if run || done != 3 || total != 3 {
		t.Fatalf("finish 后快照 = (%v,%d,%d)，期望 (false,3,3)", run, done, total)
	}
	if !j.begin(1) {
		t.Fatal("finish 后应可再次 begin")
	}
}

// taskListServer 假上游：按 X-Client-Platform 区分默认口径 / mp 口径，带请求计数。
func taskListServer(t *testing.T, def, mp []map[string]any) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/activity/growth/tasks" {
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "OK", "data": map[string]any{}})
			return
		}
		hits.Add(1)
		tasks := def
		if r.Header.Get("X-Client-Platform") == "miniprogram" {
			tasks = mp
		}
		json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "OK",
			"data": map[string]any{"tasks": tasks},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func tasksPanel(t *testing.T, srv *httptest.Server, accounts ...*auth.Auth) *Panel {
	t.Helper()
	pl := pool.New("")
	for _, a := range accounts {
		pl.Add(a)
	}
	return &Panel{cfg: Config{
		Pool: pl,
		Upstream: &upstream.Client{
			HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL,
		},
	}}
}

func tdef() []map[string]any {
	return []map[string]any{
		{"task_code": "Buddy_APP_Click", "target": 1, "current": 0, "accept_status": "accepted", "reward_credit": 50},
		{"task_code": "RichMeow_Chat", "target": 1, "current": 1, "accept_status": "claimed", "reward_credit": 50},
	}
}

// TestScanFastSkipsMPWhenProbeSaysNo 探针结论为「mp 无默认口径之外的任务码」时，
// 扫描每号只打一记默认口径列表（这就是 17 个账号从 34 记降到 17 记的那一步）。
func TestScanFastSkipsMPWhenProbeSaysNo(t *testing.T) {
	srv, hits := taskListServer(t, tdef(), tdef()[:1])
	p := tasksPanel(t, srv, &auth.Auth{UID: "u1", AccessToken: "at"})
	p.mpProbe.set, p.mpProbe.need, p.mpProbe.at = true, false, time.Now()

	tasks, err := p.growthTasksForScanFast(&auth.Auth{UID: "u1", AccessToken: "at"})
	if err != nil {
		t.Fatalf("growthTasksForScanFast: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("上游任务列表请求数 = %d, want 1（只打默认口径）", n)
	}
	if len(tasks) != 2 {
		t.Fatalf("任务数 = %d, want 2（默认口径全量）", len(tasks))
	}
}

// TestScanFastKeepsMPWhenProbeSaysYes 探针说「mp 有默认口径之外的任务码」时必须
// 回到两记合并，否则 mp 专属任务会重新漏掉（v1.16.3 那次教训）。
func TestScanFastKeepsMPWhenProbeSaysYes(t *testing.T) {
	mp := append(tdef()[:1], map[string]any{
		"task_code": "school_season", "target": 1, "current": 0, "accept_status": "accepted", "reward_credit": 100,
	})
	srv, hits := taskListServer(t, tdef(), mp)
	p := tasksPanel(t, srv, &auth.Auth{UID: "u1", AccessToken: "at"})
	p.mpProbe.set, p.mpProbe.need, p.mpProbe.at = true, true, time.Now()

	tasks, err := p.growthTasksForScanFast(&auth.Auth{UID: "u1", AccessToken: "at"})
	if err != nil {
		t.Fatalf("growthTasksForScanFast: %v", err)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("上游任务列表请求数 = %d, want 2（默认 + mp 合并）", n)
	}
	got := map[string]bool{}
	for _, tk := range tasks {
		got[tk.TaskCode] = true
	}
	if !got["school_season"] || !got["Buddy_APP_Click"] {
		t.Fatalf("合并后缺任务：%v", got)
	}
}

// TestProbeMPNeededDetectsMPOnlyTask 探针自己：mp 多出默认口径没有的任务码 → true；
// mp 是默认口径子集 → false。
func TestProbeMPNeededDetectsMPOnlyTask(t *testing.T) {
	// mp 只有默认口径的子集 → 不需要补 mp
	srv1, hits1 := taskListServer(t, tdef(), tdef()[:1])
	p1 := tasksPanel(t, srv1, &auth.Auth{UID: "u1", AccessToken: "at"})
	if p1.mpProbeNeeded() {
		t.Fatal("mp ⊂ 默认口径时 mpProbeNeeded 应为 false")
	}
	if n := hits1.Load(); n != 2 {
		t.Fatalf("探针请求数 = %d, want 2（默认 + mp 各一记）", n)
	}
	// 结论要缓存：再问一次不再打上游
	_ = p1.mpProbeNeeded()
	if n := hits1.Load(); n != 2 {
		t.Fatalf("探针结论未缓存：再问一次后请求数 = %d", n)
	}

	// mp 多出 school_season → 需要补 mp
	mp := []map[string]any{
		{"task_code": "school_season", "target": 1, "current": 0, "accept_status": "accepted", "reward_credit": 100},
	}
	srv2, _ := taskListServer(t, tdef(), mp)
	p2 := tasksPanel(t, srv2, &auth.Auth{UID: "u1", AccessToken: "at"})
	if !p2.mpProbeNeeded() {
		t.Fatal("mp 有默认口径之外的任务码时 mpProbeNeeded 必须为 true")
	}
}

// TestScanAllIsAsyncWithProgress 扫描全部账号改成后台跑：POST 立刻返回（不再把
// 浏览器按在「扫描中…」十几秒），进度可轮询，跑完才给 accounts。
func TestScanAllIsAsyncWithProgress(t *testing.T) {
	oldGap := upstream.TaskListMinGap()
	upstream.SetTaskListMinGap(0)
	t.Cleanup(func() { upstream.SetTaskListMinGap(oldGap) })

	srv, _ := taskListServer(t, tdef(), tdef()[:1])
	p := tasksPanel(t, srv,
		&auth.Auth{UID: "u1", Nickname: "甲", AccessToken: "at"},
		&auth.Auth{UID: "u2", Nickname: "乙", AccessToken: "bt"},
	)
	p.mpProbe.set, p.mpProbe.need, p.mpProbe.at = true, false, time.Now()

	rec := httptest.NewRecorder()
	p.tasksScanAll(rec, httptest.NewRequest("POST", "/panel/api/tasks/scan_all", nil))
	if rec.Code != 200 {
		t.Fatalf("scan_all status = %d", rec.Code)
	}
	var start struct {
		OK      bool `json:"ok"`
		Started bool `json:"started"`
		Total   int  `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatalf("解析 scan_all 响应: %v", err)
	}
	if !start.Started || start.Total != 2 {
		t.Fatalf("scan_all 响应 = %+v，期望 started=true total=2", start)
	}

	// 轮询直到跑完
	var res struct {
		Running      bool              `json:"running"`
		Done         int               `json:"done"`
		Total        int               `json:"total"`
		Accounts     []scanAccountItem `json:"accounts"`
		PendingCount int               `json:"pending_count"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec2 := httptest.NewRecorder()
		p.tasksScanResult(rec2, httptest.NewRequest("GET", "/panel/api/tasks/scan_result", nil))
		if err := json.Unmarshal(rec2.Body.Bytes(), &res); err != nil {
			t.Fatalf("解析 scan_result: %v", err)
		}
		if !res.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("扫描 5 秒内没有结束")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res.Done != 2 || res.Total != 2 {
		t.Fatalf("结束后进度 = %d/%d, want 2/2", res.Done, res.Total)
	}
	if len(res.Accounts) != 2 {
		t.Fatalf("accounts 数 = %d, want 2", len(res.Accounts))
	}
	if res.PendingCount != 2 {
		t.Fatalf("pending_count = %d, want 2（两个账号各 1 个 Buddy_APP_Click 待办）", res.PendingCount)
	}
}
