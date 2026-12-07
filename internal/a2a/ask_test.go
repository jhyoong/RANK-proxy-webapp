package a2a

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseDataPart_HidesHITLInternals(t *testing.T) {
	hidden := map[string]string{
		"confirmation call": askPart,
		"credential call":   `{"kind":"data","metadata":{"kagent_type":"function_call"},"data":{"id":"x","name":"adk_request_credential","args":{}}}`,
		"confirmation response": `{"kind":"data","metadata":{"kagent_type":"function_response"},
			"data":{"id":"adk-conf-1","name":"adk_request_confirmation","response":{"response":"{}"}}}`,
		"ask_user pending stub": `{"kind":"data","metadata":{"kagent_type":"function_response"},
			"data":{"id":"call_abc","name":"ask_user","response":{"status":"pending","questions":[]}}}`,
		"approval stub": `{"kind":"data","metadata":{"kagent_type":"function_response"},
			"data":{"id":"c","name":"k8s_delete_resource","response":{"status":"confirmation_requested","tool":"k8s_delete_resource"}}}`,
	}
	for name, p := range hidden {
		if c, r := ParseDataPart(meta(t, p)); c != nil || r != nil {
			t.Errorf("%s: got call=%+v result=%+v", name, c, r)
		}
	}
	// The ask_user call itself and its final answer stay visible as a tool.
	c, _ := ParseDataPart(meta(t, `{"kind":"data","metadata":{"kagent_type":"function_call"},"data":{"id":"call_abc","name":"ask_user","args":{}}}`))
	_, r := ParseDataPart(meta(t, `{"kind":"data","metadata":{"kagent_type":"function_response"},"data":{"id":"call_abc","name":"ask_user","response":{"result":"[]"}}}`))
	if c == nil || r == nil {
		t.Fatalf("ask_user call/result hidden: %v %v", c, r)
	}
}

func TestParseEvent_InputRequiredAsk(t *testing.T) {
	ev, err := parseEvent([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"status-update","taskId":"T1","contextId":"S1","final":true,
"status":{"state":"input-required","message":{"kind":"message","role":"agent","messageId":"m","parts":[` + askPart + `]}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.State != "input-required" || !ev.Final || ev.Pause == nil || len(ev.Pause.Items) != 1 || len(ev.Calls) != 0 || ev.Pause.Items[0].ConfID != "adk-conf-1" {
		t.Fatalf("ev = %+v", ev)
	}
}

func TestParseDecision(t *testing.T) {
	d := ParseDecision(json.RawMessage(`{"decision_type":"approve","ask_user_answers":[{"answer":["prod"]},{"answer":[]},{}]}`))
	if d == nil || d.Type != "approve" || !reflect.DeepEqual(d.Answers, [][]string{{"prod"}, {}, {}}) {
		t.Fatalf("got %+v", d)
	}
	if d := ParseDecision(json.RawMessage(`{"decision_type":"reject"}`)); d == nil || d.Type != "reject" || d.Answers != nil {
		t.Fatalf("reject: %+v", d)
	}
	if d := ParseDecision(json.RawMessage(`{"foo":1}`)); d != nil {
		t.Fatalf("not a decision: %+v", d)
	}
}

func TestValidTaskID(t *testing.T) {
	for _, s := range []string{"T1", "4cec67da-1234-4abc-8def-0123456789ab", "task_1.a:b"} {
		if !ValidTaskID(s) {
			t.Errorf("%q should be valid", s)
		}
	}
	for _, s := range []string{"", "a b", "../x", "x/y", strings.Repeat("a", 129), "é"} {
		if ValidTaskID(s) {
			t.Errorf("%q should be invalid", s)
		}
	}
}

func TestParseDecision_Batch(t *testing.T) {
	d := ParseDecision(json.RawMessage(`{"decision_type":"batch","decisions":{"a":"reject","b":"approve"},"rejection_reasons":{"a":"prod"}}`))
	if d == nil || d.Type != "batch" {
		t.Fatalf("got %+v", d)
	}
	for key, want := range map[string]struct {
		ok     bool
		reason string
	}{"a": {false, "prod"}, "b": {true, ""}, "missing": {true, ""}} {
		if ok, r := d.Outcome(key); ok != want.ok || r != want.reason {
			t.Errorf("Outcome(%q) = %v, %q", key, ok, r)
		}
	}
	rej := ParseDecision(json.RawMessage(`{"decision_type":"reject","rejection_reason":"no"}`))
	if ok, r := rej.Outcome("any"); ok || r != "no" {
		t.Errorf("reject: %v %q", ok, r)
	}
	app := ParseDecision(json.RawMessage(`{"decision_type":"approve","ask_user_answers":[{"answer":["x"]}]}`))
	if ok, r := app.Outcome("any"); !ok || r != "" {
		t.Errorf("approve: %v %q", ok, r)
	}
}
