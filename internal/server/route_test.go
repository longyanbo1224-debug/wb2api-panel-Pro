package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/livecfg"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

func postChatForRoute(h *Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

func TestWildcardMatch(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"claude-*", "claude-sonnet-4.5", true},
		{"CLAUDE-*", "claude-sonnet-4.5", true},
		{"*sonnet*", "claude-sonnet-4.5", true},
		{"glm-5.?", "glm-5.2", true},
		{"glm-5.?", "glm-5.10", false},
		{"glm-5.2", "glm-5.2", true},
		{"glm-5.2", "glm-5.20", false},
		{"*", "", true},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
	}
	for _, tc := range cases {
		if got := wildcardMatch(tc.pattern, tc.s); got != tc.want {
			t.Errorf("wildcardMatch(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestModelRouteFirstMatchWins(t *testing.T) {
	h := NewHandler(Config{ModelsRoutes: []livecfg.ModelRoute{
		{Match: "claude-*", Target: "global:claude-x", OverrideCatalog: true},
		{Match: "*", Target: "cn:glm-5.2", OverrideCatalog: true},
	}})
	if got, ok := h.routeModelTarget("claude-sonnet"); !ok || got != "global:claude-x" {
		t.Fatalf("routeModelTarget(claude-sonnet) = %q, %v; want global:claude-x, true", got, ok)
	}
	if got, ok := h.routeModelTarget("whatever"); !ok || got != "cn:glm-5.2" {
		t.Fatalf("routeModelTarget(whatever) = %q, %v; want cn:glm-5.2, true", got, ok)
	}
}

func TestApplyModelRouteSkipsExplicitPrefixAndAuto(t *testing.T) {
	h := NewHandler(Config{ModelsRoutes: []livecfg.ModelRoute{
		{Match: "*", Target: "cn:glm-5.2", OverrideCatalog: true},
	}})
	if _, _, routed := h.applyModelRoute("global", "claude-x", true); routed {
		t.Fatalf("explicit prefix must not be routed")
	}
	if _, _, routed := h.applyModelRoute("cn", "auto", false); routed {
		t.Fatalf("auto must not be routed")
	}
	realm, bare, routed := h.applyModelRoute("cn", "claude-x", false)
	if !routed || realm != "cn" || bare != "glm-5.2" {
		t.Fatalf("bare route got realm=%q bare=%q routed=%v; want cn/glm-5.2/true", realm, bare, routed)
	}
}

func TestModelRouteOverrideCatalogDefaultsOff(t *testing.T) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "glm-5.2"}}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	t.Cleanup(func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	})
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, `{"data":[]}`, false })
	h := NewHandler(Config{
		Upstream: up,
		ModelsRoutes: []livecfg.ModelRoute{
			{Match: "*", Target: "cn:glm-5.2"}, // override_catalog 缺省 false：目录里已有的名字不劫持
		},
	})
	if got, ok := h.routeModelTarget("glm-5.2"); ok {
		t.Fatalf("catalog model must not be routed by overrideless rule, got %q", got)
	}
	if got, ok := h.routeModelTarget("not-in-catalog"); !ok || got != "cn:glm-5.2" {
		t.Fatalf("unknown model should fall back to route, got %q, %v", got, ok)
	}
	// override_catalog=true 时即使目录里有也强制改写。
	h2 := NewHandler(Config{
		Upstream: up,
		ModelsRoutes: []livecfg.ModelRoute{
			{Match: "glm-*", Target: "global:glm-5.2", OverrideCatalog: true},
		},
	})
	if got, ok := h2.routeModelTarget("glm-5.2"); !ok || got != "global:glm-5.2" {
		t.Fatalf("override rule should hit, got %q, %v", got, ok)
	}
}

func TestRoutedModelEntriesListed(t *testing.T) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "glm-5.2"}}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	t.Cleanup(func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	})
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, `{"data":[]}`, false })
	h := NewHandler(Config{
		Upstream: up,
		ModelsRoutes: []livecfg.ModelRoute{
			{Match: "my-glm", Target: "cn:glm-5.2", OverrideCatalog: true},
		},
	})
	var found bool
	for _, e := range h.modelList() {
		if id, _ := e["id"].(string); id == "my-glm" {
			found = true
			if to, _ := e["routed_to"].(string); to != "cn:glm-5.2" {
				t.Fatalf("routed_to=%q want cn:glm-5.2", to)
			}
		}
	}
	if !found {
		t.Fatalf("routed alias my-glm not listed: %+v", h.modelList())
	}
}

// 端到端：路由把客户端裸名钉到指定账号所属域对应的模型名，且 hidden 按新名字生效。
func TestChatAppliesModelRoute(t *testing.T) {
	var gotModel string
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	// 包一层记录出站 body 的 model 字段。
	inner := up.HTTP.Transport
	up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := make([]byte, 0, 512)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				body = append(body, buf[:n]...)
			}
			if err != nil {
				break
			}
		}
		if i := strings.Index(string(body), `"model":"`); i >= 0 {
			rest := string(body)[i+len(`"model":"`):]
			if j := strings.IndexByte(rest, '"'); j >= 0 {
				gotModel = rest[:j]
			}
		}
		return inner.RoundTrip(r)
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool: p, Upstream: up,
		ModelsRoutes: []livecfg.ModelRoute{
			{Match: "my-chat", Target: "cn:glm-5.2", OverrideCatalog: true},
		},
	})
	rec := postChatForRoute(h, `{"model":"my-chat","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotModel != "glm-5.2" {
		t.Fatalf("outbound model=%q want glm-5.2", gotModel)
	}
	// hidden 按新名字检查：隐藏 cn:glm-5.2 必须连路由别名一起拒。
	h.cfg.ModelsHidden = nil
	h.cfg.Live = livecfg.New(livecfg.Snapshot{
		HiddenModels: livecfg.NormalizeHiddenModels([]string{"cn:glm-5.2"}),
		ModelRoutes:  h.cfg.ModelsRoutes,
	})
	rec = postChatForRoute(h, `{"model":"my-chat","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 400 {
		t.Fatalf("routed target hidden: code=%d want 400 body=%s", rec.Code, rec.Body.String())
	}
}
