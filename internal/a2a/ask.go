package a2a

import (
	"encoding/json"
)

// kagent's human-in-the-loop (HITL) flow. The ask_user tool pauses the task:
// the final status update is input-required and carries a long-running
// adk_request_confirmation function call whose originalFunctionCall is the
// ask_user call. The client resumes the same task with a message whose data
// part is {"decision_type":"approve","ask_user_answers":[{"answer":[...]}]},
// one entry per question, in question order. kagent's own UI does the same
// (ui/src/components/chat/ChatInterface.tsx, handleAskUserSubmit).

const (
	confirmationCall = "adk_request_confirmation"
	credentialCall   = "adk_request_credential"
	askUserTool      = "ask_user"
	resumeText       = "Answered questions"
	batchText        = "Decided tool approvals"
	maxTaskIDLen     = 128
)

// Question is one ask_user question. Choices may be empty (free text only).
type Question struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices,omitempty"`
	Multiple bool     `json:"multiple,omitempty"`
}

// metaValue reads adk_<key>, then kagent_<key>, as kagent's UI does.
func metaValue(m map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	if v, ok := m["adk_"+key]; ok {
		return v, true
	}
	v, ok := m["kagent_"+key]
	return v, ok
}

// hidden reports whether a tool call or result is HITL plumbing that kagent's
// UI doesn't show: the confirmation and credential calls (and their
// responses), and the stub results a paused tool returns.
func hidden(name string, response json.RawMessage) bool {
	if name == confirmationCall || name == credentialCall {
		return true
	}
	var r struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(response, &r) == nil {
		return r.Status == "pending" || r.Status == "confirmation_requested"
	}
	return false
}

// Decision is a user's HITL decision: Type is "approve", "reject" or
// "batch"; Answers holds the ask_user answers, if any. Batch decisions carry
// per-key Decisions ("approve"|"reject") and Reasons; a uniform reject carries
// Reason.
type Decision struct {
	Type      string
	Answers   [][]string
	Decisions map[string]string
	Reasons   map[string]string
	Reason    string
}

// Outcome reports what the decision means for the item with the given key,
// as kagent reads it: approve approves everything, reject rejects everything,
// and in a batch a missing key counts as approved.
func (d *Decision) Outcome(key string) (approved bool, reason string) {
	switch d.Type {
	case "reject":
		return false, d.Reason
	case "batch":
		if d.Decisions[key] == "reject" {
			return false, d.Reasons[key]
		}
		return true, ""
	}
	return true, ""
}

// ParseDecision reads a decision data part (one with a decision_type), or
// returns nil for any other part.
func ParseDecision(data json.RawMessage) *Decision {
	var d struct {
		Type    *string `json:"decision_type"`
		Answers []struct {
			Answer []string `json:"answer"`
		} `json:"ask_user_answers"`
		Decisions map[string]string `json:"decisions"`
		Reasons   map[string]string `json:"rejection_reasons"`
		Reason    string            `json:"rejection_reason"`
	}
	if json.Unmarshal(data, &d) != nil || d.Type == nil {
		return nil
	}
	out := &Decision{Type: *d.Type, Decisions: d.Decisions, Reasons: d.Reasons, Reason: d.Reason}
	if d.Answers != nil {
		out.Answers = make([][]string, len(d.Answers))
		for i, a := range d.Answers {
			out.Answers[i] = append([]string{}, a.Answer...)
		}
	}
	return out
}

// decisionRequest is a message/stream body resuming taskID with a decision
// data part and a display-only text part, as kagent's UI sends.
func decisionRequest(contextID, taskID, text string, decision map[string]any) any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      NewUUID(),
		"method":  "message/stream",
		"params": map[string]any{
			"message": map[string]any{
				"kind":      "message",
				"messageId": NewUUID(),
				"contextId": contextID,
				"taskId":    taskID,
				"role":      "user",
				"parts": []map[string]any{
					// No kagent_type metadata: kagent reads this as a decision, not a tool part.
					{"kind": "data", "metadata": map[string]any{}, "data": decision},
					{"kind": "text", "text": text},
				},
			},
		},
	}
}

// ValidTaskID reports whether s looks like a kagent task ID: 1-128 ASCII
// letters, digits, '-', '_', '.' or ':'.
func ValidTaskID(s string) bool {
	if s == "" || len(s) > maxTaskIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
			return false
		}
	}
	return true
}
