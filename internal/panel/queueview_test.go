package panel

import (
	"os"
	"strings"
	"testing"
)

// TestQueueViewKeepsScanResult 守住「点执行任务时视图闪回『还没有扫描过』」回归。
//
// 场景：扫完待办 → 点「执行全部待办」→ 服务端先扫描十几秒再启动队列。这段窗口里
// 5 秒一次的 refreshVisible 会看到 running=true 而 items 还没填；若前端照旧渲染，
// 刚扫出来的待办表就被清成空状态（等队列真跑起来才又冒出来）。
// 三处守卫缺一不可：占位期不接管视图、空条目时不渲染列表、启动响应直接带 items。
func TestQueueViewKeepsScanResult(t *testing.T) {
	b, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatalf("读 app.js: %v", err)
	}
	src := string(b)
	for _, needle := range []string{
		"queueStarting = true",           // POST 在途标记
		"if (queueStarting) return;",     // 占位期不启动轮询
		"if (!(q.items || []).length)",   // running 但还没条目
		"正在扫描待办…",                        // 进度条文案（不渲染空列表）
		"if (r.items && r.items.length)", // 启动响应直接渲染
	} {
		if !strings.Contains(src, needle) {
			t.Errorf("app.js 缺少队列视图守卫：%q", needle)
		}
	}
	// 服务端：占位时就 +1 seq 并清空 items，启动响应只回「已开始扫描」。
	tsrc, err := os.ReadFile("taskcenter.go")
	if err != nil {
		t.Fatalf("读 taskcenter.go: %v", err)
	}
	for _, needle := range []string{
		"q.seq++\n\tseq = q.seq\n\tq.items = nil",
		"\"scanning\": true,",
	} {
		if !strings.Contains(string(tsrc), needle) {
			t.Errorf("taskcenter.go 缺少对应服务端配合：%q", needle)
		}
	}
}
