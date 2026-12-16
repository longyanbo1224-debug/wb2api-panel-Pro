package pool

import (
	"context"
	"testing"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
)

func stage2Pool(uid string) *Pool {
	p := New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	a := &auth.Auth{UID: uid}
	p.Add(a)
	p.SetCredits(uid, 1000, 1000)
	return p
}

// --- 保留积分（reserve_credits / reserve_credits_soft） --------------------

// 余额 <= 硬线时，该账号不再参与普通选号（新会话）。
func TestReserveCreditsBlocksNewSession(t *testing.T) {
	withNoPickGap(t)
	p := stage2Pool("u1")
	p.SetReserveCredits(100)
	p.SetCredits("u1", 80, 500)
	if got := p.Pick(); got != nil {
		t.Fatalf("reserve 停牌后仍被选中: %v", got.UID)
	}
	// 余额回到硬线以上即自动恢复（无需手工解冻）。
	p.SetCredits("u1", 200, 500)
	if got := p.Pick(); got == nil {
		t.Fatal("余额恢复后应可再选")
	}
}

// 软线：只拦新会话（pick），已绑定的会话（PickByUIDForModel，continuation）在软线
// 与硬线之间仍可续期；跌破硬线才让路。
func TestReserveSoftAllowsContinuation(t *testing.T) {
	withNoPickGap(t)
	p := stage2Pool("u1")
	p.SetReserveCredits(50)
	p.SetReserveCreditsSoft(200)
	p.SetCredits("u1", 100, 500)

	if got := p.Pick(); got != nil {
		t.Fatalf("软线之上/之间：新会话应被拦，实际选中 %v", got.UID)
	}
	if got := p.PickByUIDForModel("u1", ""); got == nil {
		t.Fatal("已绑定会话在软线区间内应可续期")
	}

	p.SetCredits("u1", 40, 500)
	if got := p.PickByUIDForModel("u1", ""); got != nil {
		t.Fatalf("跌破硬线后粘性也应让路，实际 %v", got.UID)
	}
}

// 免费档模型豁免 reserve：余额见底也要把最后额度留给免费模型。
func TestReserveCreditsExemptsFreeModel(t *testing.T) {
	withNoPickGap(t)
	p := stage2Pool("u1")
	p.SetReserveCredits(500)
	p.SetCredits("u1", 100, 500)
	p.SetModelRateOf(func(realm, model string) string {
		if model == "free-model" {
			return "0.00"
		}
		return "0.79"
	})
	if got := p.PickExcludingForModel(nil, "paid-model"); got != nil {
		t.Fatalf("收费模型应被 reserve 拦住，实际 %v", got.UID)
	}
	if got := p.PickExcludingForModel(nil, "free-model"); got == nil {
		t.Fatal("免费模型不受 reserve 限制")
	}
}

// 未知余额（creditsTotal=0）不受 reserve 限制——否则全新安装看起来整池不可用。
func TestReserveCreditsSkipsUnknownBalance(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 0, 0)
	p.SetReserveCredits(100)
	if got := p.Pick(); got == nil {
		t.Fatal("余额未知的账号不应被 reserve 拦下")
	}
}

// --- 每日积分预算（daily_credit_limit） ------------------------------------

func TestDailyCreditLimitStopsPick(t *testing.T) {
	withNoPickGap(t)
	p := stage2Pool("u1")
	p.SetDailyCreditLimit(100)
	p.NoteModelCost("u1", "glm-5.2", 40, 1000)
	if got := p.PickExcludingForModel(nil, "glm-5.2"); got == nil {
		t.Fatal("预算未到上限时应可选")
	}
	p.NoteModelCost("u1", "glm-5.2", 80, 2000) // 累计 120 >= 100
	if got := p.PickExcludingForModel(nil, "glm-5.2"); got != nil {
		t.Fatalf("当日实扣达上限后应停选，实际 %v", got.UID)
	}
	if got := p.DailyCreditSpent("u1"); got < 119.9 {
		t.Fatalf("daily spent=%v want ~120", got)
	}
}

// 跨自然日后预算自动重置（dailyDay 不是今天即按 0 算）。
func TestDailyCreditResetsOnNewDay(t *testing.T) {
	p := stage2Pool("u1")
	p.SetDailyCreditLimit(100)
	p.mu.Lock()
	e := p.byUID["u1"]
	e.dailyDay = time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	e.dailySpent = 999
	p.mu.Unlock()
	if p.DailyCreditSpent("u1") != 0 {
		t.Fatalf("跨日应归零，实际 %v", p.DailyCreditSpent("u1"))
	}
	if p.dailyCapped(p.byUID["u1"], time.Now()) {
		t.Fatal("跨日后不应再判满额")
	}
}

// --- 延迟感知选号（TTFB EWMA） ---------------------------------------------

func TestLatencyFactorPenalizesSlowAccount(t *testing.T) {
	p := stage2Pool("u1")
	p.Add(&auth.Auth{UID: "u2"})
	p.SetCredits("u2", 1000, 1000)
	p.NoteLatency("u1", 8000) // 慢号
	p.NoteLatency("u2", 1000) // 快号
	p.mu.RLock()
	ref := latencyRefLocked([]*entry{p.byUID["u1"], p.byUID["u2"]})
	slow := p.latencyFactor(p.byUID["u1"], ref)
	fast := p.latencyFactor(p.byUID["u2"], ref)
	p.mu.RUnlock()
	if !(slow < fast) {
		t.Fatalf("慢号乘数 %v 应小于快号 %v", slow, fast)
	}
	if slow < latencyWeightFloor {
		t.Fatalf("乘数 %v 低于下限 %v", slow, latencyWeightFloor)
	}
}

func TestLatencyEWMAUpdates(t *testing.T) {
	p := stage2Pool("u1")
	p.NoteLatency("u1", 1000)
	if got := p.LatencySnapshot("u1"); got != 1000 {
		t.Fatalf("snapshot=%d want 1000", got)
	}
	p.NoteLatency("u1", 2000)
	// (1-0.3)*1000 + 0.3*2000 = 1300
	if got := p.LatencySnapshot("u1"); got != 1300 {
		t.Fatalf("snapshot=%d want 1300", got)
	}
	p.NoteLatency("u1", 0) // 非正值忽略
	if got := p.LatencySnapshot("u1"); got != 1300 {
		t.Fatalf("非正样本不应改 EWMA，实际 %d", got)
	}
}

// 无样本账号乘数恒 1.0；临期号豁免延迟降权。
func TestLatencyFactorNoSampleAndExpiringExempt(t *testing.T) {
	p := stage2Pool("u1")
	p.mu.RLock()
	if f := p.latencyFactor(p.byUID["u1"], 0); f != 1.0 {
		t.Fatalf("无样本乘数=%v want 1.0", f)
	}
	p.mu.RUnlock()
	p.SetCreditsDetailed("u1", 100, 500, 50, time.Now().Add(time.Hour), 50)
	p.NoteLatency("u1", 9000)
	p.mu.RLock()
	f := p.latencyFactor(p.byUID["u1"], 1000)
	p.mu.RUnlock()
	if f != 1.0 {
		t.Fatalf("临期号应豁免延迟降权，乘数=%v", f)
	}
}

// --- 账号级出站节拍（min_dispatch_interval / jitter） ---------------------

func TestDispatchGateReservesSlots(t *testing.T) {
	p := stage2Pool("u1")
	p.SetDispatchGate(100*time.Millisecond, 0, 0)
	e := p.byUID["u1"]
	now := time.Now()
	g := dispatchGate{gap: 100 * time.Millisecond}
	noJitter := func(int64) int64 { return 0 }

	if w := p.reserveDispatch(e, now, g, noJitter); w != 0 {
		t.Fatalf("首个槽位应立即出站，等待=%v", w)
	}
	if w := p.reserveDispatch(e, now, g, noJitter); w != 100*time.Millisecond {
		t.Fatalf("第二个槽位等待=%v want 100ms", w)
	}
	if w := p.reserveDispatch(e, now, g, noJitter); w != 200*time.Millisecond {
		t.Fatalf("第三个槽位等待=%v want 200ms", w)
	}
	// 跳过槽位后从 now 重新起算：此时 now 已晚于 dispatchAt。
	later := now.Add(time.Second)
	if w := p.reserveDispatch(e, later, g, noJitter); w != 0 {
		t.Fatalf("过期槽位等待=%v want 0", w)
	}
	if want := later.Add(100 * time.Millisecond); !e.dispatchAt.Equal(want) {
		t.Fatalf("dispatchAt=%v want %v", e.dispatchAt, want)
	}
}

// maxWait 命中时放弃节拍直接出站（不阻塞）。
func TestDispatchGateMaxWaitGivesUp(t *testing.T) {
	p := stage2Pool("u1")
	e := p.byUID["u1"]
	now := time.Now()
	g := dispatchGate{gap: 100 * time.Millisecond, maxWait: 50 * time.Millisecond}
	e.dispatchAt = now.Add(200 * time.Millisecond)
	if w := p.reserveDispatch(e, now, g, func(int64) int64 { return 0 }); w != 0 {
		t.Fatalf("超过 maxWait 应直接出站，等待=%v", w)
	}
	if want := now.Add(100 * time.Millisecond); !e.dispatchAt.Equal(want) {
		t.Fatalf("dispatchAt=%v want %v（从 now 重新起算）", e.dispatchAt, want)
	}
}

// 关闭（gap/jitter 均 0）时 DispatchWait 立即返回 0。
func TestDispatchWaitDisabled(t *testing.T) {
	p := stage2Pool("u1")
	if d := p.DispatchWait(context.Background(), "u1"); d != 0 {
		t.Fatalf("未开启节拍时等待=%v want 0", d)
	}
	p.SetDispatchGate(0, 0, 0)
	if d := p.DispatchWait(context.Background(), "u1"); d != 0 {
		t.Fatalf("关闭后等待=%v want 0", d)
	}
}

// --- 模型窗口额度避让（model_quota_skip_percent） -------------------------

func TestNoteModelQuotaParksAccountForModel(t *testing.T) {
	withNoPickGap(t)
	p := stage2Pool("u1")
	reset := time.Now().Add(2 * time.Hour)
	p.SetModelQuotaSkipPercent(0)
	p.NoteModelQuota("u1", "glm-5.2", 99, reset) // 关闭：不停车
	if got := p.PickExcludingForModel(nil, "glm-5.2"); got == nil {
		t.Fatal("阈值关闭时不应停车")
	}

	p.SetModelQuotaSkipPercent(90)
	p.NoteModelQuota("u1", "glm-5.2", 89, reset) // 未达阈值
	if got := p.PickExcludingForModel(nil, "glm-5.2"); got == nil {
		t.Fatal("百分比未达阈值不应停车")
	}

	p.NoteModelQuota("u1", "glm-5.2", 90, reset)
	if got := p.PickExcludingForModel(nil, "glm-5.2"); got != nil {
		t.Fatalf("达阈值应停车该模型，实际 %v", got.UID)
	}
	// 只停该模型：其它模型照常可选（账号级健康不受影响）。
	if got := p.PickExcludingForModel(nil, "other-model"); got == nil {
		t.Fatal("停车应只作用于触发的模型")
	}
	// 窗口已结束（resetAt 在过去）不留停车。
	p2 := stage2Pool("u2")
	p2.SetModelQuotaSkipPercent(50)
	p2.NoteModelQuota("u2", "glm-5.2", 60, time.Now().Add(-time.Second))
	if got := p2.PickExcludingForModel(nil, "glm-5.2"); got == nil {
		t.Fatal("已过期的窗口不应留停车记录")
	}
}
