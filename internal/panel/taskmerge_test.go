package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

// TestGrowthTasksScanMergesBothSources 守住「任务中心扫描不到任务」回归：
// 默认口径与小程序口径互不包含（实测 mp 列表更短，缺 Buddy_APP_Click 等仅在
// 默认口径下发的常规任务）。growthTasksForScan 只打 mp 一记的话，任务中心
// 待办恒为 0，而账号池单号「任务」（合并两口径）却能领到积分。
func TestGrowthTasksScanMergesBothSources(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/activity/growth/tasks" {
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "OK", "data": map[string]any{}})
			return
		}
		if r.Header.Get("X-Client-Platform") == "miniprogram" {
			hits++
			json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "OK",
				"data": map[string]any{"tasks": []map[string]any{
					{"task_code": "RichMeow_Chat", "target": 1, "current": 1, "accept_status": "claimed", "reward_credit": 50},
					{"task_code": "school_season", "target": 1, "current": 0, "accept_status": "accepted", "reward_credit": 100},
				}},
			})
			return
		}
		hits++
		json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "OK",
			"data": map[string]any{"tasks": []map[string]any{
				{"task_code": "RichMeow_Chat", "target": 1, "current": 1, "accept_status": "claimed", "reward_credit": 50},
				{"task_code": "Buddy_APP_Click", "target": 1, "current": 0, "accept_status": "accepted", "reward_credit": 50},
			}},
		})
	}))
	defer srv.Close()

	p := &Panel{cfg: Config{Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL,
	}}}
	a := &auth.Auth{AccessToken: "at", UID: "u1"}

	tasks, err := p.growthTasksForScan(a)
	if err != nil {
		t.Fatalf("growthTasksForScan: %v", err)
	}
	if hits != 2 {
		t.Fatalf("上游任务列表请求数 = %d, want 2（默认口径 + mp 口径各一记）", hits)
	}
	got := map[string]bool{}
	for _, tk := range tasks {
		got[tk.TaskCode] = true
	}
	for _, code := range []string{"RichMeow_Chat", "Buddy_APP_Click", "school_season"} {
		if !got[code] {
			t.Errorf("合并后缺任务 %s（tasks=%v）", code, got)
		}
	}
	if len(tasks) != 3 {
		t.Errorf("合并后任务数 = %d, want 3（去重后）", len(tasks))
	}

	// 待办判定：仅默认口径下发的 Buddy_APP_Click 必须进入任务中心待办。
	var pending []string
	for _, tk := range tasks {
		if growthPending(tk) {
			pending = append(pending, tk.TaskCode)
		}
	}
	hasBuddy := false
	for _, code := range pending {
		if code == "Buddy_APP_Click" {
			hasBuddy = true
		}
	}
	if !hasBuddy {
		t.Errorf("待办 = %v, 期望含 Buddy_APP_Click（默认口径独有的可自动化任务）", pending)
	}
	if autoActionFor("Buddy_APP_Click") == nil {
		t.Error("Buddy_APP_Click 未登记 autoAction，任务中心永远不会把它列入待办")
	}
}
