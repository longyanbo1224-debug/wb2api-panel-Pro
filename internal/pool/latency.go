// latency.go 延迟感知选号：账号级流式 TTFB EWMA 乘性进入选号权重。
//
// 慢号降权、快号相对加权；基准取**本批候选的中位 EWMA**（相对基准），
// 避免「上游整体排队」被误判成「某个号慢」。
package pool

import "time"

const (
	// latencyAlpha EWMA 平滑系数：新样本占 30%。
	latencyAlpha = 0.3
	// latencyRefMinMs 参考基线的下限，防止全员都很快时中位数趋近 0 导致乘数失真。
	latencyRefMinMs = 1500.0
	// latencyWeightFloor 延迟乘数下限：慢号最多被压到原权重的 15%（>0，保留刷新样本的机会）。
	latencyWeightFloor = 0.15
)

// NoteLatency 记录一次流式请求的首字节耗时（毫秒），更新账号级 EWMA。
//
// 只在流式请求成功后调用（非流式 TTFB 实为全部生成耗时，量纲不同）；非正值忽略。
func (p *Pool) NoteLatency(uid string, ms int64) {
	if uid == "" || ms <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.byUID[uid]
	if e == nil {
		return
	}
	if e.hasLatency {
		e.latencyEWMA = (1-latencyAlpha)*e.latencyEWMA + latencyAlpha*float64(ms)
	} else {
		e.latencyEWMA = float64(ms)
		e.hasLatency = true
	}
}

// latencyFactor 延迟对选号权重的乘数（1.0 = 不降权）。调用方须持锁。
// 临期号豁免（过期是确定性损失，延迟只是体验问题）；无样本账号返回 1.0。
func (p *Pool) latencyFactor(e *entry, refMs float64) float64 {
	if e == nil || !e.hasLatency || e.latencyEWMA <= 0 {
		return 1.0
	}
	if expiringNow(e, time.Now()) {
		return 1.0
	}
	if refMs < latencyRefMinMs {
		refMs = latencyRefMinMs
	}
	f := 1.0 / (1.0 + e.latencyEWMA/refMs)
	if f < latencyWeightFloor {
		f = latencyWeightFloor
	}
	if f > 1.0 {
		f = 1.0
	}
	return f
}

// latencyRefLocked 本批候选的延迟参考基线 = 有样本账号 EWMA 的中位数。
// 无任何样本时返回 0（此时全员无样本，乘数本来就是 1.0）。调用方须持锁。
func latencyRefLocked(cands []*entry) float64 {
	if len(cands) == 0 {
		return 0
	}
	vals := make([]float64, 0, len(cands))
	for _, e := range cands {
		if e.hasLatency && e.latencyEWMA > 0 {
			vals = append(vals, e.latencyEWMA)
		}
	}
	if len(vals) == 0 {
		return 0
	}
	for i := 1; i < len(vals); i++ {
		v := vals[i]
		j := i - 1
		for j >= 0 && vals[j] > v {
			vals[j+1] = vals[j]
			j--
		}
		vals[j+1] = v
	}
	return vals[len(vals)/2]
}

// LatencySnapshot 对外暴露账号的延迟 EWMA（毫秒）。0 = 尚无样本。
func (p *Pool) LatencySnapshot(uid string) int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e := p.byUID[uid]
	if e == nil || !e.hasLatency {
		return 0
	}
	return int64(e.latencyEWMA)
}
