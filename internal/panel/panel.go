// Package panel 内嵌式 Web 管理面板：账号池总览、单号运维（解冻/禁用/签到/
// 刷新余额/移除）、浏览器内 OAuth 添加账号（免重启热加载进池）、手动批量
// 签到/保活，以及运行日志环形缓冲（镜像 log 包与 chat 表格日志）。
//
// 设计约束：
//   - 前端 go:embed 单文件（index.html），无任何外部构建依赖，与二进制同体部署；
//   - 鉴权复用网关 api_key（Bearer），与 /v1/* 同一口径；api_key 为空 = 不鉴权
//     （仅本机/私网使用）。面板 HTML 本身无秘密，可匿名加载，密钥只发给 /panel/api/*；
//   - 不改写既有池语义：所有运维操作落到 pool 已有入口（Revive/Disable/Remove...），
//     添加账号走 auth.SaveAtomic + pool.Add，重启后与 auths/ 目录天然对齐。
package panel

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/balance"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/credithist"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/httpauth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/livecfg"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/pool"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/reqlog"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/scheduler"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/taskhist"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/usage"
)

// Config 面板依赖（main 装配注入）。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	Scheduler *scheduler.Scheduler // 手动触发签到/保活；nil 时对应接口返回 501
	AuthDir   string               // OAuth 登录完成后凭证落盘目录
	DataDir   string               // 数据目录（ZIP 导入回滚快照等落盘位置；空 = AuthDir 的上级目录下 data）
	APIKey    string               // 空 = 不鉴权（与主服务同语义）；与 Live 同时给出时 Live 优先
	RedisMode string               // "upstash" / "noop"，仅观测透出
	Version   string               // 面板版本号（展示用）
	// Mode 运行模式："full"（完整网关，缺省）或 "tasks"（任务模式：不注册反代路由，
	// 只做签到/成长任务/活跃/旅行/夜猫子/保活）。面板据此隐藏反代专属页面。
	Mode string

	// Live 运行期可变配置（在线改配置立即生效）。
	Live *livecfg.Holder

	// ConfigPath config.json 路径与加载器（配置页读写用）。
	// LoadConfig 返回解析后的配置对象（前端展示/校验用，具体类型由 main 注入的闭包决定）；
	// nil 时配置页返回 501。
	ConfigPath string
	LoadConfig func() (any, error)
	// SaveConfig 校验并落盘配置，返回需要重启才能生效的字段列表；随后由 main 注入的
	// ApplyConfig 闭包完成热生效（池参数/排程/密钥/脱敏）。error 时配置不写盘。
	SaveConfig func(raw []byte) (restartRequired []string, err error)

	// StickyCount 返回粘性会话绑定数；nil 时报告 0。
	StickyCount func() int

	// Usage 逐请求用量记录器（nil = 用量接口返回 501）。
	Usage *usage.Recorder
	// Balance 余额趋势采样记录器（nil = 余额趋势接口返回 501）。
	Balance *balance.Recorder
	// RequestLog 请求指标与归档（nil = 对应接口返回 501）。
	RequestLog *reqlog.Recorder
	// TaskHistory 账号每日任务结构化历史（nil = 接口返回 501）。
	TaskHistory *taskhist.Store
	// ReleaseRestriction 解除 11140 连坐的全域暂停（nil = 无操作）。
	ReleaseRestriction func()
	// RestrictionRemaining 返回该域连坐暂停剩余时长（nil = 不支持查询）。
	RestrictionRemaining func(realm string) time.Duration
	// CreditHistory 积分变动账本（nil = 积分历史接口返回 501）。只读展示：
	// 留痕由余额查询路径（upstream.Client 的余额观察者）写入。
	CreditHistory *credithist.Ledger

	// ProbeFile 模型输出上限探测结果文件（scripts/probe_max_tokens.py --panel-out
	// 写入；空或文件不存在 = model_probes 端点返回空集，面板不显示任何实测标注）。
	// 只读展示：网关不解析、不依赖其内容做任何路由/出站决策。
	ProbeFile string
}

// Panel 管理面板 handler。挂载方式：外层 mux Handle("/panel/", panel)，
// 本 mux 的 pattern 均带 /panel 前缀（外层不做前缀剥离）。
type Panel struct {
	cfg     Config
	mux     *http.ServeMux
	started time.Time
	logs    *Ring

	// logins 进行中的 OAuth 设备授权会话（state → 会话信息）。
	// poll 成功或超时（loginTTL）后剔除；面板常驻进程，容量天然有界。
	loginMu sync.Mutex
	logins  map[string]loginSession

	// imports 导入进度（客户端自带 id → 导入过程中轮询同 id 看 7/15）。
	// 与 logins 同款：按 TTL 回收，容量天然有界。
	importMu sync.Mutex
	imports  map[string]*importProgress

	// taskMu/taskLocks 一键完成任务的 per-account 互斥：同一账号的任务动作
	// （单任务 / 全量）同时只允许一条在跑。重复点击直接返回 409"仍在执行"，
	// 而不是并发跑两遍浪费上游请求（动作虽幂等，expert 系每遍含 8 次真实对话）。
	// 不同账号之间不互斥（并行照旧）。TryLock 语义，锁条目常驻（账号数有界）。
	taskMu    sync.Mutex
	taskLocks map[string]*sync.Mutex

	// 任务中心执行队列（taskcenter.go）。
	queueOnce sync.Once
	q         *queueState

	// balJob / scanJob 两个长耗时动作的后台进度（jobs.go）：POST 立刻返回，
	// 前端轮询 /panel/api/balance_progress、/panel/api/tasks/scan_result 看进度。
	balJob  asyncJob
	scanJob asyncJob
	// scanMu 护住最近一次扫描结果（扫描完成后 poller 才拿得到条目）。
	scanMu      sync.Mutex
	scanRes     []scanAccountItem
	scanPending int

	// mpProbe 缓存「小程序口径是否还有默认口径没有的任务码」的探针结论
	// （taskcenter.go）：结论为「没有」时扫描每号只打一记列表请求，实测把
	// 17 个账号的扫描从 34 记请求（≈20s）降到 17 记（≈10s）。
	mpProbe struct {
		sync.Mutex
		set  bool
		need bool
		at   time.Time
	}
}

// tryLockAccount 尝试锁定账号的任务执行；已在执行返回 false。
func (p *Panel) tryLockAccount(uid string) bool {
	p.taskMu.Lock()
	if p.taskLocks == nil {
		p.taskLocks = make(map[string]*sync.Mutex)
	}
	mu := p.taskLocks[uid]
	if mu == nil {
		mu = &sync.Mutex{}
		p.taskLocks[uid] = mu
	}
	p.taskMu.Unlock()
	return mu.TryLock()
}

// unlockAccount 释放账号任务锁（与 tryLockAccount 配对）。
func (p *Panel) unlockAccount(uid string) {
	p.taskMu.Lock()
	mu := p.taskLocks[uid]
	p.taskMu.Unlock()
	if mu != nil {
		mu.Unlock()
	}
}

// loginTTL 授权 URL 的最长有效期：超时的 state 直接回收，
// 防止"开了添加账号弹窗就走开"的会话永久滞留。
const loginTTL = 15 * time.Minute

// loginSession 进行中的 OAuth 会话：创建时刻 + realm（cn/global，用于落盘与端点切换）。
type loginSession struct {
	created time.Time
	realm   string // "cn" / "global"，缺省 cn
}

// New 构建面板。
func New(cfg Config) *Panel {
	if cfg.RedisMode == "" {
		cfg.RedisMode = "noop"
	}
	p := &Panel{
		cfg:     cfg,
		mux:     http.NewServeMux(),
		started: time.Now(),
		logs:    NewRing(500),
		logins:  map[string]loginSession{},
	}
	p.routes()
	return p
}

// Logs 返回日志环形缓冲（main 经 MultiWriter 镜像 log 与 chat 表格日志进来）。
func (p *Panel) Logs() *Ring { return p.logs }

func (p *Panel) routes() {
	p.mux.HandleFunc("GET /panel/{$}", p.index)
	p.mux.HandleFunc("GET /panel/app.js", p.appScript)
	p.mux.HandleFunc("GET /panel/theme.css", p.themeStyle)
	p.mux.HandleFunc("GET /panel/mobile.css", p.mobileStyle)
	p.mux.HandleFunc("GET /panel/mobile.js", p.mobileScript)
	p.mux.HandleFunc("GET /panel/api/overview", p.withAuth(p.overview))
	p.mux.HandleFunc("GET /panel/api/logs", p.withAuth(p.logsHandler))
	p.mux.HandleFunc("GET /panel/api/request_metrics", p.withAuth(p.requestMetrics))
	p.mux.HandleFunc("GET /panel/api/request_logs", p.withAuth(p.requestLogs))
	p.mux.HandleFunc("GET /panel/api/credit_history", p.withAuth(p.creditHistory))
	p.mux.HandleFunc("GET /panel/api/balance_history", p.withAuth(p.balanceHistory))
	p.mux.HandleFunc("GET /panel/api/models", p.withAuth(p.models))
	p.mux.HandleFunc("POST /panel/api/models/image_input", p.withAuth(p.setModelImageInput))
	p.mux.HandleFunc("POST /panel/api/login/start", p.withAuth(p.loginStart))
	p.mux.HandleFunc("GET /panel/api/login/poll", p.withAuth(p.loginPoll))
	p.mux.HandleFunc("GET /panel/api/login/regions", p.withAuth(p.loginRegions))
	p.mux.HandleFunc("POST /panel/api/import/cockpit", p.withAuth(p.importCockpit))
	p.mux.HandleFunc("GET /panel/api/import/status", p.withAuth(p.importStatus))
	// 账号交换：导出（含备注）与备注写入。备注落在 auth 文件里，随账号迁移。
	p.mux.HandleFunc("GET /panel/api/export/cockpit", p.withAuth(p.exportCockpit))
	p.mux.HandleFunc("GET /panel/api/export/zip", p.withAuth(p.exportZip))
	p.mux.HandleFunc("POST /panel/api/import/zip", p.withAuth(p.importZip))
	p.mux.HandleFunc("POST /panel/api/import/rollback", p.withAuth(p.importRollback))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/note", p.withAuth(p.accountNote))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/revive", p.withAuth(p.accountRevive))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/clear_cooldown", p.withAuth(p.accountClearCooldown))
	p.mux.HandleFunc("GET /panel/api/task_history", p.withAuth(p.taskHistory))
	p.mux.HandleFunc("POST /panel/api/restriction/release", p.withAuth(p.restrictionRelease))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/disable", p.withAuth(p.accountDisable))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/pause", p.withAuth(p.accountPause))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/resume", p.withAuth(p.accountResume))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/checkin", p.withAuth(p.accountCheckin))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/balance", p.withAuth(p.accountBalance))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/remove", p.withAuth(p.accountRemove))
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/tasks", p.withAuth(p.accountTasks))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/accept", p.withAuth(p.accountTaskAccept))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/accept_all", p.withAuth(p.taskAcceptAll))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/claim", p.withAuth(p.accountTaskClaim))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/auto", p.withAuth(p.accountTaskAuto))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/auto_all", p.withAuth(p.accountTaskAutoAll))
	p.mux.HandleFunc("POST /panel/api/tasks/scan_all", p.withAuth(p.tasksScanAll))
	p.mux.HandleFunc("GET /panel/api/tasks/scan_result", p.withAuth(p.tasksScanResult))
	p.mux.HandleFunc("POST /panel/api/tasks/run_queue", p.withAuth(p.tasksRunQueue))
	p.mux.HandleFunc("GET /panel/api/tasks/queue", p.withAuth(p.tasksQueueStatus))
	p.mux.HandleFunc("GET /panel/api/school/vouchers", p.withAuth(p.schoolVouchers))
	p.mux.HandleFunc("POST /panel/api/checkin_all", p.withAuth(p.checkinAll))
	p.mux.HandleFunc("POST /panel/api/travel_all", p.withAuth(p.travelAll))
	p.mux.HandleFunc("POST /panel/api/activity_all", p.withAuth(p.activityAll))
	p.mux.HandleFunc("POST /panel/api/keepalive_all", p.withAuth(p.keepaliveAll))
	p.mux.HandleFunc("POST /panel/api/balance_all", p.withAuth(p.balanceAll))
	p.mux.HandleFunc("GET /panel/api/balance_progress", p.withAuth(p.balanceProgress))
	p.mux.HandleFunc("GET /panel/api/packages", p.withAuth(p.packages))
	p.mux.HandleFunc("GET /panel/api/usage", p.withAuth(p.usage))
	p.mux.HandleFunc("POST /panel/api/usage/save", p.withAuth(p.usageSave))
	p.mux.HandleFunc("GET /panel/api/model_probes", p.withAuth(p.modelProbes))
	p.mux.HandleFunc("GET /panel/api/config", p.withAuth(p.getConfig))
	p.mux.HandleFunc("POST /panel/api/config", p.withAuth(p.saveConfig))
	p.mux.HandleFunc("GET /panel/api/compensation", p.withAuth(p.compensation))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/compensation", p.withAuth(p.accountCompensationClaim))
	p.mux.HandleFunc("POST /panel/api/compensation_all", p.withAuth(p.compensationAll))
}

// ServeHTTP 统一入口：先写安全响应头再分发，保证页面、静态资源、API
// 与 401 错误响应全都带上（API 也可能在浏览器里被直接打开）。
func (p *Panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	p.mux.ServeHTTP(w, r)
}

// withAuth 与 server 包同口径的 Bearer 鉴权（经 httpauth 常量时间比较）；
// api_key 为空时放行。密钥经 livecfg 快照读取：面板里改了 api_key，下一个请求
// 即用新值（无需重启）。
func (p *Panel) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !httpauth.VerifyBearer(r, p.apiKey()) {
			writeErr(w, http.StatusUnauthorized, "invalid_api_key")
			return
		}
		next(w, r)
	}
}

// apiKey 当前生效密钥（Live 优先，回落静态字段）。
func (p *Panel) apiKey() string {
	if p.cfg.Live != nil {
		return p.cfg.Live.Load().APIKey
	}
	return p.cfg.APIKey
}

// runMode 运行模式，缺省 "full"（未注入 Mode 的裸用/测试路径）。
func (p *Panel) runMode() string {
	if p.cfg.Mode == "" {
		return "full"
	}
	return p.cfg.Mode
}

// expiringSoonWindow 返回调度器当前生效的快过期路由窗口；测试面板无调度器时返回 0。
func (p *Panel) expiringSoonWindow() time.Duration {
	if p.cfg.Scheduler == nil {
		return 0
	}
	return p.cfg.Scheduler.ExpiringSoonWindow()
}

// poolExpiryBuckets 把 upstream 的按日到期批次转换为 pool 结构。两个包字段同构，
// 手工转换是为了不让底层 pool 反向依赖 upstream。
func poolExpiryBuckets(in []upstream.ExpiryBucket) []pool.ExpiryBucket {
	if len(in) == 0 {
		return nil
	}
	out := make([]pool.ExpiryBucket, len(in))
	for i, b := range in {
		out[i] = pool.ExpiryBucket{Date: b.Date, ExpireAt: b.ExpireAt, Remain: b.Remain}
	}
	return out
}

// ---------------------------------------------------------------------------
// 只读接口
// ---------------------------------------------------------------------------

// overview 总览：池计数 + 每账号状态 + 面板元信息。
func (p *Panel) overview(w http.ResponseWriter, r *http.Request) {
	// 用 WithPaused 而不是 CountsDetailed：后者把暂停号并进 disabled（/status 的
	// 「不可用」口径），而概况卡片要分开展示（issue #125）。
	total, healthy, cooling, disabled, paused, inFlightFull := p.cfg.Pool.CountsDetailedWithPaused()
	sticky := 0
	if p.cfg.StickyCount != nil {
		sticky = p.cfg.StickyCount()
	}
	accounts := p.cfg.Pool.List()
	// 今日新增积分来自积分账本（账号池卡片上的「今日 +N」）。账本只存 uid，
	// 这里按池快照回填，避免前端为这一列再拉整本流水。
	if gains := p.todayCreditGain(); len(gains) > 0 {
		for i := range accounts {
			accounts[i].CreditsTodayGain = gains[accounts[i].UID]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":         p.cfg.Version,
		"mode":            p.runMode(),
		"uptime_sec":      int(time.Since(p.started).Seconds()),
		"auth_required":   p.apiKey() != "",
		"redis_mode":      p.cfg.RedisMode,
		"sticky_sessions": sticky,
		"total":           total,
		"healthy":         healthy,
		"cooling":         cooling,
		"disabled":        disabled,
		"paused":          paused,
		"in_flight_full":  inFlightFull,
		"accounts":        accounts,
		// model_locks 模型级限流全清单（哪些模型不能用、锁了几个号、还要锁多久）：
		// 与 accounts 的账号池视图互补，前端「模型锁池」表直接渲染。无锁时为 null。
		"model_locks": p.cfg.Pool.ModelLockView(),
		// 到期提醒快照的节奏与年龄：界面轮询是 5 秒级，但卡片数据只随余额后台刷新
		// 更新（默认每 5 分钟）——把这两个数透出，前端才能如实标注「x 分钟前更新」。
		"balance_refresh_sec":  p.balanceRefreshSec(),
		"balance_refreshed_at": p.balanceRefreshedAt(),
		// 11140 连坐全域暂停：剩余秒数（0 = 正常派发）。前端据此显示横幅与「解除暂停」。
		"restriction_cn_sec":     p.restrictionRemainingSec("cn"),
		"restriction_global_sec": p.restrictionRemainingSec("global"),
	})
}

// todayCreditGain 各账号今日（本地自然日）新增积分，只统计正向变动。
// 复用 summarizeCredits 的日界口径，避免“今天”在两个接口里定义漂移。
func (p *Panel) todayCreditGain() map[string]int64 {
	if p.cfg.CreditHistory == nil {
		return nil
	}
	sum := summarizeCredits(p.cfg.CreditHistory.Read(0), nil, "", time.Time{}, nil)
	out := make(map[string]int64, len(sum.Accounts))
	for _, a := range sum.Accounts {
		if a.TodayGain > 0 {
			out[a.UID] = a.TodayGain
		}
	}
	return out
}

// restrictionRemainingSec 某域 11140 连坐暂停剩余秒数（无回调 = 0）。
func (p *Panel) restrictionRemainingSec(realm string) int {
	if p.cfg.RestrictionRemaining == nil {
		return 0
	}
	if d := p.cfg.RestrictionRemaining(realm); d > 0 {
		return int(d / time.Second)
	}
	return 0
}

// balanceRefreshSec 余额后台刷新间隔（秒）；无调度器/未开启时为 0。
func (p *Panel) balanceRefreshSec() int {
	if p.cfg.Scheduler == nil {
		return 0
	}
	return int(p.cfg.Scheduler.BalanceInterval() / time.Second)
}

// balanceRefreshedAt 最近一次后台余额刷新完成时刻；无调度器或尚未跑过为零值。
func (p *Panel) balanceRefreshedAt() time.Time {
	if p.cfg.Scheduler == nil {
		return time.Time{}
	}
	return p.cfg.Scheduler.BalanceRefreshedAt()
}

// logsHandler 返回日志环形缓冲快照（时间升序，含频道标记 chat/task/sys）。
func (p *Panel) logsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"entries": p.logs.Snapshot()})
}

// requestMetrics 返回进程内请求指标、最近 100 条与归档状态。
func (p *Panel) requestMetrics(w http.ResponseWriter, r *http.Request) {
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	writeJSON(w, http.StatusOK, p.cfg.RequestLog.Snapshot())
}

// requestLogs 从 JSONL 归档读取最近请求；limit 默认 200、最大 1000。
// 支持按 outcome/account/model/client_ip/user_agent 过滤（字符串字段为包含匹配）
// 与 from/to 时间区间（闭区间，unix 秒或 RFC3339）——面板「运行日志」的筛选框、
// 来源查询与「今天 / 自定义区间」都走这里。
func (p *Panel) requestLogs(w http.ResponseWriter, r *http.Request) {
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	q := r.URL.Query()
	rows, err := p.cfg.RequestLog.ReadArchive(limit, reqlog.Filter{
		Outcome:   q.Get("outcome"),
		Account:   q.Get("account"),
		Model:     q.Get("model"),
		ClientIP:  q.Get("client_ip"),
		UserAgent: q.Get("user_agent"),
		From:      parseTimeParam(q.Get("from")),
		To:        parseTimeParam(q.Get("to")),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 空结果回 []（而不是 JSON null）：前端把 null 与"归档关闭"混在一起会走错分支，
	// 显示成不满足筛选条件的最近请求。
	if rows == nil {
		rows = []reqlog.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": rows, "limit": limit})
}

// creditAccountSum 单账号积分汇总：今日（本地自然日）与累计的获取/消耗。
// 涨与消耗分开统计：净额（涨−消耗）无法说明"领了多少、花掉多少"。
type creditAccountSum struct {
	UID     string `json:"uid"`
	Account string `json:"account"`
	// Note 账号备注（auth 文件 note 键，读取时由池快照填充）。
	Note       string `json:"note,omitempty"`
	TodayGain  int64  `json:"today_gain"`
	TodaySpent int64  `json:"today_spent"`
	TotalGain  int64  `json:"total_gain"`
	TotalSpent int64  `json:"total_spent"`
}

// creditSummary 积分汇总：全池今日/累计 + 逐账号明细。
// 累计取自账本的持久 Tally（不受流水条数上限影响），Since 为开始记录的时间。
type creditSummary struct {
	TodayGain  int64              `json:"today_gain"`
	TodaySpent int64              `json:"today_spent"`
	TotalGain  int64              `json:"total_gain"`
	TotalSpent int64              `json:"total_spent"`
	Since      time.Time          `json:"since,omitempty"`
	Accounts   []creditAccountSum `json:"accounts"`
}

// summarizeCredits 汇总流水与累计（entries 为 Read 的新的在前顺序）。
// 今日涨/消耗来自流水；累计涨/消耗来自 since/totals（流水截断不影响）。
// seed 为池内 uid→昵称：即使今日无变动也列出该账号，明细才不会"缺号"。
// uid 非空时只统计该账号（与 entries 的 uid 过滤同口径）。
func summarizeCredits(entries []credithist.Entry, seed map[string]string, uid string, since time.Time, totals map[string]credithist.Tally) creditSummary {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	byUID := make(map[string]*creditAccountSum, len(seed))
	get := func(id string) *creditAccountSum {
		s := byUID[id]
		if s == nil {
			s = &creditAccountSum{UID: id, Account: seed[id]}
			if s.Account == "" {
				s.Account = id
			}
			if t, ok := totals[id]; ok {
				s.TotalGain, s.TotalSpent = t.Gain, t.Spent
			}
			byUID[id] = s
		}
		return s
	}
	for id := range seed {
		if uid == "" || id == uid {
			get(id)
		}
	}
	for id := range totals {
		if uid != "" && id != uid {
			continue
		}
		get(id)
	}
	var sum creditSummary
	for id, t := range totals {
		if uid != "" && id != uid {
			continue
		}
		sum.TotalGain += t.Gain
		sum.TotalSpent += t.Spent
	}
	for _, e := range entries {
		if uid != "" && e.UID != uid {
			continue
		}
		if e.Time.Before(dayStart) {
			continue
		}
		a := get(e.UID)
		if e.Delta > 0 {
			sum.TodayGain += e.Delta
			a.TodayGain += e.Delta
		} else {
			sum.TodaySpent -= e.Delta
			a.TodaySpent -= e.Delta
		}
	}
	sum.Since = since
	if sum.Since.IsZero() && len(entries) > 0 {
		sum.Since = entries[len(entries)-1].Time // 新的在前：末条最早
	}
	sum.Accounts = make([]creditAccountSum, 0, len(byUID))
	for _, a := range byUID {
		sum.Accounts = append(sum.Accounts, *a)
	}
	sort.Slice(sum.Accounts, func(i, j int) bool {
		a, b := sum.Accounts[i], sum.Accounts[j]
		if a.TodayGain != b.TodayGain {
			return a.TodayGain > b.TodayGain
		}
		if a.TotalGain != b.TotalGain {
			return a.TotalGain > b.TotalGain
		}
		return a.Account < b.Account
	})
	return sum
}

// creditChartDays 每日增减图最多展示的天数（只数有记录的自然日，空白日不补）。
const creditChartDays = 7

// creditDay 某自然日的积分获取 / 消耗合计。
type creditDay struct {
	Day   string `json:"day"`
	Gain  int64  `json:"gain"`
	Spent int64  `json:"spent"`
}

// creditDaily 按自然日汇总**整本流水**，升序返回最近 creditChartDays 天。
// 明细受「条数」下拉截断，图表若用同一份截断结果会把半天画成整天（曾把
// 11-04 的 +2482 显示成 0）——所以这里始终吃 Read(0) 的全量，且上限在服务端。
func creditDaily(entries []credithist.Entry, uid string) []creditDay {
	byDay := map[string]*creditDay{}
	for _, e := range entries {
		if uid != "" && e.UID != uid {
			continue
		}
		day := e.Time.In(time.Local).Format("2006-01-02")
		d := byDay[day]
		if d == nil {
			d = &creditDay{Day: day}
			byDay[day] = d
		}
		if e.Delta > 0 {
			d.Gain += e.Delta
		} else {
			d.Spent -= e.Delta
		}
	}
	days := make([]creditDay, 0, len(byDay))
	for _, d := range byDay {
		days = append(days, *d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Day < days[j].Day })
	if len(days) > creditChartDays {
		days = days[len(days)-creditChartDays:]
	}
	return days
}

// creditHistory 返回积分变动流水（新的在前），供「运行日志 → 积分历史」展示。
// limit 默认 200、上限 1000（与 requestLogs 同口径）；可带 uid 精确过滤。
// 账号昵称在读取时用池快照填充——账本只存 uid，上游改名后旧流水也跟着更新，
// 且留痕路径不必碰 auth 的昵称锁。
// balanceHistory 返回余额采样序列（定时驱动，30 分钟一个点），供「余额趋势」视图
// 画折线。与 creditHistory 的账本流水不同：这里记录的是某时刻的存量水位。
func (p *Panel) balanceHistory(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Balance == nil {
		writeErr(w, http.StatusNotImplemented, "balance recorder not available")
		return
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	if days > 30 {
		days = 30
	}
	// 昵称与域仅用于展示，取自池快照（不含任何凭证）；必须在 Snapshot 前注入，
	// 因为返回结构里 series 已按 uid 分组、展示元数据是临时挂上去的。
	if p.cfg.Pool != nil {
		for _, st := range p.cfg.Pool.List() {
			if st.Nickname != "" {
				p.cfg.Balance.SetName(st.UID, st.Nickname)
			}
			if st.Realm != "" {
				p.cfg.Balance.SetRealm(st.UID, st.Realm)
			}
		}
	}
	series, now := p.cfg.Balance.Snapshot(time.Now().AddDate(0, 0, -days))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"now":    now.Format(time.RFC3339),
		"days":   days,
		"series": series,
	})
}

func (p *Panel) creditHistory(w http.ResponseWriter, r *http.Request) {
	if p.cfg.CreditHistory == nil {
		writeErr(w, http.StatusNotImplemented, "credit history not available")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	uid := r.URL.Query().Get("uid")
	nicks := p.nicknames()
	// 汇总的账号种子用池全量 uid（含无昵称的账号）；nicknames() 只收有昵称的条目，
	// 直接拿它当种子会让未命名账号在「今日无变动」时从汇总表里消失。
	seed := make(map[string]string)
	notes := make(map[string]string)
	if p.cfg.Pool != nil {
		for _, s := range p.cfg.Pool.List() {
			seed[s.UID] = s.Nickname
			if s.Note != "" {
				notes[s.UID] = s.Note
			}
		}
	}
	// 汇总需要整本流水，故总是全量取回（账本上限默认 2000 条，拷贝成本可忽略）；
	// 输出条目再按 uid/limit 截断。累计取自持久 Tally，不受该上限影响。
	all := p.cfg.CreditHistory.Read(0)
	since, totals := p.cfg.CreditHistory.Lifetime()
	out := make([]map[string]any, 0, limit)
	for _, e := range all {
		if uid != "" && e.UID != uid {
			continue
		}
		out = append(out, map[string]any{
			"time":    e.Time,
			"uid":     e.UID,
			"account": nicks[e.UID],
			"note":    notes[e.UID],
			"delta":   e.Delta,
			"before":  e.Before,
			"after":   e.After,
		})
		if len(out) >= limit {
			break
		}
	}
	// 汇总行同样带上备注：账号列展示「昵称（备注）」，与明细同口径。
	sum := summarizeCredits(all, seed, uid, since, totals)
	for i := range sum.Accounts {
		sum.Accounts[i].Note = notes[sum.Accounts[i].UID]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": out,
		"limit":   limit,
		"summary": sum,
		"daily":   creditDaily(all, uid),
	})
}

// nicknames 池内 uid → 昵称映射（仅展示用，不含任何凭证）。
func (p *Panel) nicknames() map[string]string {
	nicks := map[string]string{}
	if p.cfg.Pool == nil {
		return nicks
	}
	for _, s := range p.cfg.Pool.List() {
		if s.Nickname != "" {
			nicks[s.UID] = s.Nickname
		}
	}
	return nicks
}

// models 实时查询上游模型列表与 reasoning 实际档位（直连上游，不读路由层 1h 缓存）：
// 回答"该模型到底支持哪几档思考"。顺带刷新 client 的 effort 降级能力缓存。
// 与 /v1/models 同口径的双域输出：CN 域模型加 "cn:" 前缀、global 域加 "global:" 前缀
// （gateway 路由协议，前端显示的 id 就是调用时要填的完整 model 值）。
// 各域独立探测、独立容错：某域无可用账号则整域跳过；两域全空时才报错
// （有错误明细回 502，一个账号都没有回 503）。
func (p *Panel) models(w http.ResponseWriter, r *http.Request) {
	out := make([]map[string]any, 0)
	var fetchErrs []string

	// CN 域：有可用 CN 账号才查（此前无条件 Pool.Pick()+FetchModels——选中 global
	// 账号时打 CN 端点必然失败，混合池表现为偶发 502，纯 global 池必炸）。
	if uids := p.cfg.Pool.AvailableUIDsForRealm("cn"); len(uids) > 0 {
		if acct := p.cfg.Pool.AuthByUID(uids[0]); acct != nil {
			infos, err := p.cfg.Upstream.FetchModels(acct)
			if err != nil {
				fetchErrs = append(fetchErrs, "cn: "+err.Error())
			} else {
				seen := make(map[string]bool, len(infos))
				for _, mi := range infos {
					seen[mi.ID] = true
					e := panelModelEntry("cn", mi, mi.Efforts, mi.DefaultEffort, p.cfg.Upstream.HTTP)
					if mi.PaidVariantOf != "" {
						e["paid_variant_of"] = "cn:" + mi.PaidVariantOf
					}
					p.applyImageInputOverride(e, "cn", mi.ID)
					out = append(out, e)
				}
				// 付费变体（ModelRateLimitCap.paidId）：客户端菜单把它并进免费行，面板
				// 单列展示（带 paid_variant_of 标记）；同 id 已在目录里时不重复追加。
				for _, mi := range p.cfg.Upstream.PaidVariantModels("cn") {
					if seen[mi.ID] {
						continue
					}
					e := panelModelEntry("cn", mi, mi.Efforts, mi.DefaultEffort, p.cfg.Upstream.HTTP)
					if mi.PaidVariantOf != "" {
						e["paid_variant_of"] = "cn:" + mi.PaidVariantOf
					}
					p.applyImageInputOverride(e, "cn", mi.ID)
					out = append(out, e)
				}
			}
		}
	}

	// global 域：路由开关开且有可用 global 账号才查（独立目录端点，FetchGlobalModelInfos；
	// Upstream.GlobalEnabled 是探测侧同一道闸，与 main 装配的 config global.enabled 一致）。
	if p.cfg.Upstream.GlobalEnabled {
		if uids := p.cfg.Pool.AvailableUIDsForRealm("global"); len(uids) > 0 {
			if acct := p.cfg.Pool.AuthByUID(uids[0]); acct != nil {
				infos := p.cfg.Upstream.FetchGlobalModelInfos(acct)
				if len(infos) == 0 {
					fetchErrs = append(fetchErrs, "global: 上游未返回可用模型")
				} else {
					efforts, defaults := p.cfg.Upstream.GlobalEffortSnapshot()
					seen := make(map[string]bool, len(infos))
					for _, mi := range infos {
						seen[mi.ID] = true
						e := panelModelEntry("global", mi, efforts[mi.ID], defaults[mi.ID], p.cfg.Upstream.HTTP)
						if mi.PaidVariantOf != "" {
							e["paid_variant_of"] = "global:" + mi.PaidVariantOf
						}
						p.applyImageInputOverride(e, "global", mi.ID)
						out = append(out, e)
					}
					for _, mi := range p.cfg.Upstream.PaidVariantModels("global") {
						if seen[mi.ID] {
							continue
						}
						e := panelModelEntry("global", mi, efforts[mi.ID], defaults[mi.ID], p.cfg.Upstream.HTTP)
						if mi.PaidVariantOf != "" {
							e["paid_variant_of"] = "global:" + mi.PaidVariantOf
						}
						p.applyImageInputOverride(e, "global", mi.ID)
						out = append(out, e)
					}
				}
			}
		}
	}

	if len(out) == 0 {
		if len(fetchErrs) > 0 {
			writeErr(w, http.StatusBadGateway, "fetch models: "+strings.Join(fetchErrs, "; "))
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "没有可用账号：请先在面板添加账号再查询")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": out})
}

// applyImageInputOverride 把 models.image_input 的逐模型图片开关叠到面板模型条目上：
// 有覆盖时 supports_images 按覆盖值输出（true 放行 / false 关闭），并附 image_input
// （覆盖值）与 image_input_source（"config"）供前端渲染开关状态；无覆盖时原样不动，
// 面板看到的就是上游目录能力。同一份 livecfg 快照同时驱动 /v1/models 与带图准入，
// 三处口径一致。
func (p *Panel) applyImageInputOverride(entry map[string]any, realm, bare string) {
	if allow, ok := p.cfg.Live.Load().ImageInputFor(realm, bare); ok {
		entry["supports_images"] = allow
		entry["image_input"] = allow
		entry["image_input_source"] = "config"
	}
}

// panelModelEntry 构造单个模型条目（两域共用）：id 带 realm 前缀（调用值即显示值），
// context_length / max_output_tokens 走四级查找链，effort 档位按 realm 域取
// EffortListing（远端权威 ∪ 静态兜底表）——与 /v1/models 同一口径，两侧不再漂移。
func panelModelEntry(realm string, mi upstream.ModelInfo, remoteEfforts []string, remoteDefault string, httpc *http.Client) map[string]any {
	entry := map[string]any{
		"id":                   realm + ":" + mi.ID,
		"name":                 mi.Name,
		"default_effort":       mi.DefaultEffort,
		"supported_efforts":    mi.Efforts,
		"can_disable_thinking": mi.CanDisableThinking,
		"supports_reasoning":   mi.SupportsReasoning,
		"supports_images":      mi.SupportsImages,
		"credits":              mi.Credits,
		"description":          mi.Description,
		"tags":                 mi.Tags,
		"vendor":               mi.Vendor,
		"is_default":           mi.IsDefault,
		"supports_tool_call":   mi.SupportsToolCall,
		"only_reasoning":       mi.OnlyReasoning,
		"reasoning_effort":     mi.ReasoningEffort,
		"reasoning_summary":    mi.ReasoningSummary,
	}
	// 限时优惠（modelPromotions）：credits 是牌价，promo_* 是当前生效折扣
	//（WorkBuddy 客户端显示的就是这个生效价）。前端据此显示「生效价+标签+划线牌价」。
	if mi.PromoFactor != nil {
		entry["promo_factor"] = *mi.PromoFactor
		entry["promo_credits"] = mi.PromoCredits
	}
	if mi.PromoLabel != "" {
		entry["promo_label"] = mi.PromoLabel
	}
	if mi.PromoNote != "" {
		entry["promo_note"] = mi.PromoNote
	}
	if mi.MaxAllowedSize > 0 {
		entry["max_allowed_size"] = mi.MaxAllowedSize
	}
	entry["context_length"] = upstream.ContextWindowListingV4(mi.ID, mi.ContextWindow, httpc)
	if mo, ok := upstream.MaxOutputTokensListingV4(mi.ID, mi.MaxTokens, httpc); ok {
		entry["max_output_tokens"] = mo
	}
	if efforts, def := upstream.EffortListing(realm, mi.ID, remoteEfforts, remoteDefault); efforts != nil {
		entry["supported_efforts"] = efforts
		if def != "" {
			entry["default_effort"] = def
		}
	}
	return entry
}

// modelProbes 返回模型输出上限的探测结果（scripts/probe_max_tokens.py --panel-out
// 写入的契约文件），供前端在「模型与档位」的实测列做风险标注。
//
// 设计边界：纯只读透传——文件缺失/未配置返回空集（面板退化为无标注，与历史行为
// 一致），网关自身不解析字段语义、不据此做任何路由或出站决策；上游改了限制后
// 重跑一次工具、下次查询即刷新，无需重启网关。
func (p *Panel) modelProbes(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"probes": map[string]json.RawMessage{}, "exists": false}
	if p.cfg.ProbeFile == "" {
		writeJSON(w, http.StatusOK, out)
		return
	}
	raw, err := os.ReadFile(p.cfg.ProbeFile)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, out)
			return
		}
		writeErr(w, http.StatusInternalServerError, "read probes: "+err.Error())
		return
	}
	var f struct {
		Version int                        `json:"version"`
		Probes  map[string]json.RawMessage `json:"probes"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		writeErr(w, http.StatusBadGateway, "parse probes: "+err.Error())
		return
	}
	if f.Probes == nil {
		f.Probes = map[string]json.RawMessage{}
	}
	out["probes"] = f.Probes
	out["exists"] = true
	if fi, err := os.Stat(p.cfg.ProbeFile); err == nil {
		out["updated_at"] = fi.ModTime().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 账号运维
// ---------------------------------------------------------------------------

// accountRevive 手动复活：清禁用 + 冷却 + 熔断（运维口径无条件恢复）。
func (p *Panel) accountRevive(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if _, ok := p.cfg.Pool.Status(uid); !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	p.cfg.Pool.Revive(uid)
	log.Printf("panel: revive uid=%s（人工清除禁用/冷却/熔断）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountClearCooldown 人工按模型清冷却：body {"model":"..."}；model 为空 = 清该账号
// 全部模型级冷却（含 6004 / 11102 / 11158 / 窗口额度条目）。只清模型级条目，
// 账号级冷却需用 revive。
func (p *Panel) accountClearCooldown(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if _, ok := p.cfg.Pool.Status(uid); !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	var body struct {
		Model string `json:"model"`
	}
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		_ = dec.Decode(&body)
	}
	cleared := p.cfg.Pool.ClearModelCooldown(uid, body.Model)
	log.Printf("panel: clear_cooldown uid=%s model=%q cleared=%d", uid, body.Model, cleared)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

// restrictionRelease 手动解除 11140 连坐的全域暂停（面板「解除暂停」按钮）。
func (p *Panel) restrictionRelease(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ReleaseRestriction != nil {
		p.cfg.ReleaseRestriction()
	}
	log.Printf("panel: restriction release（人工解除域暂停）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountDisable 人工禁用（不再参与选号，需面板 revive 或重登恢复）。
func (p *Panel) accountDisable(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if _, ok := p.cfg.Pool.Status(uid); !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	p.cfg.Pool.Disable(uid, "manual disable (panel)")
	log.Printf("panel: disable uid=%s（人工禁用）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountPause 暂停选号：账号退出选号候选，但**照常参与**签到 / 活跃上报 / 保活 /
// 余额刷新。与 disable 的区别：不写 reason、不清冷却域、不重置计数——账号是「临时
// 让位」而非「判死」，点「恢复选号」即可立刻回到池子（无需重登或解冻）。
func (p *Panel) accountPause(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if !p.cfg.Pool.Pause(uid) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: pause uid=%s（暂停选号，保号任务照常）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountResume 解除暂停选号（幂等，对未暂停账号为空操作）。
func (p *Panel) accountResume(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if !p.cfg.Pool.Resume(uid) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: resume uid=%s（恢复参与选号）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountCheckin 单号签到：DailyCheckin + 余额查询解冻（已签到等业务错误不阻塞余额刷新），
// 与 scheduler.RunCheckinNow 的单号语义一致。
func (p *Panel) accountCheckin(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	checkinMsg := ""
	checkinDone := false
	// 企业版无签到体系（上游 400 code 10001「企业账号不支持该操作」）：不发起该调用，
	// 端点退化为「刷新额度」——企业额度走 get-enterprise-user-usage 口径（见 upstream）。
	// 前端对企业号不渲染「签到」按钮；此处是 API 侧防御（外部脚本/旧缓存前端仍可能调用）。
	if a.IsEnterprise() {
		checkinMsg = "企业账号无签到体系（已跳过签到，仅刷新额度）"
	} else if err := p.cfg.Upstream.DailyCheckin(a); err != nil {
		checkinMsg = err.Error() // "今天已签到"等业务错误照常查余额
		// 幂等拒绝同样是「今日已签」，标记后按钮显示「已签」。
		if upstream.IsAlreadyCheckin(err) {
			p.cfg.Pool.NoteCheckinDone(uid)
			checkinDone = true
		}
	} else {
		p.cfg.Pool.NoteCheckinDone(uid)
		checkinDone = true
	}
	resp := map[string]any{"ok": true, "checkin_done": checkinDone}
	if a.IsEnterprise() {
		resp["enterprise"] = true
	}
	if checkinMsg != "" {
		resp["checkin_message"] = checkinMsg
	}
	remain, total, expiring, earliestAt, earliestRemaining, buckets, err := p.cfg.Upstream.UserResourceSnapshot(a, p.expiringSoonWindow())
	if err != nil {
		resp["balance_error"] = err.Error()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	p.cfg.Pool.ReenableIfCredits(uid, remain, total)
	p.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
		Remain:            remain,
		Total:             total,
		Expiring:          expiring,
		EarliestAt:        earliestAt,
		EarliestRemaining: earliestRemaining,
		ExpiryBuckets:     poolExpiryBuckets(buckets),
	})
	resp["credits"] = remain
	resp["credits_total"] = total
	log.Printf("panel: checkin uid=%s msg=%q credits=%d/%d", uid, checkinMsg, remain, total)
	writeJSON(w, http.StatusOK, resp)
}

// accountBalance 单号余额刷新：更新余额与到期快照，不触碰冷却状态。
func (p *Panel) accountBalance(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	remain, total, expiring, earliestAt, earliestRemaining, buckets, err := p.cfg.Upstream.UserResourceSnapshot(a, p.expiringSoonWindow())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "user resource: "+err.Error())
		return
	}
	p.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
		Remain:            remain,
		Total:             total,
		Expiring:          expiring,
		EarliestAt:        earliestAt,
		EarliestRemaining: earliestRemaining,
		ExpiryBuckets:     poolExpiryBuckets(buckets),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "credits": remain, "credits_total": total})
}

// accountRemove 移除账号：先出池（立即落盘 state），再删 auth 文件。
func (p *Panel) accountRemove(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.Remove(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	fileMsg := ""
	if a.FilePath != "" {
		if err := os.Remove(a.FilePath); err != nil && !os.IsNotExist(err) {
			fileMsg = err.Error()
		}
	}
	if fileMsg != "" {
		log.Printf("panel: remove uid=%s（auth 文件删除失败: %s）", uid, fileMsg)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file_error": fileMsg})
		return
	}
	log.Printf("panel: remove uid=%s（已出池并删除凭证文件）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// 批量任务
// ---------------------------------------------------------------------------

// checkinAll 手动触发全量签到（异步执行，进度看日志区/账号状态变化）。
func (p *Panel) checkinAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go p.cfg.Scheduler.RunCheckinNow()
	log.Printf("panel: 手动全量签到已触发（含猫猫旅行）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// travelAll 手动触发全量猫猫旅行巡检（异步执行）。
func (p *Panel) travelAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go p.cfg.Scheduler.RunTravelNow()
	log.Printf("panel: 手动全量旅行巡检已触发")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// activityAll 手动触发全量活跃上报（异步执行；点亮连登 + 解锁领养前置）。
func (p *Panel) activityAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go p.cfg.Scheduler.RunActivityNow()
	log.Printf("panel: 手动全量活跃上报已触发")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// keepaliveAll 手动触发全量 token 保活（异步执行）。
func (p *Panel) keepaliveAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go p.cfg.Scheduler.RunKeepaliveNow()
	log.Printf("panel: 手动全量保活已触发")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// balanceAll 手动全量刷新余额：**后台跑，POST 立刻返回**。
//
// 一轮全量刷新的耗时是「账号数 × 账号间摊平节奏」（17 个账号 × 600ms ≈ 10 秒，
// 加上网络往返 12 秒，见 scheduler.RunBalanceRefreshNow）。早先这里同步等整轮，
// 浏览器只能把按钮按在「刷新中…」上十几秒。现在：POST 只负责占位，前端轮询
// /panel/api/balance_progress 把「刷新中 3/17」和逐个到位的余额刷上屏。
// 已在跑的那一轮不会被再起一轮（单飞：回 running=true 让前端接着看同一轮）。
func (p *Panel) balanceAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	total := p.cfg.Scheduler.BalanceTargetCount()
	if !p.balJob.begin(total) {
		run, done, tot := p.balJob.snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "started": false, "running": run, "done": done, "total": tot,
		})
		return
	}
	go func() {
		defer p.balJob.finish()
		p.cfg.Scheduler.RunBalanceRefreshProgress(func(done, tot int) { p.balJob.progress(done, tot) })
		p.syncNicknames()
		log.Printf("panel: 手动全量余额刷新完成")
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true, "running": true, "total": total})
}

// balanceProgress 全量刷新余额的进度（前端 0.8s 轮询一次）。
func (p *Panel) balanceProgress(w http.ResponseWriter, r *http.Request) {
	run, done, tot := p.balJob.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "running": run, "done": done, "total": tot})
}

// compensation 查询全部账号的补偿活动状态（**只读**，不发起任何领取）。
//
// 与 balanceAll 同构：同步等待而非「触发后盲刷」——账号量小（个位数），
// 面板拿到响应即可直接渲染横幅，不用再轮询。
func (p *Panel) compensation(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": p.cfg.Scheduler.CompensationStatusAll(),
	})
}

// accountCompensationClaim 单号领取补偿：查状态 → 待领才领（幂等）。
// 领完顺带刷一次余额，面板上的积分数字立即反映到账。
func (p *Panel) accountCompensationClaim(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	uid := r.PathValue("uid")
	res, err := p.cfg.Scheduler.ClaimCompensationFor(uid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if res.Claimed {
		p.refreshCreditsQuiet(uid)
	}
	// ok 反映「是否拿到确定结论」：error 非空即 false。注意前端 api() 只看
	// HTTP 状态码，这个字段是给日志/调用方看的，真正的分流依据是 result.error。
	writeJSON(w, http.StatusOK, map[string]any{"ok": res.Error == "", "result": res})
}

// compensationAll 手动全量领取补偿（逐号查状态后领取；无待领的号静默跳过）。
func (p *Panel) compensationAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	results := p.cfg.Scheduler.ClaimCompensationNow()
	for _, res := range results {
		if res.Claimed {
			p.refreshCreditsQuiet(res.UID)
		}
	}
	summary := scheduler.SummarizeCompensation(results)
	log.Printf("panel: 手动全量补偿领取完成 合计=%d 领取=%d(+%dc) 跳过=%d 失败=%d",
		summary.Total, summary.Claimed, summary.Credit, summary.Skipped, summary.Errored)
	// ok=false 表示有账号没拿到确定结论；前端据此提示「查询失败」而不是
	// 「没有待领补偿」——两者语义完全相反，不能混。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      summary.OK(),
		"summary": summary,
		"results": results,
	})
}

// b2i bool → int（汇总计数用）。
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// refreshCreditsQuiet 领取成功后刷新该号余额，失败不影响领取结果回传。
//
// 失败只记日志不返回：领取本身已经成功并落到上游，余额刷新失败只是展示滞后，
// 前端紧接着还会拉一次 overview。静默吞掉会让「积分没变」看起来像没领到。
func (p *Panel) refreshCreditsQuiet(uid string) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return
	}
	remain, total, expiring, earliestAt, earliestRemaining, err :=
		p.cfg.Upstream.UserResourceDetailedWithExpiry(a, p.expiringSoonWindow())
	if err != nil {
		log.Printf("panel: compensation 后刷新余额失败 uid=%s: %v", uid, err)
		return
	}
	p.cfg.Pool.SetCreditsDetailed(uid, remain, total, expiring, earliestAt, earliestRemaining)
}

// syncNicknames 手动刷新时的昵称同步（issue #94：上游改名免重登）。
// 只在面板手动「刷新」路径调用——后台余额定时器不触发（用户明确要求资料接口
// 仅手动触达）。逐号拉 /console/account，只取 nickname（手机号等敏感字段在
// upstream.FetchAccountProfile 内即被丢弃）；单号失败静默跳过，不打断余额刷新
// 的既有结果。
func (p *Panel) syncNicknames() {
	type job struct {
		uid string
		a   *auth.Auth
	}
	var jobs []job
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		if a := p.cfg.Pool.AuthByUID(st.UID); a != nil && a.AccessTokenValue() != "" {
			jobs = append(jobs, job{uid: st.UID, a: a})
		}
	}
	if len(jobs) == 0 {
		return
	}
	var (
		mu      sync.Mutex
		updated int
		failed  int
		sem     = make(chan struct{}, 3)
		wg      sync.WaitGroup
	)
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			nick, err := p.cfg.Upstream.FetchAccountProfile(j.a)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}
			if p.cfg.Pool.SetNickname(j.uid, nick) {
				mu.Lock()
				updated++
				mu.Unlock()
			}
		}(j)
	}
	wg.Wait()
	if updated > 0 || failed > 0 {
		log.Printf("panel: 昵称同步：更新 %d 个，失败 %d 个（未变化不计数）", updated, failed)
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// usage 返回逐请求用量聚合。统计窗口三选一：
//   - from/to（unix 秒）：显式区间，用于「今天」与「自定义」——区间由浏览器按
//     本地时区算好再发，服务端时区与浏览器不一致时「今天」才不会被算错；
//   - hours：滚动窗口（默认 72，上限 1440=60 天），卡片汇总/按域/按账号/按模型/
//     时序**全部**按该窗口统计；显式 hours=0 表示全部历史（含 90 天前折叠出的日桶）；
//   - 都不给：等同于 hours=72（保持旧调用方行为）。
func (p *Panel) usage(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	q := r.URL.Query()
	win := usage.Window{}
	win.From = parseTimeParam(q.Get("from"))
	win.To = parseTimeParam(q.Get("to"))
	if win.From.IsZero() && win.To.IsZero() {
		win.Hours = 72
		if v := q.Get("hours"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				win.Hours = n
			}
		}
		if win.Hours > 1440 {
			win.Hours = 1440
		}
	}
	// 昵称仅用于展示，取自池快照（不含任何凭证）。
	nicks := p.nicknames()
	var currentRate func(realm, model string) string
	if p.cfg.Upstream != nil {
		currentRate = p.cfg.Upstream.ModelRate
	}
	writeJSON(w, http.StatusOK, p.cfg.Usage.SnapshotWindow(win, nicks, currentRate))
}

// parseTimeParam 解析时间查询参数：unix 秒（前端默认）或 RFC3339（便于手工调
// 接口/写脚本）。空串与非法值都返回零值 = 该侧不设界，不报错——区间参数是可选
// 增强，拼错一个 from 不该让整页用量打不开。
func parseTimeParam(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return time.Time{}
		}
		// 兼容秒与毫秒（前端可能直接把 Date.now() 传上来）。
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04", v, time.Local); err == nil {
		return t
	}
	return time.Time{}
}

// usageSave 立即把内存中的用量桶落盘（正常由后台 30s 防抖刷新负责）。
func (p *Panel) usageSave(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	p.cfg.Usage.Save()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// packages 返回全部账号的积分包构成，供「积分构成」视图对比。
//
// 逐个账号向上游查（并发有上限，避免瞬时打满上游限流），失败只在对应账号上
// 标 error，不影响其它账号——一个号 token 失效不该让整页空白。
func (p *Panel) packages(w http.ResponseWriter, r *http.Request) {
	accts := p.cfg.Pool.List()
	type row struct {
		UID      string                   `json:"uid"`
		Nickname string                   `json:"nickname"`
		Realm    string                   `json:"realm"`
		Remain   int64                    `json:"remain"`
		Size     int64                    `json:"size"`
		Packages []upstream.CreditPackage `json:"packages"`
		Error    string                   `json:"error,omitempty"`
	}
	out := make([]row, len(accts))

	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, s := range accts {
		wg.Add(1)
		go func(i int, s pool.Status) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			it := row{UID: s.UID, Nickname: s.Nickname, Realm: s.Realm}
			a := p.cfg.Pool.AuthByUID(s.UID)
			if a == nil {
				it.Error = "account not loaded"
				out[i] = it
				return
			}
			packs, remain, size, err := p.cfg.Upstream.CreditPackages(a)
			if err != nil {
				it.Error = err.Error()
				out[i] = it
				return
			}
			it.Packages = packs
			it.Remain = remain
			it.Size = size
			out[i] = it
		}(i, s)
	}
	wg.Wait()

	// 余额降序：多的在前，便于和少的对比。
	sort.SliceStable(out, func(i, j int) bool { return out[i].Remain > out[j].Remain })
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}
