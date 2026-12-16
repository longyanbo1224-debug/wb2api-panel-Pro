// conversations.go 会话成本归集：把一个会话（conversation id）内的多次请求
// 累到同一条记录里，回答「哪个对话/任务最烧积分、共用了多少 token」。
//
// 与桶（bucket）的关系：桶按 (时间片, realm, uid, model, rate) 聚合，用于总览时序；
// 会话桶按 (时间片, 会话, realm, uid, model) 聚合，只保留成本相关字段（token 与
// credit），用于成本归集视图。两套账互不影响，老文件没有 conversations 字段时
// 按空加载。
package usage

import (
	"sort"
	"strings"
	"time"
)

// maxConvBuckets 会话桶数量硬上限（异常流量下防止内存/文件膨胀）。
const maxConvBuckets = 60_000

// convIDMaxLen 会话 id 最长保留长度，避免客户端塞超长串进会话桶。
const convIDMaxLen = 160

// convBucket 一个 (时间片, 会话, realm, uid, model) 的成本累计。
type convBucket struct {
	Scope string  `json:"s"`
	Conv  string  `json:"c"`
	Realm string  `json:"r"`
	UID   string  `json:"u"`
	Model string  `json:"m"`
	Req   int64   `json:"q"`
	Err   int64   `json:"e"`
	PT    int64   `json:"p"`
	CT    int64   `json:"ct"`
	TT    int64   `json:"t"`
	CR    float64 `json:"cr,omitempty"`
	CRN   int64   `json:"cn,omitempty"`
}

// ConvAgg 成本归集视图的一行（一个会话）。
type ConvAgg struct {
	Key            string   `json:"key"`
	Realm          string   `json:"realm,omitempty"`
	UID            string   `json:"uid,omitempty"`
	Nickname       string   `json:"nickname,omitempty"`
	Models         []string `json:"models,omitempty"`
	Requests       int64    `json:"requests"`
	Errors         int64    `json:"errors"`
	PromptTokens   int64    `json:"prompt_tokens"`
	CompletionTok  int64    `json:"completion_tokens"`
	TotalTokens    int64    `json:"total_tokens"`
	Credits        float64  `json:"credits"`
	CreditSamples  int64    `json:"credit_samples"`
	FirstSeen      string   `json:"first_seen,omitempty"`
	LastSeen       string   `json:"last_seen,omitempty"`
}

type convAcc struct {
	ConvAgg
	models map[string]bool
	first  time.Time
	last   time.Time
}

func convKey(scope, conv, realm, uid, model string) string {
	return scope + "|" + conv + "|" + realm + "|" + uid + "|" + model
}

func clipConvID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > convIDMaxLen {
		id = id[:convIDMaxLen]
	}
	return id
}

// addConversationLocked 记录一次会话桶累计。调用方需持有 r.mu。
func (r *Recorder) addConversationLocked(scope, realm, uid, model, convID string, d Delta, ok bool) {
	if r.convs == nil {
		r.convs = make(map[string]*convBucket)
	}
	key := convKey(scope, convID, realm, uid, model)
	b := r.convs[key]
	if b == nil {
		if len(r.convs) >= maxConvBuckets {
			r.dropOldestConvLocked()
		}
		b = &convBucket{Scope: scope, Conv: convID, Realm: realm, UID: uid, Model: model}
		r.convs[key] = b
	}
	b.Req++
	if !ok {
		b.Err++
	}
	if d.HasPromptTokens {
		b.PT += d.PromptTokens
	}
	if d.HasCompletion {
		b.CT += d.CompletionTokens
	}
	if d.HasTotal {
		b.TT += d.TotalTokens
	} else if d.HasPromptTokens || d.HasCompletion {
		b.TT += d.PromptTokens + d.CompletionTokens
	}
	if d.HasCredit {
		b.CR += d.Credit
		b.CRN++
	}
}

// dropOldestConvLocked 删掉最老 scope 的一批会话桶（scope 字典序即时间序）。
func (r *Recorder) dropOldestConvLocked() {
	oldest := ""
	for _, b := range r.convs {
		if oldest == "" || b.Scope < oldest {
			oldest = b.Scope
		}
	}
	if oldest == "" {
		return
	}
	for k, b := range r.convs {
		if b.Scope == oldest {
			delete(r.convs, k)
		}
	}
}

// rollupConversationsLocked 把超期会话小时桶折叠为日桶。调用方需持有 r.mu。
func (r *Recorder) rollupConversationsLocked(cutoff time.Time) int {
	if len(r.convs) == 0 {
		return 0
	}
	type move struct{ from, to string; day string }
	var moves []move
	for k, b := range r.convs {
		if !strings.HasPrefix(b.Scope, "h:") {
			continue
		}
		ts, err := time.ParseInLocation(hourLayout, strings.TrimPrefix(b.Scope, "h:"), time.Local)
		if err != nil || !ts.Before(cutoff) {
			continue
		}
		day := "d:" + ts.Format(dayLayout)
		moves = append(moves, move{from: k, to: convKey(day, b.Conv, b.Realm, b.UID, b.Model), day: day})
	}
	for _, m := range moves {
		src := r.convs[m.from]
		if src == nil {
			continue
		}
		dst := r.convs[m.to]
		if dst == nil {
			cp := *src
			cp.Scope = m.day
			r.convs[m.to] = &cp
		} else {
			dst.Req += src.Req
			dst.Err += src.Err
			dst.PT += src.PT
			dst.CT += src.CT
			dst.TT += src.TT
			dst.CR += src.CR
			dst.CRN += src.CRN
		}
		delete(r.convs, m.from)
	}
	return len(moves)
}

// convSnapshot 拷一份会话桶（脱离锁后聚合）。
func (r *Recorder) convSnapshot() []convBucket {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]convBucket, 0, len(r.convs))
	for _, b := range r.convs {
		out = append(out, *b)
	}
	return out
}

// aggregateConversations 把会话桶按会话归集成成本视图，窗口口径与 SnapshotWindow
// 一致（小时桶按整点入窗、日桶按日起点入窗）。按积分降序、Token 降序排序。
func aggregateConversations(cs []convBucket, from, to time.Time, windowed bool, nicks map[string]string) []ConvAgg {
	accs := map[string]*convAcc{}
	for i := range cs {
		b := &cs[i]
		if windowed {
			ts, ok := bucketTime(b.Scope)
			if !ok {
				continue
			}
			if !from.IsZero() && ts.Before(from) {
				continue
			}
			if !to.IsZero() && ts.After(to) {
				continue
			}
		}
		a := accs[b.Conv]
		if a == nil {
			a = &convAcc{ConvAgg: ConvAgg{Key: b.Conv, Realm: b.Realm, UID: b.UID, Nickname: nicks[b.UID]}, models: map[string]bool{}}
			accs[b.Conv] = a
		}
		a.Requests += b.Req
		a.Errors += b.Err
		a.PromptTokens += b.PT
		a.CompletionTok += b.CT
		a.TotalTokens += b.TT
		a.Credits += b.CR
		a.CreditSamples += b.CRN
		if b.Model != "" {
			a.models[b.Model] = true
		}
		if ts, ok := bucketTime(b.Scope); ok {
			if a.first.IsZero() || ts.Before(a.first) {
				a.first = ts
			}
			if ts.After(a.last) {
				a.last = ts
			}
		}
	}
	out := make([]ConvAgg, 0, len(accs))
	for _, a := range accs {
		ca := a.ConvAgg
		if len(a.models) > 0 {
			ms := make([]string, 0, len(a.models))
			for m := range a.models {
				ms = append(ms, m)
			}
			sort.Strings(ms)
			ca.Models = ms
		}
		if !a.first.IsZero() {
			ca.FirstSeen = a.first.Format("2006-01-02 15:04")
			ca.LastSeen = a.last.Format("2006-01-02 15:04")
		}
		out = append(out, ca)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Credits != out[j].Credits {
			return out[i].Credits > out[j].Credits
		}
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}
