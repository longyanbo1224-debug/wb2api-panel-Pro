// Package livecfg 运行期可变配置的并发安全持有者。
//
// 背景：进程启动时读入的配置是普通字段（读多写零），但管理面板允许在线改配置，
// 于是少量"可热生效"的字段需要有并发安全的读写点。此处用不可变快照 + atomic 指针：
// 读方 Load 拿到一致视图，写方 Store 整体替换，无锁无数据竞争。
//
// 只承载**读路径深、热改需求强**的少数字段；池参数/排程参数等各有既有 setter
// （pool.SetBreaker、scheduler.Reconfigure 等），不重复收编到这里。
package livecfg

import (
	"strings"
	"sync/atomic"
	"time"
)

// Snapshot 一次读取的不可变配置视图。
type Snapshot struct {
	APIKey               string        // 网关/面板共同鉴权密钥；空 = 不鉴权
	SoftCooldown         time.Duration // 429 软冷却基数（<=0 时调用方回退内置默认）
	SanitizeFingerprints bool          // 出站请求体指纹脱敏
	RecordClientInfo     bool          // 请求日志是否记录调用来源（客户端 IP / UA）
	HiddenModels         map[string]struct{} // 精确隐藏的模型 id（已归一化为 "cn:x"/"global:x" 全量形式）；nil = 不隐藏
	// RestrictionHold 11140 风控连坐的按域暂停派发时长（upstream.restriction_hold_seconds）。
	RestrictionHold time.Duration
	// ModelRoutes 模型路由表（config models.routes）：按数组顺序首条命中，把客户端发的
	// 裸模型名改写到目标域/模型。只对未写 cn:/global: 前缀的裸名生效。nil = 不路由。
	ModelRoutes []ModelRoute
	// NarrationOff 关闭预告式收尾救援（features.narration_enabled=false）。
	// 默认 false（开启），与上游 livecfg 口径一致。
	NarrationOff bool
	// ModelImageInput 逐模型图片输入开关（config models.image_input）：键为归一化后的
	// "cn:x"/"global:x"，值为是否允许该模型接收图片输入。键不存在 = 不干预，按上游
	// 目录能力（supports_images）裁决；显式 true/false = 覆盖上游能力，false 时带图
	// 请求在网关侧直接回 400（不打上游、不占选号），true 时即使上游目录未标注视觉
	// 能力也放行。面板保存后热生效。
	ModelImageInput map[string]bool
}

// ImageInputFor 返回该模型图片输入的覆盖值与是否存在覆盖。
// realm/bare 由调用方剥好前缀；键不存在返回 (false, false)。
func (s Snapshot) ImageInputFor(realm, bare string) (allow bool, overridden bool) {
	if len(s.ModelImageInput) == 0 || bare == "" {
		return false, false
	}
	v, ok := s.ModelImageInput[realm+":"+bare]
	return v, ok
}

// ModelRoute 一条模型路由：客户端裸模型名匹配 Match（支持 * / ? 通配，大小写不敏感）
// 时改用 Target。Target 可带 cn: / global: 前缀锁定域，也可不带前缀只换名。
// OverrideCatalog=true 时即使目标域目录里已有同名裸模型也强制改写；false 时只在目录里
// 没有该名字时才生效（兜底规则不劫持既有模型）。
type ModelRoute struct {
	Match           string `json:"match"`
	Target          string `json:"target"`
	OverrideCatalog bool   `json:"override_catalog,omitempty"`
}

// Holder 原子持有当前快照。
type Holder struct {
	p atomic.Pointer[Snapshot]
}

// New 以初始快照构建。
func New(s Snapshot) *Holder {
	h := &Holder{}
	h.Store(s)
	return h
}

// Load 返回当前快照（Holder 为 nil 或从未 Store 时返回零值快照，调用方无需判空）。
func (h *Holder) Load() Snapshot {
	if h == nil {
		return Snapshot{}
	}
	if s := h.p.Load(); s != nil {
		return *s
	}
	return Snapshot{}
}

// Store 整体替换快照。
func (h *Holder) Store(s Snapshot) { h.p.Store(&s) }

// NormalizeHiddenModels 把用户配置的 hidden 条目归一化为精确 id 集合。
//
// 条目带合法 "cn:"/"global:" 前缀 → 只隐藏该域；裸名 → 两域都隐藏。
// 大小写敏感（与 internal/server.resolveModel 的前缀规则对称：取第一个 ":",
// 前段恰为 "cn"/"global" 才剥离）。返回的 map 只读共享，调用方不得修改。
func NormalizeHiddenModels(hidden []string) map[string]struct{} {
	if len(hidden) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(hidden)*2)
	for _, m := range hidden {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if prefix, bare, ok := strings.Cut(m, ":"); ok && (prefix == "cn" || prefix == "global") {
			out[prefix+":"+bare] = struct{}{}
		} else {
			out["cn:"+m] = struct{}{}
			out["global:"+m] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeModelImageInput 归一化 models.image_input 的键为 "cn:x"/"global:x" 全量形式
// （口径与 NormalizeHiddenModels 完全一致：带合法前缀只作用于该域，裸名两域都写）。
// 值为 bool，语义为「该模型是否允许图片输入」。空条目跳过；返回 nil 表示不干预。
// 返回的 map 只读共享，调用方不得修改。
func NormalizeModelImageInput(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in)*2)
	for k, v := range in {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if prefix, bare, ok := strings.Cut(k, ":"); ok && (prefix == "cn" || prefix == "global") {
			out[prefix+":"+bare] = v
		} else {
			out["cn:"+k] = v
			out["global:"+k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
