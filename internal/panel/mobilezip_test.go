package panel

import (
	"os"
	"strings"
	"testing"
)

// TestZipImportRowWrapsOnMobile 守住「手机上 ZIP 导入的文件框只显示半截」回归。
//
// 现象：添加账号 → 导入 的 ZIP 那一行是「导出 ZIP / <input type=file> / 导入 ZIP /
// 回滚上次 ZIP 导入」四件套挤在一个不换行的 .inline（display:flex）里。手机宽度下
// 文件框被 flex 压到 ~174px，原生「未选择文件 选择文件」就只剩半句。
// 修法：窄屏下 zip-row 换行，文件框 flex-basis 100% 且 order:-1 独占一行（~441px）。
//
// 这是纯样式回归，Go 侧测不到渲染，所以静态断言标记与规则都在。
func TestZipImportRowWrapsOnMobile(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("读 index.html: %v", err)
	}
	for _, needle := range []string{
		`class="inline zip-row"`, // ZIP 那行的专属 class（普通 .inline 不换行）
		`id="zipFile"`,           // 文件框还在
	} {
		if !strings.Contains(string(html), needle) {
			t.Errorf("index.html 缺少 %q", needle)
		}
	}

	css, err := os.ReadFile("mobile.css")
	if err != nil {
		t.Fatalf("读 mobile.css: %v", err)
	}
	for _, needle := range []string{
		"#addTabImport .inline.zip-row { flex-wrap: wrap", // 窄屏换行
		"#addTabImport .inline.zip-row input[type=file]",  // 文件框独占一行
		"flex: 1 1 100%;", // 而不是被压成 1/4 宽
		"order: -1;",      // 排到按钮上面
	} {
		if !strings.Contains(string(css), needle) {
			t.Errorf("mobile.css 缺少 ZIP 行换行规则：%q", needle)
		}
	}
}
