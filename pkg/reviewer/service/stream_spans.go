package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"pr-review-server/pkg/reviewer/payload"
)

const (
	maxAgentSubSpans    = 2000
	maxSpanCommandChars = 200
)

type turnRecorder struct {
	secret          string
	spans           []payload.Span
	spanByID        map[string]int
	turnSeq         int
	toolSeq         int
	lastBoundary    time.Time
	currentTurnID   string
	msgTurns        map[string]int
	openTools       map[string]int
	toolSpanByUseID map[string]string
	pendingThinking int64
	lastTurnIdx     int
}

func newTurnRecorder(start time.Time, secret string) *turnRecorder {
	return &turnRecorder{
		secret:          secret,
		spanByID:        make(map[string]int),
		lastBoundary:    start.UTC(),
		msgTurns:        make(map[string]int),
		openTools:       make(map[string]int),
		toolSpanByUseID: make(map[string]string),
		lastTurnIdx:     -1,
	}
}

func (r *turnRecorder) ObserveClaude(ev map[string]any, now time.Time) {
	if r == nil || ev == nil {
		return
	}
	ts := claudeEventTime(ev, now)
	eventType, _ := ev["type"].(string)
	switch eventType {
	case "system":
		subtype, _ := ev["subtype"].(string)
		switch subtype {
		case "init":
			if len(r.spans) == 0 {
				r.lastBoundary = ts
			}
		case "thinking_tokens":
			if delta := jsonInt64(ev["estimated_tokens_delta"]); delta > 0 {
				r.pendingThinking += delta
			} else if est := jsonInt64(ev["estimated_tokens"]); est > 0 {
				r.pendingThinking += est
			}
		}
	case "assistant":
		isSubAgent := ev["parent_tool_use_id"] != nil
		parentID := ""
		if pUseID, _ := ev["parent_tool_use_id"].(string); pUseID != "" {
			parentID = r.toolSpanByUseID[pUseID]
		}
		turnKind, toolKind := "turn", "tool"
		if isSubAgent {
			turnKind, toolKind = "subagent_turn", "subagent_tool"
		}
		msg, _ := ev["message"].(map[string]any)
		msgID, _ := msg["id"].(string)
		model, _ := msg["model"].(string)
		if strings.HasPrefix(model, "<") {
			model = ""
		}
		var inTok, cachedTok, outTok int64
		if !isSubAgent {
			if usage, ok := msg["usage"].(map[string]any); ok {
				cachedTok = jsonInt64(usage["cache_read_input_tokens"])
				inTok = jsonInt64(usage["input_tokens"]) + cachedTok + jsonInt64(usage["cache_creation_input_tokens"])
				outTok = jsonInt64(usage["output_tokens"])
			}
		}

		var turnID string
		if msgID != "" {
			if idx, ok := r.msgTurns[msgID]; ok {
				sp := &r.spans[idx]
				if ts.After(sp.End) {
					sp.End = ts
					r.extendAncestors(idx)
				}
				if model != "" && sp.ResponseModel == "" {
					sp.ResponseModel = model
				}
				// Multi-chunk assistant lines for one message repeat or advance cumulative usage.
				sp.InputTokens = max(sp.InputTokens, inTok)
				sp.CacheReadInputTokens = max(sp.CacheReadInputTokens, cachedTok)
				sp.OutputTokens = max(sp.OutputTokens, outTok)
				if !isSubAgent && r.pendingThinking > 0 {
					sp.ReasoningOutputTokens += r.pendingThinking
					r.pendingThinking = 0
				}
				turnID = sp.ID
			} else {
				turnID = r.appendClaudeTurn(turnKind, parentID, msgID, model, ts, ev, inTok, cachedTok, outTok)
			}
		} else {
			turnID = r.appendClaudeTurn(turnKind, parentID, "", model, ts, ev, inTok, cachedTok, outTok)
		}
		r.currentTurnID = turnID

		if msg != nil {
			blocks, _ := msg["content"].([]any)
			for _, raw := range blocks {
				block, ok := raw.(map[string]any)
				if !ok || block["type"] != "tool_use" {
					continue
				}
				useID, _ := block["id"].(string)
				if useID != "" {
					if _, seen := r.toolSpanByUseID[useID]; seen {
						continue
					}
				}
				if len(r.spans) >= maxAgentSubSpans {
					continue
				}
				r.toolSeq++
				toolID := "tool-" + strconv.Itoa(r.toolSeq)
				name, _ := block["name"].(string)
				idx := r.appendSpan(payload.Span{
					ID:       toolID,
					ParentID: turnID,
					Kind:     toolKind,
					ToolName: name,
					Command:  r.formatCommand(claudeToolCommand(block["input"])),
					Start:    ts,
					Status:   "started",
				})
				if useID != "" {
					r.openTools[useID] = idx
					r.toolSpanByUseID[useID] = toolID
				}
			}
		}
		if ts.After(r.lastBoundary) {
			r.lastBoundary = ts
		}
	case "user":
		msg, _ := ev["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || block["type"] != "tool_result" {
				continue
			}
			useID, _ := block["tool_use_id"].(string)
			idx, ok := r.openTools[useID]
			if !ok {
				continue
			}
			sp := &r.spans[idx]
			if !sp.Start.IsZero() && ts.Before(sp.Start) {
				sp.Start = ts
			}
			sp.End = ts
			sp.OutputBytes = contentByteLen(block["content"])
			if isErr, _ := block["is_error"].(bool); isErr {
				sp.Status = "error"
			} else {
				sp.Status = "completed"
				if sp.Kind == "tool" {
					sp.ToolCalls = 1
				}
			}
			delete(r.openTools, useID)
			r.extendAncestors(idx)
		}
		if ts.After(r.lastBoundary) {
			r.lastBoundary = ts
		}
	case "result":
		if r.pendingThinking > 0 && r.lastTurnIdx >= 0 {
			r.spans[r.lastTurnIdx].ReasoningOutputTokens += r.pendingThinking
			r.pendingThinking = 0
		}
		r.closeOpenTools(ts, "incomplete")
	}
}

func (r *turnRecorder) appendClaudeTurn(kind, parentID, msgID, model string, ts time.Time, ev map[string]any, inTok, cachedTok, outTok int64) string {
	if len(r.spans) >= maxAgentSubSpans {
		if kind == "turn" {
			r.pendingThinking = 0
		}
		return r.currentTurnID
	}
	r.turnSeq++
	turnID := "turn-" + strconv.Itoa(r.turnSeq)
	turnStart := r.lastBoundary
	if turnStart.IsZero() || turnStart.After(ts) {
		turnStart = ts
	}
	if turnStart.Equal(ts) {
		if thinkMS, ok := ev["thinking_duration_ms"].(float64); ok && thinkMS > 0 {
			turnStart = ts.Add(-time.Duration(thinkMS) * time.Millisecond)
		}
	}
	var reasoning int64
	if kind == "turn" {
		reasoning = r.pendingThinking
		r.pendingThinking = 0
	}
	idx := r.appendSpan(payload.Span{
		ID:                    turnID,
		ParentID:              parentID,
		Kind:                  kind,
		Start:                 turnStart,
		End:                   ts,
		Status:                "completed",
		ResponseModel:         model,
		InputTokens:           inTok,
		CacheReadInputTokens:  cachedTok,
		OutputTokens:          outTok,
		ReasoningOutputTokens: reasoning,
	})
	if kind == "turn" {
		r.lastTurnIdx = idx
	}
	if msgID != "" {
		r.msgTurns[msgID] = idx
	}
	return turnID
}

func (r *turnRecorder) ObserveCodex(ev map[string]any, now time.Time) {
	if r == nil || ev == nil {
		return
	}
	ts := now.UTC()
	eventType, _ := ev["type"].(string)
	switch eventType {
	case "thread.started", "turn.started":
		r.lastBoundary = ts
		r.currentTurnID = ""
	case "item.started":
		item, _ := ev["item"].(map[string]any)
		itemType, _ := item["type"].(string)
		if !codexToolItemTypes[itemType] {
			return
		}
		if len(r.openTools) == 0 && !r.lastBoundary.IsZero() && len(r.spans) < maxAgentSubSpans {
			r.turnSeq++
			turnID := "turn-" + strconv.Itoa(r.turnSeq)
			turnStart := r.lastBoundary
			if turnStart.After(ts) {
				turnStart = ts
			}
			idx := r.appendSpan(payload.Span{
				ID:     turnID,
				Kind:   "turn",
				Start:  turnStart,
				End:    ts,
				Status: "completed",
			})
			r.currentTurnID = turnID
			r.lastTurnIdx = idx
		}
		if len(r.spans) >= maxAgentSubSpans {
			return
		}
		r.toolSeq++
		toolID := "tool-" + strconv.Itoa(r.toolSeq)
		idx := r.appendSpan(payload.Span{
			ID:       toolID,
			ParentID: r.currentTurnID,
			Kind:     "tool",
			ToolName: codexToolName(itemType, item),
			Command:  r.formatCommand(codexItemCommand(item)),
			Start:    ts,
			Status:   "started",
		})
		if itemID, _ := item["id"].(string); itemID != "" {
			r.openTools[itemID] = idx
		}
	case "item.completed":
		item, _ := ev["item"].(map[string]any)
		itemType, _ := item["type"].(string)
		switch {
		case itemType == "agent_message":
			if len(r.spans) < maxAgentSubSpans {
				r.turnSeq++
				turnID := "turn-" + strconv.Itoa(r.turnSeq)
				turnStart := r.lastBoundary
				if turnStart.IsZero() || turnStart.After(ts) {
					turnStart = ts
				}
				idx := r.appendSpan(payload.Span{
					ID:     turnID,
					Kind:   "turn",
					Start:  turnStart,
					End:    ts,
					Status: "completed",
				})
				r.currentTurnID = turnID
				r.lastTurnIdx = idx
			}
			r.lastBoundary = ts
		case codexToolItemTypes[itemType]:
			itemID, _ := item["id"].(string)
			idx, ok := -1, false
			if itemID != "" {
				idx, ok = r.openTools[itemID]
			}
			if !ok {
				if r.currentTurnID == "" && len(r.openTools) == 0 && !r.lastBoundary.IsZero() && len(r.spans) < maxAgentSubSpans {
					r.turnSeq++
					turnID := "turn-" + strconv.Itoa(r.turnSeq)
					turnStart := r.lastBoundary
					if turnStart.After(ts) {
						turnStart = ts
					}
					tIdx := r.appendSpan(payload.Span{
						ID:     turnID,
						Kind:   "turn",
						Start:  turnStart,
						End:    ts,
						Status: "completed",
					})
					r.currentTurnID = turnID
					r.lastTurnIdx = tIdx
				}
				if len(r.spans) < maxAgentSubSpans {
					r.toolSeq++
					toolID := "tool-" + strconv.Itoa(r.toolSeq)
					idx = r.appendSpan(payload.Span{
						ID:       toolID,
						ParentID: r.currentTurnID,
						Kind:     "tool",
						ToolName: codexToolName(itemType, item),
						Command:  r.formatCommand(codexItemCommand(item)),
						Start:    ts,
					})
					ok = true
				}
			}
			if ok {
				sp := &r.spans[idx]
				if !sp.Start.IsZero() && ts.Before(sp.Start) {
					sp.Start = ts
				}
				sp.End = ts
				if sp.ToolName == "" {
					sp.ToolName = codexToolName(itemType, item)
				}
				if sp.Command == "" {
					sp.Command = r.formatCommand(codexItemCommand(item))
				}
				if out, hasOut := item["aggregated_output"].(string); hasOut {
					sp.OutputBytes = len(out)
				}
				if code, hasCode := item["exit_code"].(float64); hasCode {
					c := int(code)
					sp.ExitCode = &c
				}
				if codexItemExecuted(item) {
					sp.Status = "completed"
					sp.ToolCalls = 1
				} else {
					sp.Status = "failed"
					if st, _ := item["status"].(string); st != "" && st != "completed" && st != "ok" && st != "success" {
						sp.Status = st
					}
				}
				if itemID != "" {
					delete(r.openTools, itemID)
				}
				r.extendAncestors(idx)
			}
			if len(r.openTools) == 0 {
				r.lastBoundary = ts
			}
		}
	case "turn.completed":
		r.closeOpenTools(ts, "incomplete")
	case "turn.failed", "error":
		r.closeOpenTools(ts, "error")
	}
}

func (r *turnRecorder) Finish(now time.Time) []payload.Span {
	if r == nil {
		return nil
	}
	r.closeOpenTools(now.UTC(), "incomplete")
	if len(r.spans) == 0 {
		return nil
	}
	out := make([]payload.Span, len(r.spans))
	copy(out, r.spans)
	return out
}

func (r *turnRecorder) appendSpan(sp payload.Span) int {
	idx := len(r.spans)
	r.spans = append(r.spans, sp)
	r.spanByID[sp.ID] = idx
	r.extendAncestors(idx)
	return idx
}

func (r *turnRecorder) extendAncestors(idx int) {
	for range len(r.spans) {
		child := r.spans[idx]
		if child.ParentID == "" {
			return
		}
		parentIdx, ok := r.spanByID[child.ParentID]
		if !ok || parentIdx == idx {
			return
		}
		parent := &r.spans[parentIdx]
		changed := false
		if !child.Start.IsZero() && (parent.Start.IsZero() || child.Start.Before(parent.Start)) {
			parent.Start = child.Start
			changed = true
		}
		if !child.End.IsZero() && (parent.End.IsZero() || child.End.After(parent.End)) {
			parent.End = child.End
			changed = true
		}
		if !changed {
			return
		}
		idx = parentIdx
	}
}

func (r *turnRecorder) closeOpenTools(ts time.Time, status string) {
	for id, idx := range r.openTools {
		sp := &r.spans[idx]
		if sp.End.IsZero() {
			if !sp.Start.IsZero() && ts.Before(sp.Start) {
				sp.End = sp.Start
			} else {
				sp.End = ts
			}
		}
		if sp.Status == "started" || sp.Status == "" {
			sp.Status = status
		}
		delete(r.openTools, id)
		r.extendAncestors(idx)
	}
}

func claudeEventTime(ev map[string]any, fallback time.Time) time.Time {
	if raw, ok := ev["timestamp"].(string); ok && raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return parsed.UTC()
		}
	}
	return fallback.UTC()
}

func jsonInt64(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

func (r *turnRecorder) formatCommand(cmd string) string {
	return truncateCommand(redactToken(cmd, r.secret), maxSpanCommandChars)
}

func claudeToolCommand(input any) string {
	m, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"command", "file_path", "path", "pattern", "query", "description"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func codexToolName(itemType string, item map[string]any) string {
	if itemType == "mcp_tool_call" {
		for _, key := range []string{"tool", "name"} {
			if s, ok := item[key].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return itemType
}

func codexItemCommand(item map[string]any) string {
	for _, key := range []string{"command", "query", "path"} {
		if s, ok := item[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func contentByteLen(content any) int {
	switch v := content.(type) {
	case string:
		return len(v)
	case []any:
		total := 0
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					total += len(text)
					continue
				}
			}
			if b, err := json.Marshal(item); err == nil {
				total += len(b)
			}
		}
		return total
	default:
		if content == nil {
			return 0
		}
		if b, err := json.Marshal(content); err == nil {
			return len(b)
		}
		return 0
	}
}

func truncateCommand(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars])
}
