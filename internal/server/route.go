// route.go models.routes 有序模型路由：客户端发来的裸模型名按数组顺序首条命中的
// 规则改写到目标域/模型；显式 cn:/global: 前缀永远不被改写（点了名就是意图）。
// 与 models.hidden 协同：改写后仍按新名字检查黑名单，路由不能绕过隐藏。
package server

import (
	"strings"
)

// wildcardMatch 大小写不敏感通配：* 任意串（含空）、? 单字节。
// 双指针 + 单回溯点，零分配；模型名是 ASCII，够用。
func wildcardMatch(pattern, s string) bool {
	p, t := strings.ToLower(pattern), strings.ToLower(s)
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi, ti = pi+1, ti+1
		case pi < len(p) && p[pi] == '*':
			star, pi, mark = pi, pi+1, ti
		case star != -1:
			pi, mark = star+1, mark+1
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// hiddenModel 报告 realm:bare 是否在 models.hidden 黑名单里（键大小写敏感，与
// NormalizeHiddenModels 同口径）。
func (h *Handler) hiddenModel(realm, bare string) bool {
	if bare == "" {
		return false
	}
	_, ok := h.loadLive().HiddenModels[realm+":"+bare]
	return ok
}

// routeModelTarget 返回裸模型名命中的第一条路由目标（可带 cn:/global: 前缀）。
// ok=false 表示不路由。catalog 门（override_catalog=false）见 routeCandidate。
func (h *Handler) routeModelTarget(bare string) (string, bool) {
	routes := h.loadLive().ModelRoutes
	if bare == "" || len(routes) == 0 {
		return "", false
	}
	for _, rt := range routes {
		if rt.Match == "" || rt.Target == "" {
			continue // 配置校验已拦；裸用/测试路径兜底
		}
		if !wildcardMatch(rt.Match, bare) {
			continue
		}
		if !rt.OverrideCatalog && !h.routeCandidate(bare) {
			continue
		}
		return rt.Target, true
	}
	return "", false
}

// routeCandidate 报告裸名是否属于「目录里没有」的可兜底名字。override_catalog=false
// 的规则只改这类名字：目录里已有的模型是调用方明确点到的，不该被一条 * 规则劫持。
// 目录未知时不改（返回 false）：判断不了就不动；两域目录都未知才算判断不了。
func (h *Handler) routeCandidate(bare string) bool {
	if h.cfg.Upstream == nil {
		return false
	}
	cn := h.fetchDynamicModels()
	if len(cn) == 0 && !h.cfg.GlobalEnabled {
		return false
	}
	for _, mi := range cn {
		if mi.ID == bare {
			return false
		}
	}
	if h.cfg.GlobalEnabled {
		names, _ := h.fetchGlobalModels()
		if len(names) == 0 && len(cn) == 0 {
			return false
		}
		for _, name := range names {
			if name == bare {
				return false
			}
		}
	}
	return true
}

// routedModelEntries 把「精确 match（不含通配）+ 规则确实命中 + 目标条目在本次可见
// 列表里」的路由名追加到 /v1/models：克隆目标条目、id 换成 match、附 routed_to。
// 不改既有条目；match 重复只列一次（首条规则优先级由 routeModelTarget 保证）。
func (h *Handler) routedModelEntries(listed []map[string]any) []map[string]any {
	routes := h.loadLive().ModelRoutes
	if len(listed) == 0 || len(routes) == 0 {
		return listed
	}
	byID := make(map[string]map[string]any, len(listed))
	for _, e := range listed {
		if id, _ := e["id"].(string); id != "" {
			byID[id] = e
		}
	}
	seen := make(map[string]bool, len(routes))
	for _, rt := range routes {
		match := strings.TrimSpace(rt.Match)
		if match == "" || strings.ContainsAny(match, "*?") || strings.Contains(match, ":") {
			continue
		}
		key := strings.ToLower(match)
		if seen[key] {
			continue
		}
		seen[key] = true
		target, ok := h.routeModelTarget(match)
		if !ok {
			continue
		}
		realm, bare := resolveModel(target)
		// 客户端名字本身被 hidden 时不再透出（目标可见 ≠ 允许用这个别名点名）。
		if h.hiddenModel(realm, match) {
			continue
		}
		src := byID[realm+":"+bare]
		if src == nil {
			continue
		}
		entry := make(map[string]any, len(src)+1)
		for k, v := range src {
			entry[k] = v
		}
		entry["id"] = match
		entry["routed_to"] = target
		listed = append(listed, entry)
	}
	return listed
}

// applyModelRoute 在 chatCompletions 的裸名路径上应用 models.routes：命中后返回
// 新的 realm/bareModel 与是否命中。只吃裸名（realmExplicit=false）且非 "auto"。
func (h *Handler) applyModelRoute(realm, bare string, realmExplicit bool) (string, string, bool) {
	if realmExplicit || bare == "" || strings.EqualFold(bare, "auto") {
		return realm, bare, false
	}
	target, ok := h.routeModelTarget(bare)
	if !ok || target == "" {
		return realm, bare, false
	}
	nr, nb := resolveModel(target)
	return nr, nb, true
}
