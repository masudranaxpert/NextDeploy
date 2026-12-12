package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"panel/internal/agent/omprpc"
)

// QueueSnapshot mirrors omp's pending steering and follow-up queues.
type QueueSnapshot struct {
	Steering    []string `json:"steering"`
	FollowUp    []string `json:"followUp"`
	LiveSteered int64    `json:"liveSteered"`
}

// PendingFormRequest holds an active HTML <form> prompt emitted by omp v19.5.1+.
type PendingFormRequest struct {
	ID   string `json:"id"`
	HTML string `json:"html"`
}

// PendingInputState holds an active select or editor prompt awaiting user input.
type PendingInputState struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"` // "select" | "editor"
	Title    string   `json:"title"`
	Options  []string `json:"options,omitempty"`
	Prefill  string   `json:"prefill,omitempty"`
	Approval bool     `json:"approval,omitempty"`
}

// PendingAskState holds an active multi-question "ask" dialog awaiting answers.
type PendingAskState struct {
	ID        string               `json:"id"`
	Questions []omprpc.AskQuestion `json:"questions"`
}

// LiveTurnSnapshot captures in-progress turn state so page reloads or SSE reconnects
// immediately resume streaming without losing partial output, queues, or prompts.
type LiveTurnSnapshot struct {
	Active          bool                `json:"active"`
	SessionPath     string              `json:"sessionPath,omitempty"`
	SessionID       string              `json:"sessionId,omitempty"`
	StartedAt       int64               `json:"startedAt,omitempty"`
	Messages        []HistoryMessage    `json:"messages,omitempty"`
	Queue           QueueSnapshot       `json:"queue"`
	PendingApproval *ApprovalRequest    `json:"pendingApproval,omitempty"`
	PendingInput    *PendingInputState  `json:"pendingInput,omitempty"`
	PendingAsk      *PendingAskState    `json:"pendingAsk,omitempty"`
	PendingForm     *PendingFormRequest `json:"pendingForm,omitempty"`
}

func normalizeQueue(q QueueSnapshot) QueueSnapshot {
	if q.Steering == nil {
		q.Steering = []string{}
	} else {
		q.Steering = append([]string(nil), q.Steering...)
	}
	if q.FollowUp == nil {
		q.FollowUp = []string{}
	} else {
		q.FollowUp = append([]string(nil), q.FollowUp...)
	}
	return q
}

func cloneHistoryMessages(src []HistoryMessage) []HistoryMessage {
	if len(src) == 0 {
		return nil
	}
	out := make([]HistoryMessage, len(src))
	for i, m := range src {
		out[i] = m
		if len(m.Attached) > 0 {
			out[i].Attached = append([]string(nil), m.Attached...)
		}
		if len(m.Images) > 0 {
			out[i].Images = append([]HistoryImage(nil), m.Images...)
		}
		if len(m.ToolCalls) > 0 {
			out[i].ToolCalls = make([]HistoryToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				out[i].ToolCalls[j] = tc
				if tc.Args != nil {
					argsCopy := make(map[string]any, len(tc.Args))
					for k, v := range tc.Args {
						argsCopy[k] = v
					}
					out[i].ToolCalls[j].Args = argsCopy
				}
				if len(tc.Details) > 0 {
					out[i].ToolCalls[j].Details = append(json.RawMessage(nil), tc.Details...)
				}
			}
		}
	}
	return out
}

func toHistoryImages(imgs []omprpc.ImageContent) []HistoryImage {
	if len(imgs) == 0 {
		return nil
	}
	out := make([]HistoryImage, 0, len(imgs))
	for _, im := range imgs {
		if im.Data == "" {
			continue
		}
		out = append(out, HistoryImage{
			MimeType: im.MimeType,
			Data:     im.Data,
		})
	}
	return out
}

func extractUserMessageParts(um omprpc.UserMessage) (string, []HistoryImage) {
	if um.Content.String != nil {
		return *um.Content.String, nil
	}
	var b strings.Builder
	var imgs []HistoryImage
	for _, item := range um.Content.Array {
		switch v := item.Value.(type) {
		case omprpc.TextContent:
			b.WriteString(v.Text)
		case omprpc.ImageContent:
			if v.Data != "" {
				imgs = append(imgs, HistoryImage{MimeType: v.MimeType, Data: v.Data})
			}
		}
	}
	return b.String(), imgs
}

func parseToolResultJSON(raw string) (string, json.RawMessage) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	var obj struct {
		Content json.RawMessage `json:"content"`
		Details json.RawMessage `json:"details"`
	}
	if json.Unmarshal([]byte(trimmed), &obj) == nil && (len(obj.Content) > 0 || len(obj.Details) > 0) {
		text := textOf(obj.Content)
		if text == "" && len(obj.Content) > 0 {
			text = string(obj.Content)
		}
		var details json.RawMessage
		if len(obj.Details) > 0 && string(obj.Details) != "null" {
			details = obj.Details
		}
		return text, details
	}
	return raw, nil
}

func (m *Manager) setActiveSession(path, id string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if path != "" {
		m.activeSessionPath = path
	}
	if id != "" {
		m.activeSessionID = id
	}
}

func (m *Manager) beginLiveTurn(userText string, images []omprpc.ImageContent) {
	now := time.Now().UnixMilli()
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	m.liveActive = true
	m.liveStartedAt = now
	m.liveMsgs = []HistoryMessage{
		{
			ID:        fmt.Sprintf("live_u_%d", time.Now().UnixNano()),
			Role:      "user",
			Content:   userText,
			Images:    toHistoryImages(images),
			Timestamp: now,
		},
		{
			ID:        fmt.Sprintf("live_a_%d", time.Now().UnixNano()),
			Role:      "assistant",
			Timestamp: now,
		},
	}
	m.pendingApproval = nil
	m.pendingInputUI = nil
	m.pendingAskUI = nil
	m.pendingFormUI = nil
}

// ensureLiveAssistantLocked returns the trailing assistant message, creating one if absent.
// Caller must hold m.liveMu.Lock().
func (m *Manager) ensureLiveAssistantLocked() *HistoryMessage {
	if !m.liveActive {
		m.liveActive = true
		if m.liveStartedAt == 0 {
			m.liveStartedAt = time.Now().UnixMilli()
		}
	}
	n := len(m.liveMsgs)
	if n == 0 || m.liveMsgs[n-1].Role != "assistant" {
		m.liveMsgs = append(m.liveMsgs, HistoryMessage{
			ID:        fmt.Sprintf("live_a_%d", time.Now().UnixNano()),
			Role:      "assistant",
			Timestamp: time.Now().UnixMilli(),
		})
		n = len(m.liveMsgs)
	}
	return &m.liveMsgs[n-1]
}

func (m *Manager) recordLiveTextDelta(delta string) {
	if delta == "" {
		return
	}
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	m.ensureLiveAssistantLocked().Content += delta
}

func (m *Manager) recordLiveThinkingDelta(delta string) {
	if delta == "" {
		return
	}
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	m.ensureLiveAssistantLocked().Thinking += delta
}

func (m *Manager) recordLiveAssistantNote(text string) {
	if text == "" {
		return
	}
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	cur := m.ensureLiveAssistantLocked()
	if cur.Content != "" {
		cur.Content += "\n\n" + text
	} else {
		cur.Content = text
	}
}

func (m *Manager) recordLiveToolStart(id, name, argsJSON, intent string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	cur := m.ensureLiveAssistantLocked()

	var parsedArgs map[string]any
	if strings.TrimSpace(argsJSON) != "" {
		_ = json.Unmarshal([]byte(argsJSON), &parsedArgs)
	}
	for i := range cur.ToolCalls {
		if id != "" && cur.ToolCalls[i].ID == id {
			cur.ToolCalls[i].Name = name
			cur.ToolCalls[i].Args = parsedArgs
			cur.ToolCalls[i].Intent = intent
			cur.ToolCalls[i].Status = "running"
			return
		}
	}
	cur.ToolCalls = append(cur.ToolCalls, HistoryToolCall{
		ID:     id,
		Name:   name,
		Args:   parsedArgs,
		Intent: intent,
		Status: "running",
	})
}

func (m *Manager) recordLiveToolUpdate(id, partial string) {
	if id == "" {
		return
	}
	text, details := parseToolResultJSON(partial)
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	cur := m.ensureLiveAssistantLocked()
	for i := range cur.ToolCalls {
		if cur.ToolCalls[i].ID == id {
			cur.ToolCalls[i].Result = text
			if len(details) > 0 {
				cur.ToolCalls[i].Details = details
			}
			return
		}
	}
}

func (m *Manager) recordLiveToolEnd(id, name, resultJSON string, isErr bool) {
	text, details := parseToolResultJSON(resultJSON)
	status := "completed"
	if isErr {
		status = "failed"
	}
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	cur := m.ensureLiveAssistantLocked()
	for i := range cur.ToolCalls {
		same := (id != "" && cur.ToolCalls[i].ID == id) ||
			(id == "" && cur.ToolCalls[i].Name == name && cur.ToolCalls[i].Status == "running")
		if same {
			if name != "" {
				cur.ToolCalls[i].Name = name
			}
			cur.ToolCalls[i].Result = text
			if len(details) > 0 {
				cur.ToolCalls[i].Details = details
			}
			cur.ToolCalls[i].Status = status
			return
		}
	}
	cur.ToolCalls = append(cur.ToolCalls, HistoryToolCall{
		ID:      id,
		Name:    name,
		Result:  text,
		Details: details,
		Status:  status,
	})
}

// recordLiveUserDelivered records a delivered user message from MessageStartEvent.
// If it duplicates the initial prompt recorded by beginLiveTurn (before any assistant
// output arrived), emitted is false so SSE subscribers don't receive a duplicate bubble.
func (m *Manager) recordLiveUserDelivered(text string, images []HistoryImage, ts int64) (HistoryMessage, bool) {
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	m.liveMu.Lock()
	defer m.liveMu.Unlock()

	if len(m.liveMsgs) == 2 && m.liveMsgs[0].Role == "user" && m.liveMsgs[1].Role == "assistant" {
		a := m.liveMsgs[1]
		emptyAssistant := a.Content == "" && a.Thinking == "" && len(a.ToolCalls) == 0
		if emptyAssistant && strings.TrimSpace(m.liveMsgs[0].Content) == strings.TrimSpace(text) {
			return HistoryMessage{}, false
		}
	}
	// Collapse empty trailing assistant placeholder before appending delivered steer/follow-up
	if n := len(m.liveMsgs); n > 0 && m.liveMsgs[n-1].Role == "assistant" {
		a := m.liveMsgs[n-1]
		if a.Content == "" && a.Thinking == "" && len(a.ToolCalls) == 0 {
			m.liveMsgs = m.liveMsgs[:n-1]
		}
	}

	msg := HistoryMessage{
		ID:        fmt.Sprintf("live_u_%d", time.Now().UnixNano()),
		Role:      "user",
		Content:   text,
		Images:    images,
		Timestamp: ts,
	}
	if !m.liveActive {
		m.liveActive = true
		m.liveStartedAt = ts
	}
	m.liveMsgs = append(m.liveMsgs, msg)
	return msg, true
}

// recordLiveAssistantStart opens a new assistant turn in liveMsgs only when the
// trailing message is a user message, keeping consecutive tool-loop assistant steps
// collapsed into a single assistant turn (matching mapHistory).
func (m *Manager) recordLiveAssistantStart() (HistoryMessage, bool) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if !m.liveActive {
		m.liveActive = true
		if m.liveStartedAt == 0 {
			m.liveStartedAt = time.Now().UnixMilli()
		}
	}
	if n := len(m.liveMsgs); n == 0 || m.liveMsgs[n-1].Role != "assistant" {
		msg := HistoryMessage{
			ID:        fmt.Sprintf("live_a_%d", time.Now().UnixNano()),
			Role:      "assistant",
			Timestamp: time.Now().UnixMilli(),
		}
		m.liveMsgs = append(m.liveMsgs, msg)
		return msg, true
	}
	return HistoryMessage{}, false
}

func (m *Manager) recordLiveQueue(q QueueSnapshot) {
	nq := normalizeQueue(q)
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	m.liveQueue = nq
}

func (m *Manager) setPendingApproval(a *ApprovalRequest) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if a == nil {
		m.pendingApproval = nil
		return
	}
	cp := *a
	m.pendingApproval = &cp
}

func (m *Manager) clearPendingApproval(id string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.pendingApproval != nil && (id == "" || m.pendingApproval.ID == id) {
		m.pendingApproval = nil
	}
}

func (m *Manager) setPendingInput(in *PendingInputState) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if in == nil {
		m.pendingInputUI = nil
		return
	}
	cp := *in
	if len(in.Options) > 0 {
		cp.Options = append([]string(nil), in.Options...)
	}
	m.pendingInputUI = &cp
}

func (m *Manager) clearPendingInput(id string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.pendingInputUI != nil && (id == "" || m.pendingInputUI.ID == id) {
		m.pendingInputUI = nil
	}
}

func (m *Manager) setPendingAsk(ask *PendingAskState) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if ask == nil {
		m.pendingAskUI = nil
		return
	}
	cp := *ask
	if len(ask.Questions) > 0 {
		cp.Questions = append([]omprpc.AskQuestion(nil), ask.Questions...)
	}
	m.pendingAskUI = &cp
}

func (m *Manager) clearPendingAsk(id string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.pendingAskUI != nil && (id == "" || m.pendingAskUI.ID == id) {
		m.pendingAskUI = nil
	}
}

func (m *Manager) setPendingForm(f *PendingFormRequest) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if f == nil {
		m.pendingFormUI = nil
		return
	}
	cp := *f
	m.pendingFormUI = &cp
}

func (m *Manager) clearPendingForm(id string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.pendingFormUI != nil && (id == "" || m.pendingFormUI.ID == id) {
		m.pendingFormUI = nil
	}
}

func (m *Manager) clearPendingUIByID(id string) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.pendingApproval != nil && m.pendingApproval.ID == id {
		m.pendingApproval = nil
	}
	if m.pendingInputUI != nil && m.pendingInputUI.ID == id {
		m.pendingInputUI = nil
	}
	if m.pendingAskUI != nil && m.pendingAskUI.ID == id {
		m.pendingAskUI = nil
	}
	if m.pendingFormUI != nil && m.pendingFormUI.ID == id {
		m.pendingFormUI = nil
	}
}

func (m *Manager) clearLiveTurn() {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	m.liveActive = false
	m.liveStartedAt = 0
	m.liveMsgs = nil
	m.liveQueue = QueueSnapshot{Steering: []string{}, FollowUp: []string{}}
	m.pendingApproval = nil
	m.pendingInputUI = nil
	m.pendingAskUI = nil
	m.pendingFormUI = nil
}

// LiveSnapshot returns a deep copy of the active turn, queue, and pending UI state.
func (m *Manager) LiveSnapshot() LiveTurnSnapshot {
	m.liveMu.RLock()
	defer m.liveMu.RUnlock()

	snap := LiveTurnSnapshot{
		Active:      m.activePrompt.Load() || m.liveActive,
		SessionPath: m.activeSessionPath,
		SessionID:   m.activeSessionID,
		StartedAt:   m.liveStartedAt,
		Messages:    cloneHistoryMessages(m.liveMsgs),
		Queue:       normalizeQueue(m.liveQueue),
	}
	if m.pendingApproval != nil {
		cp := *m.pendingApproval
		snap.PendingApproval = &cp
	}
	if m.pendingInputUI != nil {
		cp := *m.pendingInputUI
		if len(m.pendingInputUI.Options) > 0 {
			cp.Options = append([]string(nil), m.pendingInputUI.Options...)
		}
		snap.PendingInput = &cp
	}
	if m.pendingAskUI != nil {
		cp := *m.pendingAskUI
		if len(m.pendingAskUI.Questions) > 0 {
			cp.Questions = append([]omprpc.AskQuestion(nil), m.pendingAskUI.Questions...)
		}
		snap.PendingAsk = &cp
	}
	if m.pendingFormUI != nil {
		cp := *m.pendingFormUI
		snap.PendingForm = &cp
	}
	return snap
}

// SubmitForm resolves or cancels (when data == nil) a pending HTML form dialog.
func (m *Manager) SubmitForm(id string, data map[string]json.RawMessage) bool {
	m.mu.Lock()
	ch, ok := m.pendingForms[id]
	if ok {
		delete(m.pendingForms, id)
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- data:
		m.clearPendingForm(id)
		return true
	default:
		return false
	}
}

// cancelAllPendingUI closes and clears every pending interactive prompt channel so
// blocked RPC UI handlers immediately emit cancellation responses on abort/crash.
func (m *Manager) cancelAllPendingUI() {
	m.mu.Lock()
	confs := make([]chan bool, 0, len(m.confirmations))
	for id, ch := range m.confirmations {
		confs = append(confs, ch)
		delete(m.confirmations, id)
	}
	inputs := make([]chan string, 0, len(m.pendingInputs))
	for id, ch := range m.pendingInputs {
		inputs = append(inputs, ch)
		delete(m.pendingInputs, id)
	}
	asks := make([]chan []omprpc.AskAnswer, 0, len(m.pendingAsks))
	for id, ch := range m.pendingAsks {
		asks = append(asks, ch)
		delete(m.pendingAsks, id)
	}
	forms := make([]chan map[string]json.RawMessage, 0, len(m.pendingForms))
	for id, ch := range m.pendingForms {
		forms = append(forms, ch)
		delete(m.pendingForms, id)
	}
	m.mu.Unlock()

	for _, ch := range confs {
		close(ch)
	}
	for _, ch := range inputs {
		close(ch)
	}
	for _, ch := range asks {
		close(ch)
	}
	for _, ch := range forms {
		close(ch)
	}

	m.liveMu.Lock()
	m.pendingApproval = nil
	m.pendingInputUI = nil
	m.pendingAskUI = nil
	m.pendingFormUI = nil
	m.liveMu.Unlock()
}
