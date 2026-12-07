package a2a

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestValidate(t *testing.T) {
	tools := addAll(t, approvalPart)
	mixed := addAll(t, askPart, approvalPart)
	unsup := &Pause{Items: tools.Items, Unsupported: UnsupportedMalformed}
	yes, no := Choice{Approve: true}, Choice{Reason: "nope"}
	ans := [][]string{{"dev"}, {"x"}}
	tests := []struct {
		name    string
		p       *Pause
		choices map[string]Choice
		answers [][]string
		want    error
	}{
		{"all tools approve", tools, map[string]Choice{"call_del": yes}, nil, nil},
		{"missing key", mixed, map[string]Choice{"call_del": yes}, nil, ErrKeysMismatch},
		{"extra key", tools, map[string]Choice{"call_del": yes, "zzz": yes}, nil, ErrKeysMismatch},
		{"mixed approve all", mixed, map[string]Choice{"call_abc": yes, "call_del": yes}, ans, nil},
		{"mixed questions approved tool rejected", mixed, map[string]Choice{"call_abc": yes, "call_del": no}, ans, ErrAnswersAndReject},
		{"mixed questions rejected", mixed, map[string]Choice{"call_abc": no, "call_del": yes}, nil, nil},
		{"questions rejected with answers", mixed, map[string]Choice{"call_abc": no, "call_del": yes}, ans, ErrAnswersMismatch},
		{"wrong answer count", mixed, map[string]Choice{"call_abc": yes, "call_del": yes}, ans[:1], ErrAnswersMismatch},
		{"approved questions without answers", mixed, map[string]Choice{"call_abc": yes, "call_del": yes}, nil, ErrAnswersMismatch},
		{"unsupported", unsup, map[string]Choice{"call_del": yes}, nil, ErrUnsupported},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(tc.p, tc.choices, tc.answers); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// decisionData returns the decision data part and text of a request.
func decisionData(t *testing.T, req any) (map[string]any, string) {
	t.Helper()
	b, _ := json.Marshal(req)
	var r struct {
		Params struct {
			Message struct {
				TaskID, ContextID string
				Parts             []struct {
					Metadata map[string]any
					Data     map[string]any
					Text     string
				}
			}
		}
	}
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	m := r.Params.Message
	if m.TaskID != "t1" || m.ContextID != "c1" {
		t.Fatalf("ids: %+v", m)
	}
	if len(m.Parts) != 2 || len(m.Parts[0].Metadata) != 0 {
		t.Fatalf("parts: %+v", m.Parts)
	}
	return m.Parts[0].Data, m.Parts[1].Text
}

func toolPause(keys ...string) *Pause {
	p := &Pause{}
	for _, k := range keys {
		p.Items = append(p.Items, PauseItem{Key: k, ConfID: "conf-" + k, Kind: ItemTool})
	}
	return p
}

func TestDecideRequest_Batch(t *testing.T) {
	p := toolPause("call_del", "call_x")
	req := DecideRequest("c1", "t1", p, map[string]Choice{
		"call_del": {Reason: "prod"}, "call_x": {Approve: true}}, nil)
	data, text := decisionData(t, req)
	want := map[string]any{
		"decision_type":     "batch",
		"decisions":         map[string]any{"call_del": "reject", "call_x": "approve"},
		"rejection_reasons": map[string]any{"call_del": "prod"},
	}
	if !reflect.DeepEqual(data, want) || text != "Decided tool approvals" {
		t.Fatalf("got %v %q", data, text)
	}
}

func TestDecideRequest_BatchNoReasons(t *testing.T) {
	p := toolPause("a", "b")
	data, _ := decisionData(t, DecideRequest("c1", "t1", p, map[string]Choice{"a": {}, "b": {Approve: true}}, nil))
	if _, ok := data["rejection_reasons"]; ok {
		t.Fatalf("unexpected reasons: %v", data)
	}
}

func TestDecideRequest_SkipQuestionsApproveTool(t *testing.T) {
	p := addAll(t, askPart, approvalPart)
	data, _ := decisionData(t, DecideRequest("c1", "t1", p, map[string]Choice{"call_abc": {}, "call_del": {Approve: true}}, nil))
	want := map[string]any{"call_abc": "reject", "call_del": "approve"}
	if !reflect.DeepEqual(data["decisions"], want) {
		t.Fatalf("got %v", data)
	}
}

func TestDecideRequest_Answers(t *testing.T) {
	p := addAll(t, askPart)
	data, text := decisionData(t, DecideRequest("c1", "t1", p, map[string]Choice{"call_abc": {Approve: true}}, [][]string{{"dev"}, {"x"}}))
	want := map[string]any{"decision_type": "approve", "ask_user_answers": []any{
		map[string]any{"answer": []any{"dev"}}, map[string]any{"answer": []any{"x"}}}}
	if !reflect.DeepEqual(data, want) || text != "Answered questions" {
		t.Fatalf("got %v %q", data, text)
	}
}
