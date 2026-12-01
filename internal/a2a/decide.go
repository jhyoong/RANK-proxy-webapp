package a2a

import "errors"

// Choice is the user's decision on one pause item. Reason applies only when
// the item is rejected.
type Choice struct {
	Approve bool
	Reason  string
}

var (
	ErrUnsupported      = errors.New("a2a: step can't be decided from the portal")
	ErrKeysMismatch     = errors.New("a2a: decided items don't match the waiting items")
	ErrAnswersMismatch  = errors.New("a2a: answers don't match the questions")
	ErrAnswersAndReject = errors.New("a2a: answers sent while rejecting a tool")
)

// Validate checks that choices and answers fit the pause.
func Validate(p *Pause, choices map[string]Choice, answers [][]string) error {
	if p.Unsupported != "" {
		return ErrUnsupported
	}
	if len(choices) != len(p.Items) {
		return ErrKeysMismatch
	}
	for _, k := range p.Keys() {
		if _, ok := choices[k]; !ok {
			return ErrKeysMismatch
		}
	}
	answered := false
	for _, it := range p.Items {
		if it.Kind != ItemQuestions || !choices[it.Key].Approve {
			continue
		}
		answered = true
		if answers == nil || len(answers) != len(it.Questions) {
			return ErrAnswersMismatch
		}
	}
	if !answered {
		if answers != nil {
			return ErrAnswersMismatch
		}
		return nil
	}
	for _, it := range p.Items {
		if it.Kind == ItemTool && !choices[it.Key].Approve {
			return ErrAnswersAndReject
		}
	}
	return nil
}

// DecideRequest builds the message/stream body that resumes taskID with the
// user's decisions. Call it only after Validate succeeds. Reasons on approved
// items are ignored.
func DecideRequest(contextID, taskID string, p *Pause, choices map[string]Choice, answers [][]string) any {
	if answers != nil {
		list := make([]map[string]any, len(answers))
		for i, a := range answers {
			if a == nil {
				a = []string{}
			}
			list[i] = map[string]any{"answer": a}
		}
		return decisionRequest(contextID, taskID, resumeText, map[string]any{"decision_type": "approve", "ask_user_answers": list})
	}
	decisions := make(map[string]string, len(p.Items))
	reasons := map[string]string{}
	for _, k := range p.Keys() {
		c := choices[k]
		if c.Approve {
			decisions[k] = "approve"
			continue
		}
		decisions[k] = "reject"
		if c.Reason != "" {
			reasons[k] = c.Reason
		}
	}
	d := map[string]any{"decision_type": "batch", "decisions": decisions}
	if len(reasons) > 0 {
		d["rejection_reasons"] = reasons
	}
	return decisionRequest(contextID, taskID, batchText, d)
}
