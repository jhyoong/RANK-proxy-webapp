package a2a

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// askPart is a kagent (Python ADK) ask_user confirmation data part.
const askPart = `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_confirmation","id":"adk-conf-1","args":{
 "originalFunctionCall":{"name":"ask_user","id":"call_abc","args":{"questions":[
   {"question":"Which env?","choices":["dev","prod"],"multiple":false},
   {"question":"Anything else?"}]}},
 "toolConfirmation":{"hint":"Which env?; Anything else?","confirmed":false,"payload":null}}}}`

func meta(t *testing.T, part string) (map[string]json.RawMessage, json.RawMessage) {
	t.Helper()
	var p rawPart
	if err := json.Unmarshal([]byte(part), &p); err != nil {
		t.Fatal(err)
	}
	return p.Metadata, p.Data
}

const approvalPart = `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_confirmation","id":"conf-del","args":{
 "originalFunctionCall":{"name":"delete_pod","id":"call_del","args":{"name":"web-1","namespace":"prod"}},
 "toolConfirmation":{"confirmed":false,"payload":null}}}}`

const subagentPart = `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_confirmation","id":"conf-sub","args":{
 "originalFunctionCall":{"name":"ops__NS__k8s_agent","id":"call_outer","args":{"request":"x"}},
 "toolConfirmation":{"confirmed":false,"payload":{"task_id":"st1","context_id":"sc1","subagent_name":"k8s_agent","hitl_parts":[
   {"originalFunctionCall":{"name":"scale","id":"in_1","args":{"replicas":0}}}]}}}}}`

func addAll(t *testing.T, parts ...string) *Pause {
	t.Helper()
	p := &Pause{}
	for _, s := range parts {
		p.AddPart(meta(t, s))
	}
	return p
}

func TestPause_DirectTool(t *testing.T) {
	p := addAll(t, approvalPart)
	if len(p.Items) != 1 || p.Unsupported != "" {
		t.Fatalf("got %+v", p)
	}
	it := p.Items[0]
	if it.Key != "call_del" || it.ConfID != "conf-del" || it.Kind != ItemTool || it.Name != "delete_pod" {
		t.Fatalf("item %+v", it)
	}
	if !strings.Contains(it.Args, `"namespace": "prod"`) {
		t.Fatalf("args %q", it.Args)
	}
}

func TestPause_Questions(t *testing.T) {
	p := addAll(t, askPart)
	if len(p.Items) != 1 {
		t.Fatalf("got %+v", p)
	}
	it := p.Items[0]
	if it.Kind != ItemQuestions || it.Key != "call_abc" || len(it.Questions) != 2 {
		t.Fatalf("item %+v", it)
	}
}

func TestPause_Subagent(t *testing.T) {
	p := addAll(t, subagentPart)
	if len(p.Items) != 1 || p.Unsupported != "" {
		t.Fatalf("got %+v", p)
	}
	it := p.Items[0]
	if it.Key != "in_1" || it.Name != "scale" || it.Subagent != "k8s_agent" || it.ConfID != "conf-sub" || it.Kind != ItemTool {
		t.Fatalf("item %+v", it)
	}
}

func TestPause_Mixed(t *testing.T) {
	p := addAll(t, askPart, approvalPart)
	if want := []string{"call_abc", "call_del"}; !reflect.DeepEqual(p.Keys(), want) || p.Unsupported != "" {
		t.Fatalf("got %v %q", p.Keys(), p.Unsupported)
	}
	if it, ok := p.Item("call_del"); !ok || it.Name != "delete_pod" {
		t.Fatalf("Item: %+v %v", it, ok)
	}
	if _, ok := p.Item("nope"); ok {
		t.Fatal("unexpected item")
	}
}

func TestPause_Dedupe(t *testing.T) {
	p := &Pause{}
	m, d := meta(t, approvalPart)
	if !p.AddPart(m, d) || !p.AddPart(m, d) {
		t.Fatal("AddPart should return true both times")
	}
	if len(p.Items) != 1 {
		t.Fatalf("items %+v", p.Items)
	}
}

func TestPause_ADKPrefix(t *testing.T) {
	s := strings.NewReplacer(`"kagent_type"`, `"adk_type"`, `"kagent_is_long_running"`, `"adk_is_long_running"`).Replace(approvalPart)
	if p := addAll(t, s); len(p.Items) != 1 {
		t.Fatalf("got %+v", p)
	}
}

func TestPause_NotConfirmation(t *testing.T) {
	cases := map[string]string{
		"plain call":       `{"kind":"data","metadata":{"kagent_type":"function_call"},"data":{"id":"x","name":"delete_pod","args":{}}}`,
		"not long running": strings.Replace(approvalPart, `"kagent_is_long_running":true`, `"kagent_is_long_running":false`, 1),
		"no flag":          strings.Replace(approvalPart, `,"kagent_is_long_running":true`, ``, 1),
		"response":         strings.Replace(approvalPart, `"function_call"`, `"function_response"`, 1),
	}
	for name, s := range cases {
		p := &Pause{}
		if p.AddPart(meta(t, s)) || !p.Empty() {
			t.Errorf("%s: recognised %+v", name, p)
		}
	}
}

func TestPause_Unsupported(t *testing.T) {
	cred := `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_credential","id":"cred-1","args":{}}}`
	cases := []struct {
		name  string
		parts []string
		want  string
	}{
		{"empty id", []string{strings.Replace(approvalPart, `"id":"call_del"`, `"id":""`, 1)}, UnsupportedEmptyID},
		{"no parts", []string{strings.Replace(subagentPart, `"hitl_parts":[
   {"originalFunctionCall":{"name":"scale","id":"in_1","args":{"replicas":0}}}]`, `"hitl_parts":[]`, 1)}, UnsupportedNoParts},
		{"nested", []string{strings.Replace(subagentPart, `"name":"scale"`, `"name":"a__NS__b"`, 1)}, UnsupportedNested},
		{"many questions", []string{askPart, strings.NewReplacer(`"adk-conf-1"`, `"adk-conf-2"`, `"call_abc"`, `"call_xyz"`).Replace(askPart)}, UnsupportedManyQuestions},
		{"credential", []string{cred}, UnsupportedCredential},
		{"credential beats empty id", []string{strings.Replace(approvalPart, `"id":"call_del"`, `"id":""`, 1), cred}, UnsupportedCredential},
	}
	for _, c := range cases {
		p := addAll(t, c.parts...)
		if p.Unsupported != c.want {
			t.Errorf("%s: Unsupported = %q, want %q", c.name, p.Unsupported, c.want)
		}
		if p.Empty() {
			t.Errorf("%s: Empty() = true", c.name)
		}
	}
}

func TestPause_ArgsNotTruncated(t *testing.T) {
	big := strings.Repeat("x", 200<<10)
	s := strings.Replace(approvalPart, `{"name":"web-1","namespace":"prod"}`, `{"data":"`+big+`"}`, 1)
	p := addAll(t, s)
	if len(p.Items) != 1 {
		t.Fatalf("got %+v", p)
	}
	if a := p.Items[0].Args; len(a) <= 200<<10 || strings.Contains(a, truncatedMarker) {
		t.Fatalf("args len %d", len(a))
	}
}

func TestPause_EmptyConfIDKeepsItems(t *testing.T) {
	a := strings.Replace(approvalPart, `"id":"conf-del"`, `"id":""`, 1)
	b := strings.Replace(a, `"id":"call_del"`, `"id":"call_two"`, 1)
	p := addAll(t, a, b)
	if len(p.Items) != 2 || p.Unsupported != UnsupportedEmptyID {
		t.Fatalf("got %+v", p)
	}
}

func TestPause_DuplicateKey(t *testing.T) {
	p := addAll(t, approvalPart, strings.Replace(approvalPart, `"id":"conf-del"`, `"id":"conf-other"`, 1))
	if len(p.Items) != 2 || p.Unsupported != UnsupportedDuplicateKey {
		t.Fatalf("got %+v", p)
	}
}

func TestPause_Malformed(t *testing.T) {
	p := &Pause{}
	if !p.AddPart(meta(t, strings.Replace(approvalPart, `"id":"conf-del"`, `"id":5`, 1))) {
		t.Fatal("want true")
	}
	if p.Unsupported != UnsupportedMalformed || p.Empty() {
		t.Fatalf("got %+v", p)
	}
	p.AddPart(meta(t, approvalPart)) // sticky
	if p.Unsupported != UnsupportedMalformed {
		t.Fatalf("not sticky: %q", p.Unsupported)
	}
}

func TestPause_SubagentTwoPartsDedupe(t *testing.T) {
	two := strings.Replace(subagentPart, `"args":{"replicas":0}}}]`, `"args":{"replicas":0}}},
   {"originalFunctionCall":{"name":"drain","id":"in_2","args":{}}}]`, 1)
	p := addAll(t, two, two)
	if want := []string{"in_1", "in_2"}; !reflect.DeepEqual(p.Keys(), want) || p.Unsupported != "" {
		t.Fatalf("got %v %q", p.Keys(), p.Unsupported)
	}
}

func TestPause_MixedDirectAndSubagent(t *testing.T) {
	p := addAll(t, approvalPart, subagentPart)
	if want := []string{"call_del", "in_1"}; !reflect.DeepEqual(p.Keys(), want) || p.Unsupported != "" {
		t.Fatalf("got %v %q", p.Keys(), p.Unsupported)
	}
}

func TestPause_InvalidKey(t *testing.T) {
	p := addAll(t, strings.Replace(approvalPart, `"id":"call_del"`, `"id":"call del/x"`, 1))
	if len(p.Items) != 1 || p.Unsupported != UnsupportedInvalidKey {
		t.Fatalf("got %+v", p)
	}
	// Duplicate key takes precedence over invalid key.
	bad := strings.Replace(approvalPart, `"id":"call_del"`, `"id":"call del"`, 1)
	p = addAll(t, approvalPart, strings.Replace(approvalPart, `"id":"conf-del"`, `"id":"conf-2"`, 1), bad)
	if p.Unsupported != UnsupportedDuplicateKey {
		t.Fatalf("precedence: %q", p.Unsupported)
	}
}

func TestPause_TooManyItems(t *testing.T) {
	parts := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		parts = append(parts, strings.NewReplacer(`"id":"conf-del"`, fmt.Sprintf(`"id":"conf-%d"`, i), `"id":"call_del"`, fmt.Sprintf(`"id":"call_%d"`, i)).Replace(approvalPart))
	}
	if p := addAll(t, parts[:50]...); p.Unsupported != "" {
		t.Fatalf("50 items: %q", p.Unsupported)
	}
	if p := addAll(t, parts...); len(p.Items) != 51 || p.Unsupported != UnsupportedTooManyItems {
		t.Fatalf("51 items: %d %q", len(p.Items), p.Unsupported)
	}
	// Invalid key beats too many items.
	bad := append([]string{strings.Replace(approvalPart, `"id":"call_del"`, `"id":"bad key"`, 1)}, parts...)
	if p := addAll(t, bad...); p.Unsupported != UnsupportedInvalidKey {
		t.Fatalf("precedence: %q", p.Unsupported)
	}
}
