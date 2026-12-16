// restrict.go 11140 风控连坐保护（吸收 workbuddy2api-hub 的 restriction hold）。
//
// 上游把「账号存在异常行为，已被限制使用」（403 / code 11140 "request illegal"，
// 判据见 upstream.IsAccountRestricted）判在设备与出口上，不是判在单个账号上。
// 原来的处置是「禁用这个号、立刻换下一个号继续同一请求」，于是一个客户端请求能
// 顺着轮转把池子挨个撞一遍。
//
// 两道闸：
//  1. 命中即停手：禁用该号，本请求不再换号（HTTP 错误与首帧 error 帧两条路径）；
//  2. 同一域、同一窗口内 ≥ restrictionThreshold(健康号数) 个不同账号被限制 →
//     判为连坐扫荡，该域暂停派发 RestrictionHold，期间该域的 chat 请求快速失败
//     （503 + Retry-After）。
//
// 为什么按域（cn / global）而不是全池：两个域是两套独立的上游服务与风控，
// 全池暂停会把一个域的事件放大成整个网关停摆。
package server

import (
	"log"
	"sync"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

// 阈值与退避参数；var 仅供测试调短。
var (
	restrictionWaveWindow = 15 * time.Minute
	restrictionWaveMin    = 2
	restrictionWaveDiv    = 10
	restrictionHoldBase   = 30 * time.Second
	restrictionHoldMax    = 10 * time.Minute
	restrictionCalmReset  = 30 * time.Minute
)

// restrictionThreshold 本域可用号数 → 触发扫荡所需的不同账号数。
// 阈值随池子规模缩放（可用号数的 1/10，下限 2）：340 个号的池子要封 34 个才判扫荡。
// healthy<=0（拿不到池子规模）时退回固定下限：宁可早停，也不要在未知规模的池子上放行。
func restrictionThreshold(healthy int) int {
	if restrictionWaveDiv <= 0 {
		return restrictionWaveMin
	}
	if n := healthy / restrictionWaveDiv; n > restrictionWaveMin {
		return n
	}
	return restrictionWaveMin
}

type restrictionState struct {
	hits   map[string]time.Time // uid → 最近一次被限制的时刻（窗内，惰性剪枝）
	until  time.Time            // 该域暂停截止；零值 = 未暂停
	streak int                  // 连续触发次数（决定本次暂停时长）
	last   time.Time            // 最近一次触发时刻（判平静清零）
}

// restrictionGate 按域的连坐状态机。零值可用。
type restrictionGate struct {
	mu sync.Mutex
	m  map[string]*restrictionState
}

// note 记一次 uid 在 realm 上的账号风控限制，返回本次是否触发该域暂停。
// hold <= 0 表示配置关掉了暂停（只保留「命中即停手」）。
// 同一 uid 重复命中只更新时间、不增计数；判定成立后清空窗口。
func (g *restrictionGate) note(realm, uid string, hold time.Duration, healthy int) bool {
	if hold <= 0 {
		return false
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]*restrictionState{}
	}
	st := g.m[realm]
	if st == nil {
		st = &restrictionState{hits: map[string]time.Time{}}
		g.m[realm] = st
	}

	for u, t := range st.hits {
		if now.Sub(t) > restrictionWaveWindow {
			delete(st.hits, u)
		}
	}
	st.hits[uid] = now
	need := restrictionThreshold(healthy)
	if len(st.hits) < need {
		return false
	}
	if !st.last.IsZero() && now.Sub(st.last) > restrictionCalmReset {
		st.streak = 0
	}
	st.streak++
	st.last = now
	pause := restrictionHoldBase
	for i := 1; i < st.streak; i++ {
		pause *= 2
		if pause >= restrictionHoldMax {
			break
		}
	}
	if pause > restrictionHoldMax {
		pause = restrictionHoldMax
	}
	if pause > hold {
		pause = hold
	}
	st.until = now.Add(pause)
	st.hits = map[string]time.Time{}
	log.Printf("WARN: [server] upstream restriction wave realm=%q: %d accounts restricted within %s (threshold %d, %d healthy), dispatch paused %s (until %s, streak=%d)",
		realm, need, restrictionWaveWindow, need, healthy, pause, st.until.Format(time.RFC3339), st.streak)
	return true
}

// remaining realm 的暂停剩余时长（0 = 未暂停，可正常派发）。
func (g *restrictionGate) remaining(realm string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.m[realm]; st != nil {
		if d := time.Until(st.until); d > 0 {
			return d
		}
	}
	return 0
}

// release 立即解除所有域的暂停；返回被解除的域与原本剩余时长。
func (g *restrictionGate) release() map[string]string {
	now := time.Now()
	g.mu.Lock()
	out := map[string]string{}
	for realm, st := range g.m {
		if st == nil {
			continue
		}
		if d := st.until.Sub(now); d > 0 {
			out[realm] = d.Round(time.Second).String()
		}
		st.until = time.Time{}
		st.hits = map[string]time.Time{}
		st.streak = 0
	}
	g.mu.Unlock()
	if len(out) > 0 {
		log.Printf("WARN: [server] restriction hold released manually: %v", out)
	}
	return out
}

// noteRestriction 账号处置之后调用：本次失败若是 11140 账号限制，计入所属域的
// 连坐判定并返回 true，调用方据此停止换号——换下一个号等于把它也送进风控。
func (h *Handler) noteRestriction(acct *auth.Auth, kind upstream.ErrKind, body string) bool {
	if acct == nil || kind != upstream.ErrAccountFault || !upstream.IsAccountRestricted(body) {
		return false
	}
	h.restrict.note(acct.Realm(), acct.UID, h.restrictionHold(), h.realmHealthy(acct.Realm()))
	return true
}

// restrictionHold 当前生效的连坐暂停时长（面板保存配置热更新优先）。
func (h *Handler) restrictionHold() time.Duration {
	if h.cfg.Live != nil {
		return h.loadLive().RestrictionHold
	}
	if h.restrictionHoldSet.Load() {
		return time.Duration(h.restrictionHoldNs.Load())
	}
	return h.cfg.RestrictionHold
}

// SetRestrictionHold 热更新 11140 连坐暂停时长（面板保存 config 时调用）。
func (h *Handler) SetRestrictionHold(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.restrictionHoldNs.Store(int64(d))
	h.restrictionHoldSet.Store(true)
}

// realmHealthy 本域可用号数，供连坐阈值缩放；拿不到返回 0 = 用固定下限。
func (h *Handler) realmHealthy(realm string) int {
	if h.cfg.Pool == nil {
		return 0
	}
	_, healthy, _, _, _ := h.cfg.Pool.CountsDetailedForRealm(realm)
	return healthy
}

// ReleaseRestriction 立即解除所有域的 11140 连坐暂停（面板手动出口）。
func (h *Handler) ReleaseRestriction() map[string]string {
	return h.restrict.release()
}

// RestrictionRemaining 当前该域的连坐暂停剩余时长（面板/运维观测用）。
func (h *Handler) RestrictionRemaining(realm string) time.Duration {
	return h.restrict.remaining(realm)
}
