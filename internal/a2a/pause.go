package a2a

import (
	"bytes"
	"encoding/json"
	"strings"
)

// A paused step is an input-required status whose message carries one or more
// long-running adk_request_confirmation calls: tool approvals and ask_user
// questions, directly or relayed from a subagent via hitl_parts.

const (
	ItemTool      = "tool"
	ItemQuestions = "questions"

	UnsupportedEmptyID       = "empty-id"
	UnsupportedNoParts       = "subagent-without-parts"
	UnsupportedNested        = "nested-subagent"
	UnsupportedManyQuestions = "multiple-questions"
	UnsupportedCredential    = "credential"
	UnsupportedMalformed     = "malformed"
	UnsupportedDuplicateKey  = "duplicate-key"
	UnsupportedInvalidKey    = "invalid-key"
	UnsupportedTooManyItems  = "too-many-items"

	// MaxPauseItems is the most items the portal accepts decisions for in one step.
	MaxPauseItems = 50

	// subagentSep joins names in kagent's agent-tool names (ui/src/lib/utils.ts).
	subagentSep = "__NS__"
)

// PauseItem is one decision the user must make.
type PauseItem struct {
	Key       string     `json:"key"`     // decision key
	ConfID    string     `json:"conf_id"` // adk_request_confirmation call id (outer)
	Kind      string     `json:"kind"`    // ItemTool | ItemQuestions
	Name      string     `json:"name,omitempty"`
	Args      string     `json:"args,omitempty"` // indented JSON, NOT truncated
	Questions []Question `json:"questions,omitempty"`
	Subagent  string     `json:"subagent,omitempty"`
}

// Pause is everything a paused step is waiting on. Unsupported, when set,
// says why the portal can't answer it.
type Pause struct {
	Items       []PauseItem `json:"items"`
	Unsupported string      `json:"unsupported,omitempty"`

	credential bool
	malformed  bool
	noParts    bool
	nested     bool
}

// FormatArgsFull pretty-prints args JSON without a size cap. Empty or null
// gives "".
func FormatArgsFull(raw json.RawMessage) string {
	if isEmptyJSON(raw) {
		return ""
	}
	return indent(raw)
}

type pauseCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// AddPart adds a data part to the pause. It returns false if the part is not
// a long-running confirmation or credential request; a repeated confirmation
// is ignored but still returns true.
func (p *Pause) AddPart(meta map[string]json.RawMessage, data json.RawMessage) bool {
	if metaType(meta) != "function_call" {
		return false
	}
	if v, ok := metaValue(meta, "is_long_running"); !ok || !bytes.Equal(bytes.TrimSpace(v), []byte("true")) {
		return false
	}
	var d struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Args struct {
			Orig pauseCall `json:"originalFunctionCall"`
			Conf struct {
				Payload struct {
					TaskID   string `json:"task_id"`
					Subagent string `json:"subagent_name"`
					Parts    []struct {
						Orig pauseCall `json:"originalFunctionCall"`
					} `json:"hitl_parts"`
				} `json:"payload"`
			} `json:"toolConfirmation"`
		} `json:"args"`
	}
	if json.Unmarshal(data, &d) != nil {
		// Long-running call we can't read: it may be waiting on a decision.
		p.malformed = true
		p.Unsupported = p.unsupported()
		return true
	}
	switch d.Name {
	case credentialCall:
		p.credential = true
	case confirmationCall:
		if d.ID != "" && p.hasConf(d.ID) {
			return true
		}
		pl := d.Args.Conf.Payload
		switch {
		case len(pl.Parts) > 0:
			for _, part := range pl.Parts {
				if strings.Contains(part.Orig.Name, subagentSep) {
					p.nested = true
				}
				p.Items = append(p.Items, newPauseItem(d.ID, part.Orig, pl.Subagent))
			}
		case pl.TaskID != "":
			p.noParts = true
		default:
			p.Items = append(p.Items, newPauseItem(d.ID, d.Args.Orig, ""))
		}
	default:
		return false
	}
	p.Unsupported = p.unsupported()
	return true
}

func newPauseItem(confID string, c pauseCall, subagent string) PauseItem {
	it := PauseItem{Key: c.ID, ConfID: confID, Kind: ItemTool, Name: c.Name, Subagent: subagent}
	if c.Name == askUserTool {
		var a struct {
			Questions []Question `json:"questions"`
		}
		_ = json.Unmarshal(c.Args, &a)
		it.Kind, it.Questions = ItemQuestions, a.Questions
	} else {
		it.Args = FormatArgsFull(c.Args)
	}
	return it
}

func (p *Pause) hasConf(id string) bool {
	for _, it := range p.Items {
		if it.ConfID == id {
			return true
		}
	}
	return false
}

// unsupported returns the first matching reason, in precedence order.
func (p *Pause) unsupported() string {
	if p.credential {
		return UnsupportedCredential
	}
	if p.malformed {
		return UnsupportedMalformed
	}
	questions := 0
	empty, dup, invalid := false, false, false
	seen := map[string]bool{}
	for _, it := range p.Items {
		if it.Key == "" || it.ConfID == "" {
			empty = true
		}
		if !ValidTaskID(it.Key) {
			invalid = true
		}
		if seen[it.Key] {
			dup = true
		}
		seen[it.Key] = true
		if it.Kind == ItemQuestions {
			questions++
		}
	}
	switch {
	case empty:
		return UnsupportedEmptyID
	case dup:
		return UnsupportedDuplicateKey
	case invalid:
		return UnsupportedInvalidKey
	case len(p.Items) > MaxPauseItems:
		return UnsupportedTooManyItems
	case p.noParts:
		return UnsupportedNoParts
	case p.nested:
		return UnsupportedNested
	case questions > 1:
		return UnsupportedManyQuestions
	}
	return ""
}

// Empty reports whether nothing was recognised: no items and nothing unsupported.
func (p *Pause) Empty() bool { return len(p.Items) == 0 && p.Unsupported == "" }

// Keys returns the item keys in item order.
func (p *Pause) Keys() []string {
	keys := make([]string, len(p.Items))
	for i, it := range p.Items {
		keys[i] = it.Key
	}
	return keys
}

// Item returns the item with the given decision key.
func (p *Pause) Item(key string) (PauseItem, bool) {
	for _, it := range p.Items {
		if it.Key == key {
			return it, true
		}
	}
	return PauseItem{}, false
}
