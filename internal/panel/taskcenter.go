// taskcenter.go 面板「任务中心」：全账号任务扫描 + 执行队列（可配并发）+
// 成长任务队列。
//
// 语义：
//   - 扫描（scan_all）：并发拉取每账号的成长任务列表（默认+小程序口径），
//     汇总出"未完成且可自动化"的待办清单（只读，不执行）。
//   - 执行队列（run_queue + queue）：把待办项按账号分组排队执行——账号内
//     串行（复用 per-account 锁，与单任务/一键完成互斥），账号间并发
//     （concurrency 信号量限制，默认 1）。队列状态可轮询。
package panel

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/pool"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/taskhist"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

// ---------------------------------------------------------------------------
// 扫描（只读）
// ---------------------------------------------------------------------------

// scanAccountItem 单账号扫描结果。
type scanAccountItem struct {
	UID       string          `json:"uid"`
	Nickname  string          `json:"nickname"`
	Growth    []upstream.Task `json:"growth,omitempty"`
	GrowthErr string          `json:"growth_error,omitempty"`
}

// growthPending 任务是否"未完成且可自动化"。
func growthPending(t upstream.Task) bool {
	if t.Claimed {
		return false
	}
	// 上游锁定的任务不出待办：Sequential 族每日零点解锁一环，刚做完上一环时
	// 下一环以下发但 locked 形态出现在列表里——扫进队列只会 accept 不落账报
	// 失败（每日锁定窗口），零点解锁后自然回到待办。其余 locked（上游未开放）
	// 同语义：不该被自动化尝试。
	if t.Locked {
		return false
	}
	if t.Target > 0 && t.Current >= t.Target {
		// 达标未领：也入队（队列执行后会自动领）——但仅限有自动化动作的任务，
		// 否则队列执行时会因 autoActionFor 为 nil 直接报错。
		return autoActionFor(t.TaskCode) != nil
	}
	return autoActionFor(t.TaskCode) != nil
}

// growthTasksAll 单账号全量成长任务：默认口径 ∪ 小程序口径，按 task_code 去重。
//
// 不能只打 mp 一记：实测 ListTasksMP（X-Client-Platform: miniprogram）返回的
// 列表更短——缺 Buddy_APP_Click 等仅在默认口径下发的常规任务。早先「mp 是默认
// 口径超集，只打一记省请求」的假设是错的，会让任务中心扫描漏掉默认口径独有的
// 可自动化任务（点「扫描」待办恒为 0，而账号池单号「任务」能领）。
//
// 2026-12-16 复测 17/17 个 CN 账号：mp ⊂ 默认口径（mp 恒缺 Buddy_APP_Click，
// 且没有任何默认口径之外的任务码）。所以扫描默认走 growthTasksForScanFast
// （只打默认口径一记，见那里注释），本函数留作「探到 mp 独有码」时的合并口径。
func (p *Panel) growthTasksAll(a *auth.Auth) ([]upstream.Task, error) {
	tasks, err := p.cfg.Upstream.ListTasks(a)
	if err != nil {
		// 默认口径失败时仍尽力合并 mp 口径（有则用，无则把默认口径的错误抛回去）。
		if mpTasks, mpErr := p.cfg.Upstream.ListTasksMP(a); mpErr == nil && len(mpTasks) > 0 {
			return mpTasks, nil
		}
		return nil, err
	}
	if mpTasks, mpErr := p.cfg.Upstream.ListTasksMP(a); mpErr == nil {
		seen := make(map[string]bool, len(tasks))
		for _, t := range tasks {
			seen[t.TaskCode] = true
		}
		for _, t := range mpTasks {
			if seen[t.TaskCode] {
				continue
			}
			tasks = append(tasks, t)
			seen[t.TaskCode] = true
		}
	}
	return tasks, nil
}

// growthTasksForScan 扫描 / 队列共用的任务列表拉取：默认口径 ∪ 小程序口径合并
// （口径互不包含，见 growthTasksAll 注释）。两记请求仍受上游任务列表全局节流
// 闸门（taskListMinGap）约束，并发只是把网络往返摊平。
func (p *Panel) growthTasksForScan(a *auth.Auth) ([]upstream.Task, error) {
	return p.growthTasksAll(a)
}

// mpProbeTTL 口径探针结论的保鲜期：口径构成是账号池级别的属性，一天几变，
// 15 分钟足够新鲜；过期重探一次（成本 2 记列表请求）。
const mpProbeTTL = 15 * time.Minute

// growthTasksForScanFast 扫描 / 队列的**提速版**拉取。
//
// 为什么能提速：每打一记任务列表都要过全局节流闸门（taskListMinGap，默认
// 600ms），所以整轮扫描耗时 ≈ 请求数 × 600ms。原来每个账号要打「默认口径 +
// mp 口径」两记 → 17 个账号 34 记 ≈ 20 秒。2026-12-16 实测 17/17 个 CN 账号
// 都是 mp ⊂ 默认口径（mp 恒缺 Buddy_APP_Click，且没有默认口径之外的任务码），
// 于是：先探一次（一个账号两记比对），若 mp 没有默认口径之外的任务码，其余
// 账号就只打默认口径一记 → 17 记 ≈ 10 秒；一旦探到 mp 独有码（上游口径变了，
// 例如 school_season 这类 mp 专属码重新下发），立刻回到两记合并，不漏任务。
func (p *Panel) growthTasksForScanFast(a *auth.Auth) ([]upstream.Task, error) {
	if p.mpProbeNeeded() {
		return p.growthTasksAll(a)
	}
	tasks, err := p.cfg.Upstream.ListTasks(a)
	if err != nil || len(tasks) == 0 {
		// 默认口径失败或空：回到合并口径（含 mp，且错误语义与原来一致）。
		return p.growthTasksAll(a)
	}
	return tasks, nil
}

// mpProbeNeeded 返回「本轮扫描是否需要为每个账号补打 mp 口径」。结论缓存
// mpProbeTTL，探针本身挑一个可扫的 CN 个人账号比对两记列表（2 记请求）。
// 探针失败一律返回 true（保守：宁可多打一记，也不要漏任务）。
func (p *Panel) mpProbeNeeded() bool {
	p.mpProbe.Lock()
	if p.mpProbe.set && time.Since(p.mpProbe.at) < mpProbeTTL {
		need := p.mpProbe.need
		p.mpProbe.Unlock()
		return need
	}
	p.mpProbe.Unlock()

	need := p.probeMPNeeded()
	p.mpProbe.Lock()
	p.mpProbe.set, p.mpProbe.need, p.mpProbe.at = true, need, time.Now()
	p.mpProbe.Unlock()
	return need
}

// probeMPNeeded 打一次探针：找一个可扫账号，比对「默认口径」与「mp 口径」的
// 任务码集合，返回 mp 是否有默认口径之外的任务码。
func (p *Panel) probeMPNeeded() bool {
	if p.cfg.Upstream == nil {
		return true
	}
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.IsGlobal() || a.IsEnterprise() {
			continue
		}
		def, err := p.cfg.Upstream.ListTasks(a)
		if err != nil {
			return true
		}
		mp, err := p.cfg.Upstream.ListTasksMP(a)
		if err != nil || len(mp) == 0 {
			return false
		}
		seen := make(map[string]bool, len(def))
		for _, t := range def {
			seen[t.TaskCode] = true
		}
		for _, t := range mp {
			if !seen[t.TaskCode] {
				log.Printf("panel: mp 口径出现默认口径之外的任务 %s → 扫描恢复两记合并", t.TaskCode)
				return true
			}
		}
		return false
	}
	return true
}

// tasksScanAll 扫描全部账号：成长任务（未完成+可自动化）。**后台跑，POST 立刻返回**。
// 一轮扫描是「账号数 × 任务列表闸门间隔」，17 个账号约 10 秒；同步等的话按钮
// 会卡在「扫描中…」上。现在 POST 只占位，前端轮询 /panel/api/tasks/scan_result
// 看「扫描中 5/17」，跑完那一次响应里带 accounts 直接渲染。
func (p *Panel) tasksScanAll(w http.ResponseWriter, r *http.Request) {
	states := p.cfg.Pool.List()
	total := 0
	for _, st := range states {
		if !st.Disabled {
			total++
		}
	}
	if !p.scanJob.begin(total) {
		run, done, tot := p.scanJob.snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "started": false, "running": run, "done": done, "total": tot,
		})
		return
	}
	go func() {
		defer p.scanJob.finish()
		items, pending := p.scanAllAccounts(states)
		p.scanMu.Lock()
		p.scanRes, p.scanPending = items, pending
		p.scanMu.Unlock()
		log.Printf("panel: 队列扫描完成：全部账号待办 %d 项", pending)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true, "running": true, "total": total})
}

// scanAllAccounts 扫描主体：并发拉每账号的任务列表，汇总待办。
func (p *Panel) scanAllAccounts(states []pool.Status) ([]scanAccountItem, int) {
	items := make([]scanAccountItem, len(states))
	var wg sync.WaitGroup
	// 并发上限 3：配合 upstream 任务列表全局节流闸门（相邻请求至少间隔
	// taskListMinGap），请求起跑仍被摊平，只让网络往返相互重叠、缩短总耗时。
	sem := make(chan struct{}, 3)
	for i, st := range states {
		if st.Disabled {
			continue
		}
		wg.Add(1)
		go func(i int, uid string) {
			defer wg.Done()
			defer p.scanJob.tick()
			sem <- struct{}{}
			defer func() { <-sem }()
			a := p.cfg.Pool.AuthByUID(uid)
			if a == nil {
				return
			}
			it := &items[i]
			it.UID, it.Nickname = uid, a.Nickname
			// D4 门控：global 账号无 CN 成长任务体系，不发起任何上游调用。
			if a.IsGlobal() {
				return
			}
			// 企业版门控：同上——企业版无个人成长体系（GET /v2/activity/growth/tasks
			// 上游 403「growth system is only available for personal users」）。
			if a.IsEnterprise() {
				return
			}
			// 任务列表：默认口径（探针判定 mp 口径无额外任务码时只打一记，见
			// growthTasksForScanFast；探到 mp 独有码则自动回到两记合并）。
			tasks, err := p.growthTasksForScanFast(a)
			if err != nil {
				it.GrowthErr = err.Error()
			} else {
				for _, t := range tasks {
					if growthPending(t) {
						it.Growth = append(it.Growth, t)
					}
				}
			}
		}(i, st.UID)
	}
	wg.Wait()
	pending := 0
	for _, it := range items {
		pending += len(it.Growth)
	}
	return items, pending
}

// tasksScanResult 扫描进度 + 最近一次扫描结果（前端轮询）。
// accounts 只在 running=false 时给（跑完那一次），避免前端拿半截结果渲染。
func (p *Panel) tasksScanResult(w http.ResponseWriter, r *http.Request) {
	run, done, total := p.scanJob.snapshot()
	resp := map[string]any{"ok": true, "running": run, "done": done, "total": total}
	if !run {
		p.scanMu.Lock()
		items, pending := p.scanRes, p.scanPending
		p.scanMu.Unlock()
		if items != nil {
			resp["accounts"] = items
			resp["pending_count"] = pending
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// 执行队列
// ---------------------------------------------------------------------------

// queueItem 队列执行单元。
type queueItem struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Kind     string `json:"kind"` // growth
	Code     string `json:"code"`
	// Credit/Energy 该任务奖励，随扫描带出供前端展示「做完能加多少」。
	Credit  int64  `json:"credit,omitempty"`
	Energy  int64  `json:"energy,omitempty"`
	Status  string `json:"status"` // pending | running | done | skipped | error
	Message string `json:"message,omitempty"`
}

// queueState 队列运行状态。Seq 每次启动 +1——前端只渲染"自己启动的那一轮"，
// 执行结束后的残留 items 不会覆盖后续的扫描结果视图。
type queueState struct {
	mu        sync.Mutex
	running   bool
	startedAt time.Time
	items     []queueItem
	conc      int
	seq       int
}

// Panel 队列字段在 Panel 结构体上（panel.go）由 initQueue 惰性初始化；
// 这里集中访问器，避免改动 New 构造链。
func (p *Panel) queue() *queueState {
	p.queueOnce.Do(func() { p.q = &queueState{} })
	return p.q
}

// tasksRunQueue 启动执行队列：{concurrency:1-4, growth:bool, school:bool}。
// 先做一次扫描，把全部待办项排队（growth 按账号内 autoActions 顺序执行，
// school 逐账号跑闭环），账号内串行、账号间受并发信号量约束。
func (p *Panel) tasksRunQueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Concurrency int  `json:"concurrency"`
		Growth      bool `json:"growth"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if !body.Growth {
		body.Growth = true
	}
	if body.Concurrency < 1 {
		body.Concurrency = 1
	}
	if body.Concurrency > 4 {
		body.Concurrency = 4
	}
	started, seq, msg := p.startGrowthQueue(body.Concurrency, body.Growth, taskhist.TriggerManual)
	switch {
	case seq == -1:
		writeErr(w, http.StatusConflict, msg)
	case !started:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": false, "message": msg})
	default:
		// 扫描现在也在后台跑（见 startGrowthQueue），所以这里没有条目可回：
		// 前端立刻开轮询，轮询里「running 但没有条目」会显示「正在扫描待办…」，
		// 扫描完的那一 tick 把待办表画出来。
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "started": true, "seq": seq, "scanning": true,
			"total": 0, "items": []queueItem{},
		})
	}
}

// startGrowthQueue 扫描全部账号待办并启动队列（HTTP「执行全部待办」与调度器
// growth 时点共用核心）。返回 (started, seq, msg)：seq==-1 表示队列已在执行
// （冲突）；started=false 时 msg 为无可执行待办的说明。并发夹取 [1,4]；
// growth 开关同 HTTP 入参语义。
//
// **扫描在后台 goroutine 里做**：扫描是「账号数 × 任务列表闸门间隔」（17 个
// 账号约 10 秒），同步做的话「执行全部待办」按钮要卡在「启动中…」上十几秒。
// 现在占位后立刻返回 seq，扫描完把条目填进队列状态，前端轮询自然接上。
func (p *Panel) startGrowthQueue(concurrency int, growth bool, trigger string) (started bool, seq int, msg string) {
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > 4 {
		concurrency = 4
	}
	q := p.queue()
	q.mu.Lock()
	if q.running {
		q.mu.Unlock()
		return false, -1, "队列正在执行中（可在任务中心查看进度）"
	}
	// 先占位：扫描（数秒级网络耗时）期间若并发再次触发，直接命中上面的 running
	// 判拒，避免两个 goroutine 同时启动互相覆盖 q.items/q.seq。无待办时回滚。
	q.running = true
	q.startedAt = time.Now()
	// seq 在"占位"这一刻就 +1、items 清空：扫描期间轮询拿到的是「新一轮已开始
	// 但还没有条目」，前端据此显示「正在扫描待办…」——既不会把上一轮的残留
	// 条目当成这一轮进度，也不会把刚扫描好的待办列表清成空状态。
	q.seq++
	seq = q.seq
	q.items = nil
	q.mu.Unlock()

	go p.scanThenRunQueue(concurrency, growth, trigger)
	return true, seq, ""
}

// scanThenRunQueue 后台扫描 + 启队列（startGrowthQueue 的 goroutine 主体）。
func (p *Panel) scanThenRunQueue(concurrency int, growth bool, trigger string) {
	q := p.queue()
	accts := p.scanQueueAccounts(growth)

	// 组装队列（账号分组，保持顺序）。
	var items []queueItem
	for _, one := range accts {
		for _, t := range one.grow {
			items = append(items, queueItem{UID: one.a.UID, Nickname: one.a.Nickname, Kind: "growth", Code: t.TaskCode, Credit: t.Credit, Energy: t.Energy, Status: "pending"})
		}
	}
	if len(items) == 0 {
		log.Printf("panel: 队列启动：无可执行待办（全部账号任务已完成）")
		q.mu.Lock()
		q.running = false
		q.startedAt = time.Time{}
		q.mu.Unlock()
		return
	}

	q.mu.Lock()
	q.items = items
	q.conc = concurrency
	q.mu.Unlock()

	p.runQueueItems(accts, items, concurrency, trigger)
	log.Printf("panel: 队列启动：%d 项（并发 %d，成长 %v）", len(items), concurrency, growth)
}

// scanQueueAccounts 队列前置扫描：每账号拉任务列表，筛出待办并按 autoActions
// 顺序排好（有前置依赖的排在前面）。
func (p *Panel) scanQueueAccounts(growth bool) []queueAccount {
	states := p.cfg.Pool.List()

	var accts []queueAccount
	var wg sync.WaitGroup
	var mu sync.Mutex
	// 并发上限 3：配合任务列表全局节流闸门，请求起跑仍被摊平，只重叠往返。
	sem := make(chan struct{}, 3)
	for _, st := range states {
		if st.Disabled {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		wg.Add(1)
		go func(a *auth.Auth) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			one := queueAccount{a: a}
			// D4 门控：global 账号无 CN 成长任务体系，不发起任何上游调用。
			if a.IsGlobal() {
				return
			}
			// 企业版门控：企业版无个人成长体系，任务端点上游一律 403。
			// 仅带 token_source=enterprise_switch 的个人号不门控（issue #240 实测可计分）。
			if a.IsEnterprise() {
				return
			}
			if growth {
				if tasks, err := p.growthTasksForScanFast(a); err == nil {
					for _, t := range tasks {
						if growthPending(t) {
							one.grow = append(one.grow, t)
						}
					}
					sort.Slice(one.grow, func(i, j int) bool { // 按 autoActions 顺序（依赖前置）
						return autoActionIndex(one.grow[i].TaskCode) < autoActionIndex(one.grow[j].TaskCode)
					})
				}
			}
			if len(one.grow) > 0 {
				mu.Lock()
				accts = append(accts, one)
				mu.Unlock()
			}
		}(a)
	}
	wg.Wait()
	return accts
}

// RunGrowthQueueOnce 调度器 growth 时点回调（sch.SetGrowthHook 挂载）：与
// 「执行全部待办」按钮完全同管线（成长，串行并发 1）。Sequential 族
// 每日零点解锁一环，此前只能手动扫描推进；此回调让链条每天自动走一环。
// 异步执行（startGrowthQueue 启动 goroutine 即返），已在跑/无待办安全跳过。
func (p *Panel) RunGrowthQueueOnce() {
	started, _, _ := p.startGrowthQueue(1, true, taskhist.TriggerSchedule)
	if started {
		log.Printf("panel: 定时成长任务队列已启动（后台扫描中）")
	}
}

// runQueueItems 队列执行主体：按账号分组，账号内串行（per-account 锁），
// 账号间并发（信号量）。每项结果写回队列状态。
func (p *Panel) runQueueItems(accts []queueAccount, items []queueItem, concurrency int, trigger string) {
	q := p.queue()
	defer func() {
		q.mu.Lock()
		q.running = false
		q.mu.Unlock()
		log.Printf("panel: 队列执行结束（共 %d 项）", len(items))
	}()

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, one := range accts {
		wg.Add(1)
		go func(one queueAccount) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// per-account 互斥：与单任务/一键完成共用一把锁。
			if !p.tryLockAccount(one.a.UID) {
				p.queueSet(q, one.a.UID, func(it *queueItem) {
					it.Status, it.Message = "skipped", "该账号有其它任务动作在执行，跳过"
				})
				return
			}
			defer p.unlockAccount(one.a.UID)
			// 前置：批量接受尚未接受的任务。上游对 not_accepted 的任务不计数——
			// 面板「一键完成」一直有这步，队列路径此前漏了（表现为上报 200 但进度
			// 一直 not_accepted、无法领奖）。失败不阻塞（行为事件才是进度判据）。
			if accepted := p.acceptPendingTasks(one.a); accepted > 0 {
				time.Sleep(reportGap) // 给上游状态流转留时间
			}
			for i := range q.items {
				uid, kind, code := q.snapshotAt(i)
				if uid != one.a.UID {
					continue
				}
				p.queueMarkAt(i, "running", "")
				var msg string
				var err error
				switch kind {
				case "growth":
					msg, err = p.runGrowthQueued(one.a, code)
				}
				if err != nil {
					p.queueMarkAt(i, "error", err.Error())
					p.noteTaskHist(one.a, taskhist.TaskTask, trigger, taskhist.StatusFailed, code, err.Error())
				} else {
					p.queueMarkAt(i, "done", msg)
					p.noteTaskHist(one.a, taskhist.TaskTask, trigger, growthNoteStatus(msg, nil), code, msg)
				}
				time.Sleep(reportGap) // 项间节流
			}
		}(one)
	}
	wg.Wait()
}

// queueAccount 队列执行的账号单元（runQueueItems 参数）。
type queueAccount struct {
	a    *auth.Auth
	grow []upstream.Task
}

// snapshotAt 锁内读条目三元组（避免锁外持有指针）。
func (q *queueState) snapshotAt(i int) (uid, kind, code string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.items[i].UID, q.items[i].Kind, q.items[i].Code
}

// queueMarkAt 按索引更新队列条目状态（条目数组固定不再增删）。
func (p *Panel) queueMarkAt(i int, status, msg string) {
	q := p.queue()
	q.mu.Lock()
	q.items[i].Status, q.items[i].Message = status, msg
	q.mu.Unlock()
}

// queueSet 按 uid 批量改状态。
func (p *Panel) queueSet(q *queueState, uid string, fn func(*queueItem)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].UID == uid {
			fn(&q.items[i])
		}
	}
}

// acceptPendingTasks 批量接受该账号未接受的任务，返回接受的个数（失败返回 0 不阻塞）。
func (p *Panel) acceptPendingTasks(a *auth.Auth) int {
	tasks, err := p.cfg.Upstream.ListTasks(a)
	if err != nil {
		return 0
	}
	var codes []string
	for _, t := range tasks {
		if !t.Claimed && !t.Locked && t.AcceptStatus != "accepted" && t.AcceptStatus != "completed" {
			codes = append(codes, t.TaskCode)
		}
	}
	if len(codes) == 0 {
		return 0
	}
	if err := p.cfg.Upstream.AcceptTasks(a, codes); err != nil {
		log.Printf("panel: 队列 accept uid=%s: %v（不阻塞）", a.UID, err)
		return 0
	}
	log.Printf("panel: 队列 accept uid=%s: 已接受 %d 个任务", a.UID, len(codes))
	return len(codes)
}

// runGrowthQueued 执行单个成长任务（动作 + 回读 + 自动领奖；与
// accountTaskAuto 同语义，结果以文字返回）。
func (p *Panel) runGrowthQueued(a *auth.Auth, code string) (string, error) {
	act := autoActionFor(code)
	if act == nil {
		return "", fmt.Errorf("任务 %s 无自动动作", code)
	}
	// taskByCode 已双口径（mp 专属码自动回落 mp 列表）。
	before, err := p.taskByCode(a, code)
	if err != nil {
		return "", err
	}
	if before == nil {
		return "该账号无此任务", nil
	}
	isMP := isMPTaskCode(code)
	if before.Claimed {
		return "已完成（已领取）", nil
	}
	msg, err := act.run(p, a)
	if err != nil {
		return "", err
	}
	var after *upstream.Task
	if isMP {
		after, _ = p.taskByCodeMP(a, code)
	} else {
		after, _ = p.taskByCodeWaiting(a, code)
	}
	if after != nil && after.Claimable {
		var credit, energy int64
		var cerr error
		if isMP {
			credit, energy, cerr = p.cfg.Upstream.ClaimRewardMP(a, code)
		} else {
			credit, energy, cerr = p.cfg.Upstream.ClaimReward(a, code)
		}
		switch {
		case cerr != nil:
			// 领奖失败必须说出来：此前 cerr 被静默丢弃，界面显示「完成」但积分没到账，
			// 用户只能等下一轮清扫才发现。宁可这一项标成失败，也不要报成功。
			return msg + "；达标但领奖失败：" + cerr.Error(), fmt.Errorf("领奖失败: %w", cerr)
		case credit > 0 || energy > 0:
			msg += fmt.Sprintf("；自动领奖 +%d 分 +%d 能", credit, energy)
		default:
			msg += "；奖励此前已领取"
		}
	}
	if after != nil {
		msg += "（进度 " + taskProgressText(after) + "）"
	}
	log.Printf("panel: 队列 growth uid=%s code=%s: %s", a.UID, code, msg)
	return msg, nil
}

// tasksQueueStatus 队列状态（轮询用）。
func (p *Panel) tasksQueueStatus(w http.ResponseWriter, r *http.Request) {
	q := p.queue()
	q.mu.Lock()
	defer q.mu.Unlock()
	items := make([]queueItem, len(q.items))
	copy(items, q.items)
	writeJSON(w, http.StatusOK, map[string]any{
		"running":    q.running,
		"total":      len(items),
		"conc":       q.conc,
		"started":    !q.startedAt.IsZero(),
		"started_at": q.startedAt,
		"seq":        q.seq,
		"items":      items,
	})
}

// schoolVouchers 我的券码：逐 CN 账号查开学季 /vouchers（3 并发，与 packages
// 同款限流），失败只在对应账号标 error。global 账号无开学季，不发上游调用。
func (p *Panel) schoolVouchers(w http.ResponseWriter, r *http.Request) {
	accts := p.cfg.Pool.List()
	type row struct {
		UID      string                   `json:"uid"`
		Nickname string                   `json:"nickname"`
		Vouchers []upstream.SchoolVoucher `json:"vouchers"`
		Err      string                   `json:"error,omitempty"`
	}
	out := make([]row, len(accts))
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, st := range accts {
		if st.Disabled {
			continue // 未占位，行末统一压掉
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		wg.Add(1)
		go func(i int, a *auth.Auth) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			it := row{UID: a.UID, Nickname: a.Nickname}
			switch {
			case a.IsGlobal():
				it.Err = "global realm（无开学季活动）"
			default:
				vs, err := p.cfg.Upstream.SchoolVouchers(a)
				if err != nil {
					it.Err = err.Error()
				} else {
					it.Vouchers = vs
				}
			}
			out[i] = it
		}(i, a)
	}
	wg.Wait()
	res := make([]row, 0, len(out))
	for _, it := range out {
		if it.UID != "" {
			res = append(res, it)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": res})
}
