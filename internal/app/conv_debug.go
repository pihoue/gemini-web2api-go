package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var convDiagFileMu sync.Mutex

// convDiagf 将诊断写进管理面板日志，同时追加到工作目录下的 conv-diag.log，
// 避免管理日志环形缓冲把细节顶掉。
func convDiagf(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	logf("%s", msg)
	convDiagFileMu.Lock()
	defer convDiagFileMu.Unlock()
	if f, err := os.OpenFile("conv-diag.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), msg)
		f.Close()
	}
}

// conv_debug.go：多轮续接「未命中」时的一次性差异诊断日志。
//
// 只在内存里保留最近几十次成功续接的回复快照（不落盘、不改变续接匹配逻辑）。
// 某次请求没命中已有会话时，拿本轮归一化后的消息与最近最相似的一份比较，输出：
//   - 历史首个差异在第几条、正文/工具调用差在哪（判断客户端是否改写/裁剪了历史）；
//   - scope 各字段（模型/思考/内置工具/tools 列表/tool_choice/请求域）是否变化；
//   - tools 列表具体是第几个工具变了。
// 只对「看起来像同一段对话」（有共同前缀或同一请求域）的未命中打印，普通新对话不刷屏。

const convDebugMax = 24

type convDebugMsg struct {
	Canon     string // 归一化后整条消息的 canonical JSON
	Role      string
	Name      string
	ToolID    string
	Content   string
	ToolCalls string // tool_calls 的 canonical JSON，空串表示没有
}

type convDebugEntry struct {
	At          time.Time
	Key         string
	Scope       string
	ScopeDetail string
	Fields      convScopeFields // Tools 置空，tools 单独存
	ToolsJSON   string
	ToolSigs    []string // 每个 tool 的 canonical JSON，用来定位第几个工具变了
	ToolNames   []string
	Messages    []convDebugMsg
}

var (
	convDebugMu   sync.Mutex
	convDebugRing []convDebugEntry
)

func debugMessages(messages []map[string]interface{}) []convDebugMsg {
	out := make([]convDebugMsg, 0, len(messages))
	for _, m := range messages {
		canon, _ := json.Marshal(m)
		dm := convDebugMsg{
			Canon:   string(canon),
			Role:    getStr(m, "role"),
			Name:    getStr(m, "name"),
			ToolID:  getStr(m, "tool_call_id"),
			Content: getStr(m, "content"),
		}
		if tc, ok := m["tool_calls"]; ok && tc != nil {
			if b, err := json.Marshal(tc); err == nil && string(b) != "null" {
				dm.ToolCalls = string(b)
			}
		}
		out = append(out, dm)
	}
	return out
}

func debugToolInfo(fields convScopeFields) (toolsJSON string, sigs, names []string) {
	if len(fields.Tools) == 0 {
		return "null", nil, nil
	}
	b, _ := json.Marshal(fields.Tools)
	toolsJSON = string(b)
	sigs = make([]string, len(fields.Tools))
	names = make([]string, len(fields.Tools))
	for i, t := range fields.Tools {
		sb, _ := json.Marshal(t)
		sigs[i] = string(sb)
		if fn, ok := t["function"].(map[string]interface{}); ok {
			names[i] = getStr(fn, "name")
		}
	}
	return
}

// convDebugRecord 在续接成功写回（convPut）时记一份快照（仅内存，环形保留最近 24 份）。
func convDebugRecord(key, scope string, opt conversationOptions, mc ModelConfig, tools []map[string]interface{}, choice interface{}, messages []map[string]interface{}) {
	fields := buildConvScopeFields(mc, tools, choice, opt.requestScope)
	toolsJSON, sigs, names := debugToolInfo(fields)
	fields.Tools = nil // 避免在快照里重复存一份大 tools
	e := convDebugEntry{
		At: time.Now(), Key: key, Scope: scope, ScopeDetail: opt.requestScopeDetail,
		Fields: fields, ToolsJSON: toolsJSON, ToolSigs: sigs, ToolNames: names,
		Messages: debugMessages(messages),
	}
	convDebugMu.Lock()
	convDebugRing = append(convDebugRing, e)
	if len(convDebugRing) > convDebugMax {
		convDebugRing = append([]convDebugEntry(nil), convDebugRing[len(convDebugRing)-convDebugMax:]...)
	}
	convDebugMu.Unlock()
}

// convDebugMiss 在 convTake 没命中任何已有会话时调用，打印与最近最相似会话的差异。
func convDebugMiss(messages []map[string]interface{}, scope string, opt conversationOptions, mc ModelConfig, tools []map[string]interface{}, choice interface{}) {
	incoming := debugMessages(messages)
	inFields := buildConvScopeFields(mc, tools, choice, opt.requestScope)
	inToolsJSON, inSigs, inNames := debugToolInfo(inFields)
	inFields.Tools = nil

	convDebugMu.Lock()
	ring := append([]convDebugEntry(nil), convDebugRing...)
	convDebugMu.Unlock()
	if len(ring) == 0 {
		return
	}

	// 找共同前缀最长的快照；同前缀长度优先 scope 相同的，其次更新的。
	bestIdx, bestCP := -1, -1
	for i := range ring {
		e := &ring[i]
		cp := 0
		for cp < len(e.Messages) && cp < len(incoming) && e.Messages[cp].Canon == incoming[cp].Canon {
			cp++
		}
		better := cp > bestCP
		if cp == bestCP && bestIdx >= 0 {
			prev := &ring[bestIdx]
			if (e.Scope == scope) != (prev.Scope == scope) {
				better = e.Scope == scope
			} else if e.Scope == scope && e.At.After(prev.At) {
				better = true
			} else if e.Scope != scope && e.Fields.Caller == inFields.Caller && e.At.After(prev.At) {
				better = true
			}
		}
		if better {
			bestIdx, bestCP = i, cp
		}
	}
	if bestIdx < 0 {
		return
	}
	best := &ring[bestIdx]
	sameRequestScope := best.Fields.Caller == inFields.Caller
	if bestCP == 0 && best.Scope != scope && !sameRequestScope {
		return // 毫不相干的新对话，不打日志
	}
	// 只有 system 提示相同、第一条用户消息就不同：普通的新开对话，不刷日志。
	if bestCP == 1 && len(best.Messages) > 1 && len(incoming) > 1 &&
		best.Messages[1].Role == "user" && incoming[1].Role == "user" {
		return
	}

	convDiagf("[conv-diag] 未命中续接：对比最近会话 #%s（%.0f 秒前写入），共同前缀 %d 条；存量 %d 条（含上轮回复），本轮 %d 条",
		shortKey(best.Key), time.Since(best.At).Seconds(), bestCP, len(best.Messages), len(incoming))

	// ---- scope 字段对比 ----
	var diffs []string
	if best.Fields.Caller != inFields.Caller {
		diffs = append(diffs, fmt.Sprintf("requestScope 不同（存: %s；本节: %s）", firstNonEmpty(best.ScopeDetail, "无详情"), firstNonEmpty(opt.requestScopeDetail, "无详情")))
	}
	if best.Fields.Model != inFields.Model {
		diffs = append(diffs, fmt.Sprintf("模型 HexID %s→%s", best.Fields.Model, inFields.Model))
	}
	if best.Fields.Mode != inFields.Mode {
		diffs = append(diffs, fmt.Sprintf("Mode %d→%d", best.Fields.Mode, inFields.Mode))
	}
	if best.Fields.Thinking != inFields.Thinking {
		diffs = append(diffs, fmt.Sprintf("Thinking %d→%d", best.Fields.Thinking, inFields.Thinking))
	}
	if best.Fields.Tool != inFields.Tool {
		diffs = append(diffs, fmt.Sprintf("内置 Tool %d→%d", best.Fields.Tool, inFields.Tool))
	}
	if best.Fields.Account != inFields.Account {
		diffs = append(diffs, fmt.Sprintf("PinAccountID %d→%d", best.Fields.Account, inFields.Account))
	}
	if best.Fields.ToolMode != inFields.ToolMode || best.Fields.ForcedTool != inFields.ForcedTool {
		diffs = append(diffs, fmt.Sprintf("tool_choice(%s/%s)→(%s/%s)", best.Fields.ToolMode, best.Fields.ForcedTool, inFields.ToolMode, inFields.ForcedTool))
	}
	if best.ToolsJSON != inToolsJSON {
		diffs = append(diffs, fmt.Sprintf("tools 列表变化（%d 个→%d 个）: %s", len(best.ToolSigs), len(inSigs), describeToolsDiff(best, inSigs, inNames)))
	}
	if best.Scope == scope {
		convDiagf("[conv-diag] scope：完全一致（模型/思考/tools/tool_choice/请求域均未变）")
	} else if len(diffs) == 0 {
		convDiagf("[conv-diag] scope 哈希不同但已知字段都一致（可能有未记录的字段变化）")
	} else {
		convDiagf("[conv-diag] scope 不同：%s", strings.Join(diffs, "；"))
	}

	// ---- 历史对比 ----
	switch {
	case bestCP == len(best.Messages):
		convDiagf("[conv-diag] 历史：本轮以存量全部 %d 条为前缀，客户端没有改写历史；未命中只因 scope/tools 变化", len(best.Messages))
	case bestCP >= len(incoming):
		convDiagf("[conv-diag] 历史：本轮只有 %d 条，是存量 %d 条的前缀（客户端裁剪/压缩/回滚了历史）", len(incoming), len(best.Messages))
	default:
		sm, im := best.Messages[bestCP], incoming[bestCP]
		convDiagf("[conv-diag] 历史首个差异在第 %d 条（0 起）：存量 role=%s name=%q tool_call_id=%q | 本轮 role=%s name=%q tool_call_id=%q",
			bestCP, sm.Role, sm.Name, sm.ToolID, im.Role, im.Name, im.ToolID)
		if sm.Content != im.Content {
			convDiagf("[conv-diag] 正文差异：%s", describeTextDiff(sm.Content, im.Content))
		}
		if sm.ToolCalls != im.ToolCalls {
			convDiagf("[conv-diag] tool_calls 差异：%s", describeTextDiff(sm.ToolCalls, im.ToolCalls))
		}
		if sm.Content == im.Content && sm.ToolCalls == im.ToolCalls && sm.Canon != im.Canon {
			convDiagf("[conv-diag] 正文和 tool_calls 相同，差异在消息其他字段；存量=%s 本轮=%s",
				truncateRunes(sm.Canon, 260), truncateRunes(im.Canon, 260))
		}
	}
}

func describeToolsDiff(best *convDebugEntry, inSigs, inNames []string) string {
	n := len(best.ToolSigs)
	if len(inSigs) < n {
		n = len(inSigs)
	}
	for i := 0; i < n; i++ {
		if best.ToolSigs[i] != inSigs[i] {
			return fmt.Sprintf("第 %d 个工具 %q 不同（存量 %d 字符，本轮 %d 字符）", i, inNames[i], len(best.ToolSigs[i]), len(inSigs[i]))
		}
	}
	if len(best.ToolSigs) != len(inSigs) {
		if len(best.ToolSigs) > n {
			return fmt.Sprintf("存量多出 %d 个工具，第一个是 %q", len(best.ToolSigs)-n, best.ToolNames[n])
		}
		return fmt.Sprintf("本轮多出 %d 个工具，第一个是 %q", len(inSigs)-n, inNames[n])
	}
	return "内容不同"
}

// describeTextDiff 描述两段文本的差异：长度、首个差异字符位置、去首尾空白是否相同、
// 以及差异处附近片段（转义换行，方便日志单行看清是空白还是正文被改）。
func describeTextDiff(a, b string) string {
	ra, rb := []rune(a), []rune(b)
	i := 0
	for i < len(ra) && i < len(rb) && ra[i] == rb[i] {
		i++
	}
	trimSame := strings.TrimSpace(a) == strings.TrimSpace(b)
	var part string
	if i >= len(ra) && i >= len(rb) {
		part = "（首字符起完全相同？不应出现）"
	} else {
		part = fmt.Sprintf("存量差异处=%q 本轮差异处=%q", snippetAt(ra, i), snippetAt(rb, i))
	}
	// 尾部相同字符数，帮助识别只是尾部多了空白
	j := 0
	for j < len(ra)-i && j < len(rb)-i && ra[len(ra)-1-j] == rb[len(rb)-1-j] {
		j++
	}
	return fmt.Sprintf("存量 %d 字符 / 本轮 %d 字符，首个差异在第 %d 个字符（尾部相同 %d 字符），去首尾空白后相同=%v；%s",
		len(ra), len(rb), i, j, trimSame, part)
}

func snippetAt(r []rune, pos int) string {
	if pos > len(r) {
		pos = len(r)
	}
	start := pos - 24
	if start < 0 {
		start = 0
	}
	end := pos + 48
	if end > len(r) {
		end = len(r)
	}
	s := string(r[start:end])
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "\\r")
	s = strings.ReplaceAll(s, "\t", "\\t")
	if pos < len(r) {
		return "…" + s // 标记差异起点大致在开头附近
	}
	return s
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func shortKey(k string) string {
	if len(k) > 10 {
		return k[:10]
	}
	return k
}
