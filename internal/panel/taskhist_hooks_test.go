package panel

import (
	"strings"
	"testing"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/taskhist"
)

// TestTaskSweepWritesTaskHistory 守住「任务历史只剩签到」回归：
// 面板侧的清扫补领过去只写滚动日志，任务历史页因此看不到成长任务/领奖的任何
// 记录。清扫 claim 成功与失败都要落一行（task=sweep）。
func TestTaskSweepWritesTaskHistory(t *testing.T) {
	b := &sweepBackend{
		listFn: func(isMP bool) []map[string]any {
			if isMP {
				return nil
			}
			return []map[string]any{
				sweepTask("chat_5", 5, 5, "accepted", nil),
				sweepTask("bad_1", 1, 1, "accepted", nil),
			}
		},
		claimFn: func(code string) (int, map[string]any) {
			if code == "bad_1" {
				return 0, map[string]any{"already_claimed": true, "credit": 0, "energy": 0}
			}
			return claimOK(map[string]any{"already_claimed": false, "credit": 100, "energy": 5})
		},
	}
	p := newSweepPanel(t, b, &auth.Auth{UID: "u1", Nickname: "甲", AccessToken: "at"})
	store := taskhist.Open(t.TempDir(), taskhist.DefaultDays, taskhist.DefaultMaxLines)
	if store == nil {
		t.Fatal("taskhist.Open 返回 nil")
	}
	t.Cleanup(func() { _ = store.Close() })
	p.cfg.TaskHistory = store

	p.RunTaskSweepOnce()

	rows, err := store.Read(taskhist.Filter{Task: taskhist.TaskSweep, Limit: 50})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("清扫没有写入任何任务历史（任务历史页又只剩签到了）")
	}
	var sawChatOK bool
	for _, r := range rows {
		if r.UID != "u1" || r.Task != taskhist.TaskSweep {
			t.Errorf("行字段不对：%+v", r)
		}
		if r.Trigger != taskhist.TriggerSchedule {
			t.Errorf("trigger = %q, want %q", r.Trigger, taskhist.TriggerSchedule)
		}
		if strings.Contains(r.Note, "chat_5") && r.OK && r.Status == taskhist.StatusOK {
			sawChatOK = true
			if !strings.Contains(r.Note, "+100") {
				t.Errorf("note = %q, 应带本轮积分 +100", r.Note)
			}
		}
		if !r.OK && r.Status != taskhist.StatusFailed {
			t.Errorf("失败行 status = %q, want failed", r.Status)
		}
	}
	if !sawChatOK {
		t.Errorf("缺 chat_5 的领奖成功记录：%+v", rows)
	}
}

// TestNoteTaskHistNilStoreIsSafe 未配置历史存储时不得 panic（默认关闭路径）。
func TestNoteTaskHistNilStoreIsSafe(t *testing.T) {
	p := &Panel{cfg: Config{}}
	p.noteTaskHist(&auth.Auth{UID: "u1"}, taskhist.TaskTask, taskhist.TriggerManual, taskhist.StatusOK, "chat_5", "ok")
	p.noteTaskHist(nil, taskhist.TaskTask, taskhist.TriggerManual, taskhist.StatusOK, "chat_5", "ok")
}

// TestGrowthNoteStatus 结果文字 → 历史状态枚举的映射（队列与一键完成共用）。
func TestGrowthNoteStatus(t *testing.T) {
	cases := []struct {
		msg  string
		err  error
		want string
	}{
		{"上报成功（进度 1/1）", nil, taskhist.StatusOK},
		{"已完成（已领取）", nil, taskhist.StatusAlready},
		{"该账号无此任务", nil, taskhist.StatusSkipped},
		{"失败", errString("boom"), taskhist.StatusFailed},
	}
	for _, c := range cases {
		if got := growthNoteStatus(c.msg, c.err); got != c.want {
			t.Errorf("growthNoteStatus(%q, %v) = %q, want %q", c.msg, c.err, got, c.want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }
