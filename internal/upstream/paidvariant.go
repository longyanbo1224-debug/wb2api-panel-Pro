package upstream

import (
	"sort"
	"strings"
)

// v3RateLimitLine /v3/config productFeaturesConfig.ModelRateLimitCap.lines 单条：
// 免费额度撞顶后客户端从 freeId 切到 paidId，两个 id 在菜单里只占一行。
type v3RateLimitLine struct {
	FreeID string `json:"freeId"`
	PaidID string `json:"paidId"`
}

// paidVariantInfos 把 ModelRateLimitCap 里**真实存在于目录**的 paidId 变成带
// PaidVariantOf 标记的条目（按 id 稳定排序；免费 id 未下发时仍标注，面板靠它显示
// 「谁的付费变体」）。
func paidVariantInfos(lines []v3RateLimitLine, byID map[string]ModelInfo) []ModelInfo {
	if len(lines) == 0 {
		return nil
	}
	paid := make(map[string]string, len(lines))
	for _, ln := range lines {
		paidID, freeID := strings.TrimSpace(ln.PaidID), strings.TrimSpace(ln.FreeID)
		if paidID == "" {
			continue
		}
		paid[paidID] = freeID
	}
	if len(paid) == 0 {
		return nil
	}
	ids := make([]string, 0, len(paid))
	for id := range paid {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ModelInfo, 0, len(ids))
	for _, id := range ids {
		mi, ok := byID[id]
		if !ok {
			continue
		}
		mi.PaidVariantOf = paid[id]
		out = append(out, mi)
	}
	return out
}

// stashPaidVariants 留存本次探测到的付费变体条目（按 realm 合并，幂等）。
// 必须在菜单口径过滤之前调用：这批条目一旦被滤掉就再也拿不到，否则面板无从列出。
func (c *Client) stashPaidVariants(realm string, lines []v3RateLimitLine, byID map[string]ModelInfo) {
	infos := paidVariantInfos(lines, byID)
	if len(infos) == 0 {
		return
	}
	c.paidVariantMu.Lock()
	defer c.paidVariantMu.Unlock()
	merged := map[string]ModelInfo{}
	for _, m := range c.paidVariants[realm] {
		merged[m.ID] = m
	}
	for _, m := range infos {
		merged[m.ID] = m
	}
	ids := make([]string, 0, len(merged))
	for id := range merged {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ModelInfo, 0, len(ids))
	for _, id := range ids {
		out = append(out, merged[id])
	}
	if c.paidVariants == nil {
		c.paidVariants = map[string][]ModelInfo{}
	}
	c.paidVariants[realm] = out
}

// PaidVariantModels 返回该 realm 已留存的付费变体（PaidVariantOf 已填好）。
// 只给面板用：/v1/models 维持客户端菜单口径，不列这些 id。
func (c *Client) PaidVariantModels(realm string) []ModelInfo {
	c.paidVariantMu.Lock()
	defer c.paidVariantMu.Unlock()
	src := c.paidVariants[realm]
	out := make([]ModelInfo, len(src))
	copy(out, src)
	return out
}
