package usage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestConversationCostAggregation(t *testing.T) {
	r := New("")
	now := time.Now()
	for i := 0; i < 2; i++ {
		r.Add(now, "cn", "u1", "glm-5.2", Delta{
			PromptTokens: 100, HasPromptTokens: true,
			CompletionTokens: 50, HasCompletion: true,
			TotalTokens: 150, HasTotal: true,
			Credit: 3, HasCredit: true,
			ConvID: "conv-a",
		}, true)
	}
	r.Add(now, "cn", "u1", "deepseek-v4.1", Delta{
		PromptTokens: 10, HasPromptTokens: true,
		TotalTokens: 10, HasTotal: true,
		Credit: 1, HasCredit: true,
		ConvID: "conv-a",
	}, true)
	r.Add(now, "cn", "u2", "glm-5.2", Delta{ConvID: "conv-b"}, false)

	snap := r.Snapshot(0, map[string]string{"u1": "一号"})
	if len(snap.ByConversation) != 2 {
		t.Fatalf("by_conversation=%d want 2: %+v", len(snap.ByConversation), snap.ByConversation)
	}
	a := snap.ByConversation[0]
	if a.Key != "conv-a" {
		t.Fatalf("first row=%q want conv-a (按积分降序)", a.Key)
	}
	if a.Requests != 3 || a.TotalTokens != 310 || a.Credits != 7 || a.CreditSamples != 3 {
		t.Fatalf("conv-a agg=%+v", a)
	}
	if len(a.Models) != 2 || a.Models[0] != "deepseek-v4.1" || a.Models[1] != "glm-5.2" {
		t.Fatalf("conv-a models=%v", a.Models)
	}
	if a.Nickname != "一号" || a.FirstSeen == "" || a.LastSeen == "" {
		t.Fatalf("conv-a meta=%+v", a)
	}
	b := snap.ByConversation[1]
	if b.Key != "conv-b" || b.Requests != 1 || b.Errors != 1 || b.TotalTokens != 0 {
		t.Fatalf("conv-b agg=%+v", b)
	}

	// 窗口口径：1 小时窗口包含当前整点桶。
	snapHour := r.Snapshot(1, nil)
	if len(snapHour.ByConversation) != 2 {
		t.Fatalf("hour window by_conversation=%d want 2", len(snapHour.ByConversation))
	}
}

func TestConversationCostPersistsAndRollsUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	r := New(path)
	r.Add(time.Now(), "cn", "u1", "glm-5.2", Delta{Credit: 2, HasCredit: true, ConvID: "conv-p"}, true)
	r.Save()

	r2 := New(path)
	if len(r2.convs) != 1 {
		t.Fatalf("reloaded convs=%d want 1", len(r2.convs))
	}

	// 超期小时桶折叠为日桶：90 天前的一条记录折叠后仍可归集，且不重复计数。
	old := time.Now().Add(-91 * 24 * time.Hour)
	r2.Add(old, "cn", "u1", "glm-5.2", Delta{Credit: 4, HasCredit: true, ConvID: "conv-old"}, true)
	before := r2.convSnapshot()
	r2.Rollup(time.Now())
	after := r2.convSnapshot()
	if len(after) != len(before) {
		t.Fatalf("conv bucket count changed during rollup: %d -> %d", len(before), len(after))
	}
	snap := r2.Snapshot(0, nil)
	var total float64
	for _, c := range snap.ByConversation {
		total += c.Credits
	}
	if total != 6 {
		t.Fatalf("credits after rollup=%v want 6", total)
	}
}
