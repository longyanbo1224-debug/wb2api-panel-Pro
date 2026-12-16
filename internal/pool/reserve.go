// reserve.go 保留积分阈值（reserve_credits / reserve_credits_soft）与
// 每账号每日积分预算（daily_credit_limit）。
//
// 保留积分：余额已知且 <= 阈值的账号停止接单（仍在池中、照常签到/保活），
// 把最后一点余额留给免费档模型与次日签到回血。软线只拦「新会话」：已绑定在
// 这个号上的会话继续烧到硬线才换号（上游前缀缓存是账号级的，临界点换号等于
// 整段前缀重算）。
//
// 每日积分预算：单账号当日累计实扣 usage.credit 达到 daily_credit_limit 就
// 停到次日 0 点，避免一个号一天把额度烧穿。
package pool

import (
	"strconv"
	"time"
)

// SetReserveCredits 注入「保留积分」硬线阈值（0 = 关闭）。
func (p *Pool) SetReserveCredits(v int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v < 0 {
		return
	}
	p.reserveCredits = v
}

// SetReserveCreditsSoft 注入「保留积分」软线阈值（只拦新会话；0 = 关闭）。
func (p *Pool) SetReserveCreditsSoft(v int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v < 0 {
		return
	}
	p.reserveCreditsSoft = v
}

// ReserveCredits 透出生效的保留积分硬线（0 = 关闭）。
func (p *Pool) ReserveCredits() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.reserveCredits
}

// reserveSoftThreshold 软线口径：取 max(软线, 硬线)——软线配得比硬线低时按硬线判。
func (p *Pool) reserveSoftThreshold() int64 {
	if p.reserveCreditsSoft > p.reserveCredits {
		return p.reserveCreditsSoft
	}
	return p.reserveCredits
}

// reserveBlocked 报告账号是否因「保留积分」停牌（不再接单）。调用方须持锁。
// 只拦**已知**余额（creditsTotal > 0）：从未查过余额的账号不受影响。
// modelFree=true（请求模型是免费档）时恒 false：见底的号把最后额度留给免费模型。
// continuation=true（这个号已在服务当前会话）时按硬线判，反之按软线。
func (p *Pool) reserveBlocked(e *entry, modelFree, continuation bool) bool {
	if modelFree {
		return false
	}
	t := p.reserveCredits
	if !continuation {
		t = p.reserveSoftThreshold()
	}
	return t > 0 && e.creditsTotal > 0 && e.credits <= t
}

// modelFreeOf 报告 (账号域, 模型) 是否免费档：上游目录倍率数值为 0。
// 目录未覆盖 / 倍率异常 → false（保守：当收费处理）。调用方须持锁。
func (p *Pool) modelFreeOf(e *entry, model string) bool {
	if model == "" || p.modelRateOf == nil {
		return false
	}
	rate := p.modelRateOf(e.a.Realm(), model)
	if rate == "" {
		return false
	}
	v, err := strconv.ParseFloat(rate, 64)
	return err == nil && v == 0
}

// SetDailyCreditLimit 注入每账号每日积分预算（0 = 关闭）。热生效。
func (p *Pool) SetDailyCreditLimit(v float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v < 0 {
		return
	}
	p.dailyCreditLimit = v
}

// DailyCreditLimit 透出生效的每日积分预算（0 = 关闭）。
func (p *Pool) DailyCreditLimit() float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.dailyCreditLimit
}

// dailySpentOn 该账号在给定自然日（YYYY-MM-DD）的累计实扣积分。调用方须持锁。
func (e *entry) dailySpentOn(day string) float64 {
	if e.dailyDay != day {
		return 0
	}
	return e.dailySpent
}

// noteDailySpendLocked 累计当日实扣积分（跨自然日自动清零）。调用方须持锁。
func (p *Pool) noteDailySpendLocked(e *entry, credit float64, now time.Time) {
	if credit <= 0 {
		return
	}
	day := now.Format("2006-01-02")
	if e.dailyDay != day {
		e.dailyDay = day
		e.dailySpent = 0
	}
	e.dailySpent += credit
}

// dailyCapped 该账号今日实扣是否已达预算上限（limit<=0 = 关闭）。调用方须持锁。
func (p *Pool) dailyCapped(e *entry, now time.Time) bool {
	if p.dailyCreditLimit <= 0 {
		return false
	}
	return e.dailySpentOn(now.Format("2006-01-02")) >= p.dailyCreditLimit
}

// DailyCreditSpent 该账号今日已实扣积分（面板/状态展示用）。
func (p *Pool) DailyCreditSpent(uid string) float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e := p.byUID[uid]
	if e == nil {
		return 0
	}
	return e.dailySpentOn(time.Now().Format("2006-01-02"))
}
