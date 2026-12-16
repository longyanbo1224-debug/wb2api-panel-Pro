// history.go 面板侧任务历史的统一落点。
//
// 调度器侧（签到 / 每日活跃）走 internal/scheduler/history.go；面板侧的成长任务
// 执行与领奖清扫（任务中心队列、单号「一键完成」、清扫）此前只有滚动日志——任务
// 历史页因此只剩签到两条记录，看不出「成长任务今天到底跑没跑、领到多少」。
package panel

import (
	"strings"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/taskhist"
)

// containsAny 报告 s 是否含 subs 中任意一个子串。
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// noteTaskHist 写一行任务历史（TaskHistory 未配置时静默跳过）。
//
// task 取 taskhist.Task* 枚举，trigger 取 Trigger*，status 取 Status*；
// code 非空时拼在 note 前面（任务码是排查的第一现场，但不占独立字段）。
func (p *Panel) noteTaskHist(a *auth.Auth, task, trigger, status, code, note string) {
	if p == nil || p.cfg.TaskHistory == nil || a == nil {
		return
	}
	n := note
	if code != "" {
		n = code + "：" + note
	}
	_ = p.cfg.TaskHistory.Record(taskhist.Entry{
		Time:     time.Now().Format(time.RFC3339),
		UID:      a.UID,
		Nickname: a.Nickname,
		Realm:    a.Realm(),
		Task:     task,
		Trigger:  trigger,
		OK:       status == taskhist.StatusOK || status == taskhist.StatusAlready,
		Status:   status,
		Note:     n,
	})
}

// growthNoteStatus 把任务执行结果文字映射成历史状态。
//
// runGrowthQueued / accountTaskAuto 的结果是给人看的一句话（"已完成（已领取）"、
// "该账号无此任务"…），历史表要的是枚举——这里做一次稳定映射，避免各处各判。
func growthNoteStatus(msg string, err error) string {
	switch {
	case err != nil:
		return taskhist.StatusFailed
	case containsAny(msg, "已完成", "已领取", "已领过"):
		return taskhist.StatusAlready
	case containsAny(msg, "无此任务", "无自动动作"):
		return taskhist.StatusSkipped
	default:
		return taskhist.StatusOK
	}
}
