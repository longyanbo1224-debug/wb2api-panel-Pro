package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 配置页 models.routes 文本框解析：match => target 行、注释行、非法行号。
func TestAppJSParseModelRoutes(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model routes parser test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function parseModelRoutes');
const end = src.indexOf('const DURATION_RE');
if (start < 0 || end < 0) throw new Error('parseModelRoutes not found');
const ctx = {};
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.parseModelRoutes = parseModelRoutes;', ctx);
const a = ctx.parseModelRoutes('fast => cn:deepseek-v4.1-flash\n# 注释\ngpt-* -> global:gpt-5.2\n\nbad line');
process.stdout.write(JSON.stringify(a));`
	f, err := os.CreateTemp(t.TempDir(), "routes-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("node model routes parser test failed: %v\n%s", err, out)
	}
	want := `{"routes":[{"match":"fast","target":"cn:deepseek-v4.1-flash"},{"match":"gpt-*","target":"global:gpt-5.2"}],"bad":[5]}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("parseModelRoutes=%s want %s", out, want)
	}
}

func TestConfigFormHasModelRoutesAndProtectionFields(t *testing.T) {
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	for _, name := range []string{
		"models_routes", "reserve_credits", "reserve_credits_soft", "daily_credit_limit",
		"model_quota_skip_percent", "min_dispatch_interval", "min_dispatch_jitter",
		"dispatch_max_wait", "restriction_hold_seconds",
	} {
		if !strings.Contains(html, `name="`+name+`"`) {
			t.Errorf("配置表单缺少控件 name=%q", name)
		}
	}
}
