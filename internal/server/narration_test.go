package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
)

const narrationReqBody = `{"model":"glm-5.2","stream":true,` +
	`"messages":[{"role":"user","content":"查一下文件"},{"role":"tool","tool_call_id":"c1","content":"ok"}],` +
	`"tools":[{"type":"function","function":{"name":"ls"}}]}`

func ssePreview(text string) string {
	return "data: {\"id\":\"chatcmpl-n\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"" + text + "\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-n\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"credit\":1}}\n\n" +
		"data: [DONE]\n\n"
}

func sseTail(text string) string {
	return "data: {\"id\":\"chatcmpl-n\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"" + text + "\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-n\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23,\"credit\":2}}\n\n" +
		"data: [DONE]\n\n"
}

func TestNarrationRescuesPreviewTail(t *testing.T) {
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		if calls == 1 {
			return 200, ssePreview("现在检查文件："), true
		}
		return 200, sseTail("完成。"), true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, NarrationEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(narrationReqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if calls != 2 {
		t.Fatalf("upstream calls=%d want 2（首段+一次续写）", calls)
	}
	if !strings.Contains(body, "现在检查文件：") || !strings.Contains(body, "完成。") {
		t.Fatalf("SSE 应同时包含首段与续写段正文: %s", body)
	}
	if strings.Count(body, "[DONE]") != 1 {
		t.Fatalf("应只有一个 [DONE]: %s", body)
	}
	if !strings.Contains(body, `"total_tokens":25`) || !strings.Contains(body, `"credit":3`) {
		t.Fatalf("usage 应跨段合并（prompt 取末段 20 + completion 2+3 → total 25, credit 1+2=3）: %s", body)
	}
}

func TestNarrationStopsAfterMaxRescues(t *testing.T) {
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 200, ssePreview("我将继续："), true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, NarrationEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(narrationReqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls != 3 {
		t.Fatalf("upstream calls=%d want 3（1 首段 + 最多 2 次续写）", calls)
	}
}

func TestNarrationSkipsWithoutToolHistory(t *testing.T) {
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 200, ssePreview("我将继续："), true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, NarrationEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls != 1 {
		t.Fatalf("无工具历史不应续写: calls=%d", calls)
	}
}

func TestNarrationSkipsWhenYieldsToUser(t *testing.T) {
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 200, ssePreview("请确认是否继续？"), true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, NarrationEnabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(narrationReqBody)))
	if calls != 1 {
		t.Fatalf("向用户提问的收尾不应续写: calls=%d", calls)
	}
}

func TestNarrationDisabledByDefault(t *testing.T) {
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 200, ssePreview("现在检查文件："), true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(narrationReqBody)))
	if calls != 1 {
		t.Fatalf("默认未开启 narration: calls=%d", calls)
	}
}

func TestNarrationPredicates(t *testing.T) {
	if !narrationTailSuspends("现在检查文件：") {
		t.Fatal("冒号结尾应视为未说完")
	}
	if narrationTailSuspends("已经完成了。") {
		t.Fatal("句末标点应视为说完")
	}
	if !narrationTailPromises("我将开始修改代码") {
		t.Fatal("我将… 应视为承诺句")
	}
	if narrationTailPromises("这是最终结果") {
		t.Fatal("普通陈述不应视为承诺句")
	}
	if !yieldsToUser("请确认后继续", false) {
		t.Fatal("请确认 应视为让渡给用户")
	}
	if yieldsToUser("马上就好", false) {
		t.Fatal("普通陈述不应视为让渡")
	}
	if !narrationTailStructurallyOpen("```go\nfunc main() {") {
		t.Fatal("奇数个代码围栏应视为结构未闭合")
	}
	if narrationTailStructurallyOpen("```go\nfmt.Println()\n```") {
		t.Fatal("闭合代码块不应视为未闭合")
	}
	decl, turn := bodyToolShape([]byte(narrationReqBody))
	if !decl || !turn {
		t.Fatalf("tool shape declared=%v turn=%v want true/true", decl, turn)
	}
	if decl2, turn2 := bodyToolShape([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); decl2 || turn2 {
		t.Fatalf("无工具请求 shape=%v/%v want false/false", decl2, turn2)
	}
}
