package panel

import (
	"net/http"
	"strconv"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/taskhist"
)

// taskHistory GET /panel/api/task_history?uid=&task=&limit=
//
// 只读展示：写入在 scheduler（见 internal/taskhist）。默认 200 条、上限 1000。
// 有 uid/task 过滤时先全量取回再筛——先截断再过滤会让筛选结果看起来像历史缺失。
func (p *Panel) taskHistory(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TaskHistory == nil {
		writeErr(w, http.StatusNotImplemented, "task history not available")
		return
	}
	q := r.URL.Query()
	limit := 200
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	uid, task := q.Get("uid"), q.Get("task")
	f := taskhist.Filter{UID: uid, Task: task}
	if uid != "" || task != "" {
		f.Limit = 0 // 全量取回，下面再截
	} else {
		f.Limit = limit
	}
	rows, err := p.cfg.TaskHistory.Read(f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read task history: "+err.Error())
		return
	}
	out := make([]map[string]any, 0, limit)
	for _, e := range rows {
		if len(out) >= limit {
			break
		}
		out = append(out, map[string]any{
			"ts":       e.Time,
			"uid":      e.UID,
			"nickname": e.Nickname,
			"realm":    e.Realm,
			"task":     e.Task,
			"trigger":  e.Trigger,
			"ok":       e.OK,
			"status":   e.Status,
			"note":     e.Note,
		})
	}
	resp := map[string]any{"items": out, "count": len(out)}
	if err := p.cfg.TaskHistory.Err(); err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}
