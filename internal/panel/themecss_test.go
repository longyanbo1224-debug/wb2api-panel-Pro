package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestThemeCSSServedAndOrdered 保证桌面视觉层真的被打进二进制并挂上路由，
// 且 index.html 里的 link 顺序是 theme.css 在 mobile.css 之前——
// 顺序反了手机端规则就压不住桌面规则，窄屏会直接崩版。
func TestThemeCSSServedAndOrdered(t *testing.T) {
	html := string(indexHTML)
	iTheme := strings.Index(html, `href="theme.css"`)
	iMobile := strings.Index(html, `href="mobile.css"`)
	if iTheme < 0 || iMobile < 0 {
		t.Fatalf("index.html 缺少样式 link：theme=%d mobile=%d", iTheme, iMobile)
	}
	if iTheme > iMobile {
		t.Errorf("theme.css 必须排在 mobile.css 之前（theme=%d mobile=%d）", iTheme, iMobile)
	}
	// 主题层必须在主 <style> 之后，否则同优先级下覆盖不生效。
	if iStyle := strings.Index(html, "</style>"); iStyle < 0 || iTheme < iStyle {
		t.Errorf("theme.css 必须排在主 <style> 之后（style=%d theme=%d）", iStyle, iTheme)
	}
	if len(themeCSS) == 0 {
		t.Fatal("theme.css 未被 go:embed 打进二进制")
	}
	for _, needle := range []string{"--accent", "--r-card", "[data-theme=\"light\"]", ".stats", "button.primary"} {
		if !strings.Contains(string(themeCSS), needle) {
			t.Errorf("theme.css 缺少关键规则：%q", needle)
		}
	}

	p := &Panel{mux: http.NewServeMux()}
	p.routes()
	w := httptest.NewRecorder()
	p.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/theme.css", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /panel/theme.css = %d，期望 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("Content-Type = %q，期望 text/css", ct)
	}
	if w.Body.Len() != len(themeCSS) {
		t.Errorf("响应体 %d 字节，期望 %d", w.Body.Len(), len(themeCSS))
	}
}
