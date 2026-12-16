package panel

import (
	"sync"
	"time"
)

// asyncJob 长耗时面板动作（全量刷余额、扫描待办）的后台进度。
//
// 为什么要有它：这两个动作的耗时是「账号数 × 上游摊平节奏」——17 个账号
// 600ms 一记，就是 10~12 秒。同步等的话，浏览器只能把按钮按在「刷新中…」上
// 十几秒，什么也看不见。改成：POST 立刻返回（只负责占位），前端每 0.8 秒轮询
// 一次进度并把已完成的账号数字刷上屏，人看到的是数字一个个跳上来。
type asyncJob struct {
	mu      sync.Mutex
	running bool
	done    int
	total   int
	started time.Time
}

// begin 尝试占位（total 为本轮分母）。已在跑返回 false：调用方据此复用在跑
// 那一轮的进度，不重复打上游。
func (j *asyncJob) begin(total int) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running {
		return false
	}
	j.running = true
	j.done = 0
	j.total = total
	j.started = time.Now()
	return true
}

// progress 记进度（done 为已完成个数，total>0 时顺带修正分母）。
func (j *asyncJob) progress(done, total int) {
	j.mu.Lock()
	j.done = done
	if total > 0 {
		j.total = total
	}
	j.mu.Unlock()
}

// finish 收尾：清运行标志，并把 done 补齐到 total（末几次回调可能落在 finish 之后）。
func (j *asyncJob) finish() {
	j.mu.Lock()
	j.running = false
	if j.done < j.total {
		j.done = j.total
	}
	j.mu.Unlock()
}

// tick 自增一个完成计数（并发安全，用于没有分母回调的循环）。
func (j *asyncJob) tick() {
	j.mu.Lock()
	j.done++
	j.mu.Unlock()
}

// snapshot 读当前进度。
func (j *asyncJob) snapshot() (running bool, done, total int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.running, j.done, j.total
}
