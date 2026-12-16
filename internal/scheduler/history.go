package scheduler

import (
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/taskhist"
)

// noteHistory 把一次真实的定时任务尝试写入结构化历史（TaskHistory 为 nil 时静默跳过）。
// 写盘失败只置 Store.err（由面板读取端点带出），不拖垮任务主流程。
func (s *Scheduler) noteHistory(a *auth.Auth, task, trigger, status string, err error, note string) {
	if s.cfg.TaskHistory == nil || a == nil {
		return
	}
	ok := status == taskhist.StatusOK || status == taskhist.StatusAlready
	entry := taskhist.Entry{
		Time:     time.Now().Format(time.RFC3339),
		UID:      a.UID,
		Nickname: a.Nickname,
		Realm:    a.Realm(),
		Task:     task,
		Trigger:  trigger,
		OK:       ok,
		Status:   status,
		Note:     note,
	}
	if err != nil {
		entry.Note = taskhist.SanitizeNote(err.Error())
	}
	_ = s.cfg.TaskHistory.Record(entry)
}
