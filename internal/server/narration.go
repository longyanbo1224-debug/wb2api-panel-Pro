// narration.go 「说一句预告就停」的救援续写（features.narration_enabled）。
//
// 现象：客户端声明了工具、历史里也有工具轮，模型在 finish_reason=stop、正文停在
// 一句预告（"…重新连接并测试下行：" / "我将开始修改…"）上就结束了，没有任何
// 一层报错。网关把这层 SSE 读进来判断，条件满足时把已输出正文作为 assistant
// 前缀、补一条续写指令向同一账号续写，续写段的内容接在同一条 SSE 流里。
//
// 判据四层同时成立才救，避免碰正常回答：
//  1. finish_reason=stop 且正文非空、零 tool_calls、无 error 帧；
//  2. 请求体声明了工具，且历史里有工具轮（角色扮演类纯文本收尾不救）；
//  3. 正文尾部是「未说完」形态（冒号/省略号/未闭合代码块/截断的调用标记/无句末标点）；
//  4. 每请求最多 2 次。
//
// 注意：这是对上游 continueReader.transcription 的简化移植——只做 narration 救援，
// 不含整段续写（length/断流）、思考饿死重发、工具独占段、浏览器内容过滤，那些需要
// 本地 upstream 尚未移植的辅助件（EnsureMinBudget/StreamErrorFrame 等）。
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/auth"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/logfmt"
	"github.com/longyanbo1224-debug/wb2api-panel-Pro/internal/upstream"
)

const narrationNudge = "你上一条回复停在一句预告（例如以冒号结尾的「……：」）上就结束了，剩余内容还没写。请紧接着把剩下的部分写完：需要查看文件、执行命令或调用工具就直接调用，不要重复已经写过的内容，不要重新开头，不要道歉或解释。如果你确实已经写完了，什么都不要输出，直接结束这一轮。"

const narrationPromiseNudge = "你上一条回复最后停在「我将…」「我会…」这类承诺句上就结束了，承诺的动作没有执行。请直接执行它：需要查看文件、执行命令或调用工具就直接调用，不要解释为什么停下，不要重复已经写过的内容，不要重新开头。如果你确实已经写完了，什么都不要输出，直接结束这一轮。"

// internalNudgePrefix 标记合成的续写指令不是用户输入。
const internalNudgePrefix = "【内部续写指令·非用户输入】"

func internalNudgeText(nudge string) string { return internalNudgePrefix + nudge }

// narrationMaxBytes 长度闸门（只对「标点型尾部」生效）。
const narrationMaxBytes = 400

// narrationMaxRescues 每个请求最多救几次预告式收尾。
const narrationMaxRescues = 2

// tailHangPunct 尾部这些字符意味着后面必然还有东西。
const tailHangPunct = "：:，,、—–…（(【["

var toolCallMarkupMarkers = []string{
	"｜｜DSML｜｜", "|DSML|",
	"</function_calls>", "<function_calls>",
	"antml:invoke", "<invoke name=",
	"</tool_calls>", "<tool_calls>",
}

type markupState int

const (
	markupNone markupState = iota
	markupComplete
	markupPartial
)

func markupResidueOnly(text string) bool {
	rest := text
	for {
		i := strings.Index(rest, "</")
		if i < 0 {
			break
		}
		j := strings.IndexByte(rest[i:], '>')
		if j < 0 || !strings.Contains(rest[i:i+j+1], "DSML") {
			break
		}
		rest = rest[:i] + rest[i+j+1:]
	}
	return strings.TrimSpace(rest) == ""
}

func toolCallMarkupState(text string) markupState {
	if text == "" {
		return markupNone
	}
	found := false
	for _, m := range toolCallMarkupMarkers {
		if strings.Contains(text, m) {
			found = true
			break
		}
	}
	if !found {
		return markupNone
	}
	if markupResidueOnly(text) {
		return markupNone
	}
	t := strings.TrimRight(text, " \t\r\n")
	switch {
	case strings.HasSuffix(t, "</function_calls>"), strings.HasSuffix(t, "</tool_calls>"):
		return markupComplete
	case strings.HasSuffix(t, "calls>") && strings.Contains(t, "DSML"):
		return markupComplete
	}
	return markupPartial
}

var userYieldMarkers = []string{
	"请确认", "请你确认", "你确认后", "等你确认", "待你确认", "等你回复", "让我知道",
	"please confirm", "let me know",
}

var userYieldDeliberation = []string{
	"是否需要", "需不需要", "要不要", "确认后", "确认无误", "请告知", "你希望",
	"可以吗", "行吗", "好吗",
	"should i ", "shall i ", "do you want", "would you like", "awaiting your", "waiting for your", "confirm before",
}

func yieldsToUser(text string, deliberationAnywhere bool) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	if t == "" {
		return false
	}
	if strings.HasSuffix(t, "？") || strings.HasSuffix(t, "?") {
		return true
	}
	if containsAnyOf(t, userYieldMarkers) {
		return true
	}
	if deliberationAnywhere {
		return containsAnyOf(t, userYieldDeliberation)
	}
	return containsAnyOf(toolOnlyLastSentence(t), userYieldDeliberation) ||
		containsAnyOf(trailingQuestion(t), userYieldDeliberation) ||
		deliberationAddressesUser(t)
}

func trailingQuestion(t string) string {
	i := strings.LastIndexAny(t, "？?")
	if i < 0 {
		return ""
	}
	_, n := utf8.DecodeRuneInString(t[i:])
	if strings.ContainsAny(t[i+n:], "。！？!?") {
		return ""
	}
	return toolOnlyLastSentence(t[:i+n])
}

func deliberationAddressesUser(t string) bool {
	for _, m := range userYieldDeliberation {
		for rest := t; ; {
			i := strings.Index(rest, m)
			if i < 0 {
				break
			}
			rest = rest[i+len(m):]
			if (strings.HasPrefix(rest, "我") || strings.HasPrefix(rest, "你")) &&
				!strings.HasPrefix(rest, "我们") && !strings.HasPrefix(rest, "你们") {
				return true
			}
		}
	}
	return false
}

func containsAnyOf(s string, subs []string) bool {
	for _, m := range subs {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func narrationTailStructurallyOpen(text string) bool {
	return toolCallMarkupState(text) == markupPartial || strings.Count(strings.TrimRight(text, " \t\r\n"), "```")%2 == 1
}

var narrationPromiseMarkers = []string{
	"我将", "我会", "我先", "我要", "我来", "我继续", "我现在", "让我", "我需要",
	"我得", "我打算", "我开始", "我再", "我接着", "我还要", "我马上", "我这就",
	"我们接着", "接下来开始", "现在开始", "正在",
	"let me", "let's", "i'll", "i will", "i'm ", "i am going to", "i need to", "i should", "now i",
}

var narrationPromiseNoise = []string{"我来说", "我来看"}

func narrationTailPromises(text string) bool {
	last := strings.ToLower(strings.TrimSpace(toolOnlyLastSentence(text)))
	if last == "" {
		return false
	}
	for _, n := range narrationPromiseNoise {
		last = strings.ReplaceAll(last, n, "")
	}
	if containsAnyOf(last, narrationPromiseMarkers) {
		return true
	}
	if f := strings.Fields(last); len(f) > 0 && len(f[0]) >= 5 && strings.HasSuffix(f[0], "ing") {
		allLower := true
		for _, r := range f[0] {
			if r < 'a' || r > 'z' {
				allLower = false
				break
			}
		}
		if allLower {
			return true
		}
	}
	return false
}

func narrationTailPunctuated(text string) bool {
	t := strings.TrimRight(text, " \t\r\n")
	if t == "" {
		return false
	}
	rs := []rune(t)
	return strings.ContainsRune(tailHangPunct, rs[len(rs)-1])
}

func narrationTailSuspends(text string) bool {
	switch toolCallMarkupState(text) {
	case markupComplete:
		return false
	case markupPartial:
		return true
	}
	t := strings.TrimRight(text, " \t\r\n")
	if t == "" {
		return false
	}
	if strings.HasSuffix(t, "</summary>") || strings.HasSuffix(t, "</details>") ||
		strings.HasSuffix(t, "</analysis>") {
		return false
	}
	if strings.Count(t, "```")%2 == 1 {
		return true
	}
	rs := []rune(t)
	last := rs[len(rs)-1]
	if strings.ContainsRune(tailHangPunct, last) {
		return true
	}
	if strings.ContainsRune("。.!！?？\"'”’）)》】]}`*~&>", last) {
		return false
	}
	return true
}

func bodyToolShape(body []byte) (declared, toolTurn bool) {
	var obj struct {
		Tools []any `json:"tools"`
		Msgs  []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []any  `json:"tool_calls"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return false, false
	}
	declared = len(obj.Tools) > 0
	for _, m := range obj.Msgs {
		if m.Role == "tool" || m.ToolCallID != "" || len(m.ToolCalls) > 0 {
			return declared, true
		}
	}
	return declared, false
}

// toolOnlyLastSentence 取正文最后一句（按 。！？!?. 切，英文标点后须跟空白）。
func toolOnlyLastSentence(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	if s == "" {
		return ""
	}
	rs := []rune(s)
	end := len(rs)
	start := 0
	for i := end - 1; i >= 0; i-- {
		c := rs[i]
		if c != '。' && c != '！' && c != '？' && c != '!' && c != '?' && c != '.' {
			continue
		}
		if c == '.' || c == '!' || c == '?' {
			// ASCII 标点须后跟空白才作分隔（避免切坏 3.14 / URL）
			if i+1 < end {
				n := rs[i+1]
				if n != ' ' && n != '\t' && n != '\r' && n != '\n' {
					continue
				}
			}
		}
		if i == end-1 {
			end = i
			continue
		}
		start = i + 1
		break
	}
	if start >= end {
		return ""
	}
	return string(rs[start:end])
}

// narrationStream 对上游 SSE 做 narration 救援的读包装：逐行读上游段，累积正文/
// 推理，遇 finish_reason 后扣住帧与使用量，段尾判据成立则同步向同一账号续写并
// 继续输出；否则回放扣下的尾帧与合并 usage，收尾。
//
// 该层放在 chatStatsReader 之下（handler 先包它再 newChatStatsReaderSince），
// 输出的仍是合法 SSE 行，下游统计与 StreamHint 正常解析。
type narrationReader struct {
	ctx      context.Context
	up       *upstream.Client
	acct     *auth.Auth
	body     []byte
	clientIP string
	meta     upstream.ChatMeta

	cur io.ReadCloser
	br  *bufio.Reader

	out  []byte
	done bool

	seg      int
	finish   string
	tail     []string
	text     strings.Builder
	reason   strings.Builder
	toolSeen bool
	errSeen  bool
	id       string
	usage    map[string]any

	narrationTries  int
	narrationTextAt int
}

func newNarrationReader(ctx context.Context, up *upstream.Client, acct *auth.Auth, body []byte, clientIP string, meta upstream.ChatMeta, rc io.ReadCloser) io.ReadCloser {
	r := &narrationReader{
		ctx: ctx, up: up, acct: acct, body: body, clientIP: clientIP, meta: meta,
		cur: rc, br: bufio.NewReaderSize(rc, 64*1024),
	}
	return r
}

func (r *narrationReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 && !r.done {
		r.step()
	}
	if len(r.out) > 0 {
		n := copy(p, r.out)
		r.out = r.out[n:]
		return n, nil
	}
	return 0, io.EOF
}

func (r *narrationReader) Close() error {
	if r.cur != nil {
		rc := r.cur
		r.cur = nil
		return rc.Close()
	}
	return nil
}

func (r *narrationReader) step() {
	if r.cur == nil {
		r.done = true
		return
	}
	line, err := r.br.ReadString('\n')
	trimmed := strings.TrimRight(line, "\r\n")
	switch {
	case strings.HasPrefix(trimmed, "data: [DONE]"):
		r.endSegment(true)
		return
	case strings.HasPrefix(trimmed, "data: "):
		r.frame(strings.TrimPrefix(trimmed, "data: "))
	case trimmed != "":
		// 注释/心跳等非 data 行原样透传，并补空行恢复帧边界。
		r.out = append(r.out, line...)
		if !strings.HasSuffix(line, "\n") {
			r.out = append(r.out, '\n')
		}
		r.out = append(r.out, '\n')
	}
	if err != nil {
		r.endSegment(false)
	}
}

func (r *narrationReader) frame(payload string) {
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) != nil {
		r.emit(payload)
		return
	}
	if _, hasErr := obj["error"]; hasErr {
		r.errSeen = true
		r.emit(payload)
		return
	}
	if id, ok := obj["id"].(string); ok && id != "" && r.id == "" {
		r.id = id
	}
	hasUsage := false
	if u, ok := obj["usage"].(map[string]any); ok {
		r.mergeUsage(u)
		hasUsage = true
	}
	deltaNonEmpty := false
	rebuilt := false
	if chs, ok := obj["choices"].([]any); ok && len(chs) > 0 {
		if c, ok := chs[0].(map[string]any); ok {
			if d, ok := c["delta"].(map[string]any); ok {
				if s, ok := d["reasoning_content"].(string); ok && s != "" {
					r.reason.WriteString(s)
					if r.seg > 0 && r.text.Len() > 0 {
						delete(d, "reasoning_content")
						rebuilt = true
					}
					deltaNonEmpty = true
				}
				if s, ok := d["content"].(string); ok && s != "" {
					r.text.WriteString(s)
					deltaNonEmpty = true
				}
				if tcs, ok := d["tool_calls"].([]any); ok && len(tcs) > 0 {
					r.toolSeen = true
					deltaNonEmpty = true
				}
			}
			if fr, ok := c["finish_reason"].(string); ok && fr != "" {
				r.finish = fr
			}
		}
	}
	if hasUsage {
		delete(obj, "usage")
		rebuilt = true
	}
	if rebuilt {
		if raw, err := json.Marshal(obj); err == nil {
			payload = string(raw)
		}
	}
	if r.finish != "" {
		r.tail = append(r.tail, payload)
		return
	}
	if r.seg > 0 && !deltaNonEmpty && r.finish == "" {
		return
	}
	if hasUsage && !deltaNonEmpty {
		return
	}
	r.emit(payload)
}

func (r *narrationReader) emit(payload string) {
	r.out = append(r.out, "data: "...)
	r.out = append(r.out, payload...)
	r.out = append(r.out, '\n', '\n')
}

func (r *narrationReader) mergeUsage(u map[string]any) {
	r.usage = mergeUsageInto(r.usage, u)
}

func mergeUsageInto(dst, u map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	for k, v := range u {
		switch k {
		case "prompt_tokens", "prompt_cache_hit_tokens", "prompt_cache_miss_tokens", "prompt_tokens_details":
			dst[k] = v
		case "total_tokens":
			dst[k] = v
		default:
			if f, ok := v.(float64); ok {
				if d, ok2 := dst[k].(float64); ok2 {
					dst[k] = d + f
					continue
				}
				dst[k] = f
				continue
			}
			if m, ok := v.(map[string]any); ok {
				if dm, ok2 := dst[k].(map[string]any); ok2 {
					sumInto(dm, m)
				} else {
					nm := map[string]any{}
					sumInto(nm, m)
					dst[k] = nm
				}
				continue
			}
			dst[k] = v
		}
	}
	if p, ok := dst["prompt_tokens"].(float64); ok {
		c, _ := dst["completion_tokens"].(float64)
		dst["total_tokens"] = p + c
	}
	return dst
}

func sumInto(dst, src map[string]any) {
	for k, v := range src {
		switch sv := v.(type) {
		case float64:
			if dv, ok := dst[k].(float64); ok {
				dst[k] = dv + sv
			} else {
				dst[k] = sv
			}
		case map[string]any:
			if dm, ok := dst[k].(map[string]any); ok {
				sumInto(dm, sv)
			} else {
				nm := map[string]any{}
				sumInto(nm, sv)
				dst[k] = nm
			}
		default:
			dst[k] = v
		}
	}
}

// endSegment 段尾：判据成立则同步续写（成功就接着读新段）；否则收尾。
func (r *narrationReader) endSegment(sawDone bool) {
	if r.cur != nil {
		_ = r.cur.Close()
		r.cur = nil
		r.br = nil
	}
	if r.tryNarrationRetry() {
		return
	}
	r.finishStream(sawDone)
}

func (r *narrationReader) finishStream(sawDone bool) {
	for _, payload := range r.tail {
		r.emit(payload)
	}
	r.tail = nil
	if r.usage != nil {
		id := r.id
		if id == "" {
			id = "chatcmpl-wb2api"
		}
		frame := map[string]any{
			"id":     id,
			"object": "chat.completion.chunk",
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{},
			}},
			"usage": r.usage,
		}
		if raw, err := json.Marshal(frame); err == nil {
			r.emit(string(raw))
		}
	}
	if sawDone {
		r.out = append(r.out, "data: [DONE]\n\n"...)
	}
	r.done = true
}

func (r *narrationReader) tryNarrationRetry() bool {
	if r.narrationTries >= narrationMaxRescues {
		return false
	}
	if r.errSeen || r.toolSeen {
		return false
	}
	if r.ctx != nil && r.ctx.Err() != nil {
		return false
	}
	if r.finish != "stop" || r.text.Len() == 0 || r.text.Len() == r.narrationTextAt {
		return false
	}
	txt := r.text.String()
	if yieldsToUser(txt, false) {
		return false
	}
	if tail := strings.TrimRight(txt, " \t\r\n「」\"'*_。"); strings.HasSuffix(tail, "已完成") ||
		strings.HasSuffix(strings.ToLower(tail), "done") {
		return false
	}
	structurallyOpen := narrationTailStructurallyOpen(txt)
	if !structurallyOpen {
		if narrationTailPunctuated(txt) {
			if len(txt) > narrationMaxBytes {
				return false
			}
		} else if !narrationTailPromises(txt) {
			return false
		}
	}
	if !narrationTailSuspends(txt) {
		return false
	}
	if structurallyOpen && r.narrationTries >= 1 {
		return false
	}
	declared, toolTurn := bodyToolShape(r.body)
	if !declared || !toolTurn {
		return false
	}
	nudge := narrationNudge
	if !narrationTailPunctuated(txt) && !structurallyOpen {
		nudge = narrationPromiseNudge
	}
	newBody, err := narrationContinuationBody(r.body, txt, r.reason.String(), nudge)
	if err != nil {
		return false
	}
	r.narrationTries++
	r.narrationTextAt = r.text.Len()
	log.Printf("[narration] acct=%s seg=%d 正文停在预告句（%dB）→ 续写剩余内容  尾部=%q",
		logfmt.Label(r.acct.UID, r.acct.Nickname), r.seg+1, len(txt), trimForLogN(tailOfN(txt, 60), 60))
	rc, status, _, terr := r.up.ChatStreamContext(r.ctx, r.acct, newBody, r.clientIP, r.meta)
	if terr != nil || rc == nil || status >= 400 {
		if rc != nil {
			_ = rc.Close()
		}
		log.Printf("WARN: [narration] acct=%s seg=%d 续写请求失败（status=%d err=%v）→ 按原样收尾",
			logfmt.Label(r.acct.UID, r.acct.Nickname), r.seg+1, status, terr)
		return false
	}
	r.seg++
	r.cur = rc
	r.br = bufio.NewReaderSize(rc, 64*1024)
	r.finish = ""
	r.tail = nil
	return true
}

// narrationContinuationBody 构造续写请求体：原 messages + assistant(已输出正文) +
// user(内部续写指令)。stream 字段沿用原 body（原请求为流式）。
func narrationContinuationBody(body []byte, text, reason, nudge string) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	msgs, _ := obj["messages"].([]any)
	asst := map[string]any{"role": "assistant"}
	if text != "" {
		asst["content"] = text
	} else {
		asst["content"] = ""
	}
	if reason != "" {
		asst["reasoning_content"] = reason
	}
	msgs = append(msgs, asst, map[string]any{"role": "user", "content": internalNudgeText(nudge)})
	obj["messages"] = msgs
	return json.Marshal(obj)
}

func tailOfN(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[len(rs)-n:])
}

func trimForLogN(s string, n int) string {
	s = strings.TrimSpace(s)
	return tailOfN(s, n)
}

// narrationOff 读取运行期快照里的开关（Live==nil 时用静态字段，已由
// loadLive 合成 NarrationOff）。
func (h *Handler) narrationOff() bool {
	return h.loadLive().NarrationOff
}
