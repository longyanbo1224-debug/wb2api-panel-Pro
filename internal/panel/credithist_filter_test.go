package panel

import (
	"os"
	"strings"
	"testing"
)

// TestCreditHistoryUidFilter 守住「变动明细可按账号筛选」的接线。
//
// 场景：积分历史页有「账号」下拉，选中后明细、汇总、每日图都要只算该账号。
// 三处缺一不可：下拉存在、请求带 uid、服务端真按 uid 过滤（否则只是前端藏起来）。
func TestCreditHistoryUidFilter(t *testing.T) {
	b, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	src := string(b)
	for _, needle := range []string{
		"let creditUid = ''",               // 选择存在变量里，切视图不丢
		"&uid=' + encodeURIComponent(uid)", // 请求真的带上 uid
		"creditAccountOptions(d)",          // 下拉选项随数据刷新
	} {
		if !strings.Contains(src, needle) {
			t.Errorf("app.js 缺少按账号筛选接线：%q", needle)
		}
	}

	h, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("读 index.html: %v", err)
	}
	if !strings.Contains(string(h), `id="creditUid"`) {
		t.Error("index.html 缺少 #creditUid 账号下拉")
	}

	// 服务端：credit_history 必须读 uid 并把 summary/daily 都收窄到该账号。
	p, err := os.ReadFile("panel.go")
	if err != nil {
		t.Fatalf("读 panel.go: %v", err)
	}
	psrc := string(p)
	for _, needle := range []string{
		`r.URL.Query().Get("uid")`,
		"summarizeCredits(",
		"creditDaily(",
	} {
		if !strings.Contains(psrc, needle) {
			t.Errorf("panel.go 缺少服务端按 uid 过滤：%q", needle)
		}
	}
}
