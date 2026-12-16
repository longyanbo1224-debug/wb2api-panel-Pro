package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

// TestRunAutoAllFetchesTaskListOnce 回归：runAutoAll 对整轮只拉一次默认口径 +
// 一次小程序口径任务列表，不再按 30 个注册动作逐个查列表（后者十几记即触发
// 上游 IP 级 429 限流，表现为「跳过 11 / 失败 19」）。账号没有的注册动作直接
// 跳过，非自动动作任务也不出现在结果中。
func TestRunAutoAllFetchesTaskListOnce(t *testing.T) {
	old := reportGap
	reportGap = 0
	t.Cleanup(func() { reportGap = old })

	var listCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/activity/growth/tasks":
			atomic.AddInt32(&listCalls, 1)
			json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "OK",
				"data": map[string]any{"tasks": []map[string]any{
					{"task_code": "chat_5", "target": 5, "current": 5, "accept_status": "claimed"},
					{"task_code": "Buddy_App_QQ", "target": 1, "current": 1, "accept_status": "claimed"},
					{"task_code": "wb_finder_follow", "target": 1, "current": 0, "accept_status": "accepted"},
				}},
			})
		default:
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "OK", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	p := &Panel{cfg: Config{Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL,
	}}}
	out := p.runAutoAll(&auth.Auth{AccessToken: "at", UID: "u1"})
	if got := atomic.LoadInt32(&listCalls); got != 2 {
		t.Fatalf("任务列表调用次数 = %d, want 2（默认口径 + mp 口径各一次），out=%v", got, out)
	}
	for _, item := range out {
		if item["task_code"] == "wb_finder_follow" {
			t.Fatalf("wb_finder_follow 非自动动作，不应出现在结果中: %v", item)
		}
	}
}

// TestBuddyAppClickAutoAction 新任务 Buddy_APP_Click 应注册为自动动作。
func TestBuddyAppClickAutoAction(t *testing.T) {
	act := autoActionFor("Buddy_APP_Click")
	if act == nil {
		t.Fatal("Buddy_APP_Click 未注册到 autoActions")
	}
	if act.run == nil {
		t.Fatal("Buddy_APP_Click 缺少 run 实现")
	}
}
