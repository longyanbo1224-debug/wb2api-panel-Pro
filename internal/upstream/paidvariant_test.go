package upstream

import (
	"net/http"
	"strings"
	"testing"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
)

func TestPaidVariantInfosAndStash(t *testing.T) {
	byID := map[string]ModelInfo{
		"hy3":   {ID: "hy3", Name: "Hy3"},
		"hy3-x": {ID: "hy3-x", Name: "Hy3 Paid"},
	}
	lines := []v3RateLimitLine{
		{FreeID: "hy3", PaidID: "hy3-x"},
		{FreeID: "ghost", PaidID: "ghost-paid"}, // 目录里没有：跳过
		{FreeID: "x", PaidID: ""},               // 空 paidId：跳过
	}
	got := paidVariantInfos(lines, byID)
	if len(got) != 1 || got[0].ID != "hy3-x" || got[0].PaidVariantOf != "hy3" {
		t.Fatalf("paidVariantInfos=%+v want [hy3-x of hy3]", got)
	}

	c := &Client{}
	c.stashPaidVariants("cn", lines, byID)
	if nm := c.PaidVariantModels("cn"); len(nm) != 1 || nm[0].PaidVariantOf != "hy3" {
		t.Fatalf("PaidVariantModels(cn)=%+v", nm)
	}
	if nm := c.PaidVariantModels("global"); len(nm) != 0 {
		t.Fatalf("PaidVariantModels(global)=%+v want empty", nm)
	}
}

func TestFetchModelsStashesPaidVariants(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v3/config"):
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"hy3","name":"Hy3","maxInputTokens":200000,"maxOutputTokens":8192},
				{"id":"hy3-x","name":"Hy3 Paid","maxInputTokens":200000,"maxOutputTokens":8192}
			],"productFeaturesConfig":{"ModelRateLimitCap":{"lines":[
				{"displayName":"Hy3","freeId":"hy3","paidId":"hy3-x","allowPaidSwitch":true}
			]}}}}`), nil
		case strings.HasSuffix(r.URL.Path, "/console/enterprises/personal/models"):
			return jsonResp(200, `{"code":0,"data":{"models":[
				{"id":"hy3","name":"Hy3","maxInputTokens":200000,"maxOutputTokens":8192}
			],"agents":[{"name":"cli","models":["hy3"]}]}}`), nil
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			return jsonResp(404, `{}`), nil
		}
	})
	a := &auth.Auth{AccessToken: "at", UID: "u1", Domain: "copilot.tencent.com"}
	if _, err := c.FetchModels(a); err != nil {
		t.Fatalf("fetch models: %v", err)
	}
	paid := c.PaidVariantModels("cn")
	if len(paid) != 1 || paid[0].ID != "hy3-x" || paid[0].PaidVariantOf != "hy3" {
		t.Fatalf("PaidVariantModels(cn)=%+v want [hy3-x of hy3]", paid)
	}
}
