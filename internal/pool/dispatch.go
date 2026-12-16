// dispatch.go 账号级出站节拍：同一账号两次出站之间至少间隔 gap（+ 随机抖动）。
//
// 为什么要它：并发请求在「选号」这一层已经打散，但同一账号在时间上仍可能连续
// 承接多次出站（粘性会话、单号池、重试轮转）。上游对高频同号请求敏感，节拍把
// 「同一个号的出站时刻」整形为带抖动的间隔序列。
//
// 只做整形不做限额：排队超过 maxWait 就放弃本轮节拍直接出站，不新增失败路径。
package pool

import (
	"context"
	"math/rand/v2"
	"time"
)

// dispatchGate 账号级出站节拍参数快照（gap 与 jitter 均为 0 = 关闭）。
type dispatchGate struct {
	gap     time.Duration // 同一账号两次出站的最小间隔
	jitter  time.Duration // 在 gap 上叠加的随机抖动上限
	maxWait time.Duration // 单次最多排队多久；0 = 不限
}

// SetDispatchGate 注入账号级出站节拍；负值一律钳 0（0 = 该项关闭/不限）。
// 热生效：面板保存 config 后下一次出站即按新值。
func (p *Pool) SetDispatchGate(gap, jitter, maxWait time.Duration) {
	if gap < 0 {
		gap = 0
	}
	if jitter < 0 {
		jitter = 0
	}
	if maxWait < 0 {
		maxWait = 0
	}
	p.mu.Lock()
	p.dispatch = dispatchGate{gap: gap, jitter: jitter, maxWait: maxWait}
	p.mu.Unlock()
}

// DispatchWait 按账号级出站节拍等待，返回本次实际等待时长（0 = 未等待）。
// 关闭（gap/jitter 均 0）、uid 为空、账号已不在池中时立即返回 0。
func (p *Pool) DispatchWait(ctx context.Context, uid string) time.Duration {
	if uid == "" {
		return 0
	}
	p.mu.RLock()
	e, ok := p.byUID[uid]
	g := p.dispatch
	rnd := p.randInt64N
	p.mu.RUnlock()
	if !ok || (g.gap <= 0 && g.jitter <= 0) {
		return 0
	}
	if rnd == nil {
		rnd = rand.Int64N
	}
	wait := p.reserveDispatch(e, time.Now(), g, rnd)
	if wait <= 0 {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	start := time.Now()
	select {
	case <-t.C:
		return time.Since(start)
	case <-ctx.Done():
		return time.Since(start) // 客户端已断连：槽位不回收，最坏浪费一个间隔
	}
}

// reserveDispatch 在 dispatchMu 下预约本账号的下一个出站槽位，返回需要等待的时长。
// 纯内存、不睡眠，便于用固定 now 做确定性测试。
func (p *Pool) reserveDispatch(e *entry, now time.Time, g dispatchGate, rnd func(int64) int64) time.Duration {
	step := g.gap
	if g.jitter > 0 {
		step += time.Duration(rnd(int64(g.jitter) + 1)) // [0, jitter]，含端点
	}
	p.dispatchMu.Lock()
	defer p.dispatchMu.Unlock()
	slot := e.dispatchAt
	if slot.Before(now) {
		slot = now
	}
	wait := slot.Sub(now)
	if g.maxWait > 0 && wait > g.maxWait {
		// 排队已超过上限：放弃本轮节拍直接出站，并从 now 重新起算。
		e.dispatchAt = now.Add(step)
		return 0
	}
	e.dispatchAt = slot.Add(step)
	return wait
}
