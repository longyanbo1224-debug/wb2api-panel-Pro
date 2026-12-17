// modelimage.go 面板「逐模型图片输入开关」接口（models.image_input）。
//
// 语义（与 cmd/server 的 Config.Models.ImageInput、livecfg.Snapshot.ModelImageInput
// 完全一致）：
//   - 键不存在        = 不干预，按上游目录能力（supports_images）裁决；
//   - allow = true    = 强制允许图片输入（即使上游目录未标注视觉能力）；
//   - allow = false   = 强制关闭：/v1/models 抹掉 supports_images，带图请求在网关侧
//     直接回 400 image_input_disabled（不打上游、不占选号）。
//
// 落盘走注入的 SaveConfig 闭包（与配置页同一条路：校验 → 原子写盘 → livecfg 热应用），
// 所以开关点下去立即生效、不需要重启，且 config.json 里能看到 models.image_input。
package panel

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
)

// modelImageInputReq 单次开关请求。Allow 为 nil 表示「撤销覆盖，交回上游裁决」。
type modelImageInputReq struct {
	Model string `json:"model"`
	Allow *bool  `json:"allow"`
}

// splitRealmModel 把面板展示用的 "cn:glm-5.2" / "global:gpt-5.2" 拆成 realm + 裸名。
// 不带合法前缀时按裸名处理（写盘时由 livecfg 归一化成两域同时生效）。
func splitRealmModel(id string) (realm, bare string) {
	id = strings.TrimSpace(id)
	if prefix, rest, ok := strings.Cut(id, ":"); ok && (prefix == "cn" || prefix == "global") {
		return prefix, rest
	}
	return "", id
}

// setModelImageInput 设置 / 撤销单个模型的图片输入开关。
//
//	body: {"model":"cn:glm-5.2","allow":true|false|null}
//	resp: {"ok":true,"model":"cn:glm-5.2","allow":true|false|null,"overrides":N,"restart_required":[...]}
func (p *Panel) setModelImageInput(w http.ResponseWriter, r *http.Request) {
	if p.cfg.SaveConfig == nil || p.cfg.ConfigPath == "" {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	var req modelImageInputReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	_, bare := splitRealmModel(req.Model)
	if bare == "" {
		writeErr(w, http.StatusBadRequest, "model 不能为空")
		return
	}
	// 键按面板展示的完整 id 存（带域前缀时只作用于该域；裸名两域同时生效），
	// 与 livecfg.NormalizeModelImageInput 的归一化口径一致。
	key := strings.TrimSpace(req.Model)

	raw, err := os.ReadFile(p.cfg.ConfigPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read config: "+err.Error())
		return
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, "parse config: "+err.Error())
		return
	}
	models, _ := cfg["models"].(map[string]any)
	if models == nil {
		models = map[string]any{}
		cfg["models"] = models
	}
	overrides, _ := models["image_input"].(map[string]any)
	if overrides == nil {
		overrides = map[string]any{}
	}
	if req.Allow == nil {
		delete(overrides, key)
	} else {
		overrides[key] = *req.Allow
	}
	// 空 map 整体删掉：留着空对象会让 config.json 里出现一个没意义的键，
	// 且与「不干预」的语义等价，容易误导读配置的人。
	if len(overrides) == 0 {
		delete(models, "image_input")
	} else {
		models["image_input"] = overrides
	}

	out, err := json.Marshal(cfg)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "marshal config: "+err.Error())
		return
	}
	restartRequired, err := p.cfg.SaveConfig(out)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if restartRequired == nil {
		restartRequired = []string{}
	}
	state := any(nil)
	if req.Allow != nil {
		state = *req.Allow
	}
	log.Printf("panel: 模型 %s 图片输入开关 → %v（覆盖项 %d 个，已热生效）", key, state, len(overrides))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"model":            key,
		"allow":            state,
		"overrides":        len(overrides),
		"restart_required": restartRequired,
	})
}
