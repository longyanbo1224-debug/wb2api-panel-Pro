// zipx.go 账号凭证 ZIP 导出 / 导入 / 整批回滚。
//
// 与 exchange.go 的 cockpit JSON 导出的区别：ZIP 里是 auths 目录下的凭证文件
// **原样字节**（含嵌套形/扁平形、note、device_token 等全部字段），因此导入端
// 无需理解字段语义即可还原；manifest.json 只记录 UID 列表、数量与导出时间。
//
// 整批回滚：每次 ZIP 导入前把 auths 目录下全部 workbuddy-*.json 快照到
// data/zip_backups/<batch>/；回滚时把快照写回磁盘、删除本次新增的凭证文件，
// 并把池内状态同步到快照。只保留最近 maxZipBatches 批快照，避免目录无限增长。
package panel

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
)

// maxZipBatches 内存里保留的 ZIP 导入批次快照数量（磁盘同步保留同样数量）。
const maxZipBatches = 5

// zipImportBatch 一次 ZIP 导入的可回滚记录。
type zipImportBatch struct {
	ID      string
	Dir     string
	At      time.Time
	Imported int
	Skipped  int
}

var zipBatches = struct {
	mu    sync.Mutex
	items map[string]*zipImportBatch
	order []string
}{items: map[string]*zipImportBatch{}}

func rememberZipBatch(b *zipImportBatch) {
	zipBatches.mu.Lock()
	defer zipBatches.mu.Unlock()
	zipBatches.items[b.ID] = b
	zipBatches.order = append(zipBatches.order, b.ID)
	for len(zipBatches.order) > maxZipBatches {
		old := zipBatches.order[0]
		zipBatches.order = zipBatches.order[1:]
		if ob := zipBatches.items[old]; ob != nil {
			_ = os.RemoveAll(ob.Dir)
		}
		delete(zipBatches.items, old)
	}
}

func latestZipBatch() *zipImportBatch {
	zipBatches.mu.Lock()
	defer zipBatches.mu.Unlock()
	if len(zipBatches.order) == 0 {
		return nil
	}
	return zipBatches.items[zipBatches.order[len(zipBatches.order)-1]]
}

func lookupZipBatch(id string) *zipImportBatch {
	zipBatches.mu.Lock()
	defer zipBatches.mu.Unlock()
	if id == "" {
		if len(zipBatches.order) == 0 {
			return nil
		}
		id = zipBatches.order[len(zipBatches.order)-1]
	}
	return zipBatches.items[id]
}

// authFileRelevent 判断是否为账号凭证文件名（workbuddy-<uid>.json）。
func isAuthFileName(name string) bool {
	base := filepath.Base(name)
	if !strings.HasPrefix(base, "workbuddy-") || !strings.HasSuffix(base, ".json") {
		return false
	}
	uid := strings.TrimSuffix(strings.TrimPrefix(base, "workbuddy-"), ".json")
	return validImportUID(uid)
}

// exportZip 把池中每个账号的凭证文件原样打包为 ZIP，附 manifest.json。
func (p *Panel) exportZip(w http.ResponseWriter, r *http.Request) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	type item struct{ uid, path, name string }
	var files []item
	seen := map[string]bool{}
	for _, st := range p.cfg.Pool.List() {
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.FilePath == "" {
			continue
		}
		name := filepath.Base(a.FilePath)
		if seen[name] {
			continue
		}
		seen[name] = true
		files = append(files, item{st.UID, a.FilePath, name})
	}
	// 池外但落在 auths 目录里的凭证文件也一并带上（重启前遗留在磁盘的账号）。
	if p.cfg.AuthDir != "" {
		if entries, err := os.ReadDir(p.cfg.AuthDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !isAuthFileName(e.Name()) || seen[e.Name()] {
					continue
				}
				seen[e.Name()] = true
				files = append(files, item{uidOfAuthFile(e.Name()), filepath.Join(p.cfg.AuthDir, e.Name()), e.Name()})
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })

	uids := make([]string, 0, len(files))
	for _, f := range files {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "read auth file "+f.name+": "+err.Error())
			return
		}
		fw, err := zw.Create("auths/" + f.name)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "zip create: "+err.Error())
			return
		}
		if _, err := fw.Write(raw); err != nil {
			writeErr(w, http.StatusInternalServerError, "zip write: "+err.Error())
			return
		}
		uids = append(uids, f.uid)
	}
	manifest := map[string]any{
		"version":     1,
		"exported_at": time.Now().Format(time.RFC3339),
		"count":       len(files),
		"uids":        uids,
	}
	mw, _ := zw.Create("manifest.json")
	_ = json.NewEncoder(mw).Encode(manifest)
	if err := zw.Close(); err != nil {
		writeErr(w, http.StatusInternalServerError, "zip close: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="wb2api-accounts.zip"`)
	w.Header().Set("Content-Length", fmt.Sprint(buf.Len()))
	_, _ = w.Write(buf.Bytes())
}

func uidOfAuthFile(name string) string {
	return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(name), "workbuddy-"), ".json")
}

// importZipResult 单个凭证文件的导入结果。
type importZipResult struct {
	File string `json:"file"`
	UID  string `json:"uid,omitempty"`
	OK   bool   `json:"ok"`
	Err  string `json:"error,omitempty"`
}

// importZip 从 ZIP 批量导入账号凭证并保留整批回滚快照。
//
//	POST /panel/api/import/zip   （multipart：file=<zip>）
func (p *Panel) importZip(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "parse form: "+err.Error())
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing file field: "+err.Error())
		return
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 64<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read file: "+err.Error())
		return
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid zip: "+err.Error())
		return
	}

	type entry struct {
		name string
		uid  string
		raw  []byte
		a    *auth.Auth
	}
	var entries []entry
	var bad []importZipResult
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(f.Name)
		if base == "manifest.json" {
			continue
		}
		if strings.Contains(f.Name, "..") || !isAuthFileName(base) {
			bad = append(bad, importZipResult{File: f.Name, OK: false, Err: "ignored: not a workbuddy-<uid>.json entry"})
			continue
		}
		rc, err := f.Open()
		if err != nil {
			bad = append(bad, importZipResult{File: f.Name, OK: false, Err: "open: " + err.Error()})
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		rc.Close()
		if err != nil {
			bad = append(bad, importZipResult{File: f.Name, OK: false, Err: "read: " + err.Error()})
			continue
		}
		a, err := auth.Parse(data)
		if err != nil {
			bad = append(bad, importZipResult{File: f.Name, OK: false, Err: "parse: " + err.Error()})
			continue
		}
		uid := strings.TrimSpace(a.UID)
		if uid == "" {
			uid = uidOfAuthFile(base)
		}
		if !validImportUID(uid) || a.AccessToken == "" || a.RefreshToken == "" {
			bad = append(bad, importZipResult{File: f.Name, OK: false, Err: "missing required fields (uid/accessToken/refreshToken)"})
			continue
		}
		entries = append(entries, entry{name: base, uid: uid, raw: data, a: a})
	}
	if len(entries) == 0 {
		writeErr(w, http.StatusBadRequest, "no importable auth files in zip")
		return
	}

	// 快照：导入前 auths 目录下所有 workbuddy-*.json（用于整批回滚）。
	batchID := fmt.Sprintf("zip-%d", time.Now().UnixNano())
	dataDir := p.cfg.DataDir
	if dataDir == "" {
		dataDir = filepath.Join(filepath.Dir(p.cfg.AuthDir), "data")
	}
	batchDir := filepath.Join(dataDir, "zip_backups", batchID)
	before := map[string][]byte{}
	if p.cfg.AuthDir != "" {
		if err := os.MkdirAll(batchDir, 0o700); err != nil {
			writeErr(w, http.StatusInternalServerError, "create backup dir: "+err.Error())
			return
		}
		if entries, err := os.ReadDir(p.cfg.AuthDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !isAuthFileName(e.Name()) {
					continue
				}
				data, err := os.ReadFile(filepath.Join(p.cfg.AuthDir, e.Name()))
				if err != nil {
					writeErr(w, http.StatusInternalServerError, "backup "+e.Name()+": "+err.Error())
					return
				}
				before[e.Name()] = data
				if err := os.WriteFile(filepath.Join(batchDir, e.Name()), data, 0o600); err != nil {
					writeErr(w, http.StatusInternalServerError, "write backup "+e.Name()+": "+err.Error())
					return
				}
			}
		}
	}

	results := make([]importZipResult, 0, len(entries)+len(bad))
	results = append(results, bad...)
	imported, skipped := 0, len(bad)
	for _, en := range entries {
		target := filepath.Join(p.cfg.AuthDir, "workbuddy-"+en.uid+".json")
		if err := writeFileAtomic(target, en.raw, 0o600); err != nil {
			skipped++
			results = append(results, importZipResult{File: en.name, UID: en.uid, OK: false, Err: "save: " + err.Error()})
			continue
		}
		a := en.a
		a.FilePath = target
		if a.Realm() == "" {
			_, _ = a.BackfillRealm()
		}
		p.cfg.Pool.Add(a)
		p.cfg.Pool.Revive(en.uid)
		imported++
		results = append(results, importZipResult{File: en.name, UID: en.uid, OK: true})
	}
	b := &zipImportBatch{ID: batchID, Dir: batchDir, At: time.Now(), Imported: imported, Skipped: skipped}
	rememberZipBatch(b)
	log.Printf("panel: zip import %s total=%d imported=%d skipped=%d", batchID, len(entries)+len(bad), imported, skipped)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"batch":    batchID,
		"total":    len(entries) + len(bad),
		"imported": imported,
		"skipped":  skipped,
		"results":  results,
		"backup":   len(before),
	})
}

// importRollback 整批回滚上一次（或指定 batch 的）ZIP 导入：
//
//	POST /panel/api/import/rollback?id=<batch>   （id 缺省 = 最近一批）
func (p *Panel) importRollback(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	b := lookupZipBatch(id)
	if b == nil {
		writeErr(w, http.StatusNotFound, "no zip import batch to roll back")
		return
	}
	// 快照目录里存在的文件 = 导入前已有账号；不存在而又以 workbuddy-*.json 形式
	// 留在 auths 目录里的，就是本次导入新增的。
	snapFiles := map[string]bool{}
	entries, err := os.ReadDir(b.Dir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read backup: "+err.Error())
		return
	}
	restored, removed := 0, 0
	for _, e := range entries {
		if e.IsDir() || !isAuthFileName(e.Name()) {
			continue
		}
		snapFiles[e.Name()] = true
		raw, err := os.ReadFile(filepath.Join(b.Dir, e.Name()))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "read backup "+e.Name()+": "+err.Error())
			return
		}
		target := filepath.Join(p.cfg.AuthDir, e.Name())
		if err := writeFileAtomic(target, raw, 0o600); err != nil {
			writeErr(w, http.StatusInternalServerError, "restore "+e.Name()+": "+err.Error())
			return
		}
		if a, err := auth.Parse(raw); err == nil {
			a.FilePath = target
			p.cfg.Pool.Add(a)
		}
		restored++
	}
	if cur, err := os.ReadDir(p.cfg.AuthDir); err == nil {
		for _, e := range cur {
			if e.IsDir() || !isAuthFileName(e.Name()) || snapFiles[e.Name()] {
				continue
			}
			uid := uidOfAuthFile(e.Name())
			if p.cfg.Pool.Remove(uid) != nil {
				removed++
			}
			_ = os.Remove(filepath.Join(p.cfg.AuthDir, e.Name()))
		}
	}
	zipBatches.mu.Lock()
	delete(zipBatches.items, b.ID)
	for i, oid := range zipBatches.order {
		if oid == b.ID {
			zipBatches.order = append(zipBatches.order[:i], zipBatches.order[i+1:]...)
			break
		}
	}
	zipBatches.mu.Unlock()
	_ = os.RemoveAll(b.Dir)
	log.Printf("panel: zip rollback %s restored=%d removed=%d", b.ID, restored, removed)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "batch": b.ID, "restored": restored, "removed": removed})
}

// writeFileAtomic 写临时文件再 rename，避免半截凭证文件。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
