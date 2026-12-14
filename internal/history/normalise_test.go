package history_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/history"
)

var now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

const maxDur = 30 * time.Minute

// docTask is the task from docs/kagent-chat-via-rancher.md section 4, with
// the elided data bodies filled in.
func docTask(state, ts string) string {
	return `{"id":"4cec67da","contextId":"0891727d","kind":"task",
 "status":{"state":"` + state + `","timestamp":"` + ts + `"},
 "metadata":{"kagent_invocation_id":"e-16c16ec7","kagent_user_id":"u"},
 "history":[
   {"role":"user","messageId":"0f95ea83","parts":[{"kind":"text","text":"list pods"}]},
   {"role":"user","messageId":"0f95ea83","parts":[{"kind":"text","text":"list pods"}]},
   {"role":"agent","messageId":"a1","metadata":{"kagent_adk_partial":false},
    "parts":[{"kind":"text","text":"Let me check..."},{"kind":"data","metadata":{"kagent_type":"function_call"},
      "data":{"id":"call_1","name":"k8s_get_resources","args":{"resource_type":"pods","namespace":"default"}}}]},
   {"role":"agent","parts":[{"kind":"data","metadata":{"kagent_type":"function_response"},
      "data":{"id":"call_1","name":"k8s_get_resources","response":{"content":[{"type":"text","text":"pod/a Running"}],"isError":false}}}]},
   {"role":"agent","parts":[{"kind":"text","text":"Final answer ..."}]}],
 "artifacts":[{"artifactId":"x","parts":[{"kind":"text","text":"Final answer ..."}]}]}`
}

const doneTS = "2026-11-20T11:34:22.391479+00:00"

func mustNormalise(t *testing.T, tasks ...string) history.Transcript {
	t.Helper()
	tr, err := history.Normalise([]byte("["+strings.Join(tasks, ",")+"]"), now, maxDur)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func lastItem(tu history.Turn) history.Item { return tu.Items[len(tu.Items)-1] }

func TestNormalise_DocSample(t *testing.T) {
	tr := mustNormalise(t, docTask("completed", doneTS))
	if len(tr.Turns) != 1 || tr.Running {
		t.Fatalf("%+v", tr)
	}
	tu := tr.Turns[0]
	if tu.User != "list pods" || tu.State != "completed" {
		t.Fatalf("turn %+v", tu)
	}
	if len(tu.Items) != 3 {
		t.Fatalf("items %+v", tu.Items)
	}
	if it := tu.Items[0]; it.Kind != "text" || it.Text != "Let me check..." {
		t.Fatalf("item0 %+v", it)
	}
	it := tu.Items[1]
	if it.Kind != "tool" || it.ID != "call_1" || it.Name != "k8s_get_resources" || it.Result != "pod/a Running" ||
		it.IsError || it.Summary != "pods, default" || !strings.Contains(it.Args, `"namespace": "default"`) {
		t.Fatalf("item1 %+v", it)
	}
	if it := tu.Items[2]; it.Kind != "text" || it.Text != "Final answer ..." {
		t.Fatalf("item2 %+v", it)
	}
	b, _ := json.Marshal(tr)
	if strings.Count(string(b), "list pods") != 1 {
		t.Fatalf("user message repeated: %s", b)
	}
	if !strings.Contains(string(b), `"turns":[`) || !strings.Contains(string(b), `"running":false`) ||
		!strings.Contains(string(b), `"kind":"tool"`) || strings.Contains(string(b), `"is_error"`) {
		t.Fatalf("json: %s", b)
	}
}

func TestNormalise_ArtifactFallback(t *testing.T) {
	task := `{"status":{"state":"completed","timestamp":"` + doneTS + `"},
	 "history":[{"role":"user","messageId":"u","parts":[{"kind":"text","text":"hi"}]}],
	 "artifacts":[{"parts":[{"kind":"text","text":"Hello there"}]}]}`
	tr := mustNormalise(t, task)
	if len(tr.Turns) != 1 || len(tr.Turns[0].Items) != 1 {
		t.Fatalf("%+v", tr)
	}
	if it := tr.Turns[0].Items[0]; it.Kind != "text" || it.Text != "Hello there" {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_RunningLastTask(t *testing.T) {
	recent := now.Add(-time.Minute).Format(time.RFC3339Nano)
	tr := mustNormalise(t, docTask("completed", doneTS), docTask("working", recent))
	if !tr.Running {
		t.Fatal("want running")
	}
	for _, tu := range tr.Turns {
		for _, it := range tu.Items {
			if it.Kind == "notice" {
				t.Fatalf("unexpected notice %+v", it)
			}
		}
	}

	stale := now.Add(-31 * time.Minute).Format(time.RFC3339Nano)
	tr = mustNormalise(t, docTask("working", stale))
	if tr.Running {
		t.Fatal("want not running")
	}
	if it := lastItem(tr.Turns[0]); it.Kind != "notice" || it.Text != "This reply didn't finish." {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_StaleEarlierTask(t *testing.T) {
	recent := now.Add(-time.Minute).Format(time.RFC3339Nano)
	tr := mustNormalise(t, docTask("submitted", recent), docTask("completed", doneTS))
	if tr.Running {
		t.Fatal("want not running")
	}
	if it := lastItem(tr.Turns[0]); it.Kind != "notice" || it.Text != "This reply didn't finish." {
		t.Fatalf("%+v", it)
	}
	if it := lastItem(tr.Turns[1]); it.Kind == "notice" {
		t.Fatalf("completed turn got notice %+v", it)
	}
}

func TestNormalise_InputRequiredNothingParseable(t *testing.T) {
	tr := mustNormalise(t, docTask("input-required", doneTS))
	if it := lastItem(tr.Turns[0]); it.Kind != "notice" ||
		it.Text != "The agent is waiting on something the portal can't show. Open it in kagent's UI." || tr.Pending != nil {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_OrphanResult(t *testing.T) {
	task := `{"status":{"state":"completed","timestamp":"` + doneTS + `"},
	 "history":[{"role":"user","messageId":"u","parts":[{"kind":"text","text":"hi"}]},
	  {"role":"agent","parts":[{"kind":"data","metadata":{"kagent_type":"function_response"},
	    "data":{"id":"call_9","name":"helm_list","response":{"content":[{"type":"text","text":"boom"}],"isError":true}}}]},
	  {"role":"agent","parts":[{"kind":"text","text":"done"}]}]}`
	tr := mustNormalise(t, task)
	items := tr.Turns[0].Items
	if len(items) != 2 {
		t.Fatalf("%+v", items)
	}
	if it := items[0]; it.Kind != "tool" || it.ID != "call_9" || it.Name != "helm_list" || it.Result != "boom" || !it.IsError {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_ThoughtSkipped(t *testing.T) {
	task := `{"status":{"state":"completed","timestamp":"` + doneTS + `"},
	 "history":[{"role":"user","messageId":"u","parts":[{"kind":"text","text":"hi"}]},
	  {"role":"agent","parts":[{"kind":"text","text":"secret thinking","metadata":{"kagent_thought":true}},
	   {"kind":"text","text":"more","metadata":{"adk_thought":true}},
	   {"kind":"text","text":"visible","metadata":{"kagent_thought":false}}]}]}`
	tr := mustNormalise(t, task)
	items := tr.Turns[0].Items
	if len(items) != 1 || items[0].Text != "visible" {
		t.Fatalf("%+v", items)
	}
}

func TestNormalise_HugeResult(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	resp, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": big}}})
	task := `{"status":{"state":"completed","timestamp":"` + doneTS + `"},
	 "history":[{"role":"user","messageId":"u","parts":[{"kind":"text","text":"hi"}]},
	  {"role":"agent","parts":[{"kind":"data","metadata":{"kagent_type":"function_call"},"data":{"id":"c1","name":"t","args":{}}}]},
	  {"role":"agent","parts":[{"kind":"data","metadata":{"kagent_type":"function_response"},"data":{"id":"c1","name":"t","response":` + string(resp) + `}}]}]}`
	tr := mustNormalise(t, task)
	it := tr.Turns[0].Items[0]
	if len(it.Result) > 64<<10+64 || !strings.HasSuffix(it.Result, "\n… (truncated)") {
		t.Fatalf("result len %d", len(it.Result))
	}
}

func TestNormalise_BadJSON(t *testing.T) {
	if _, err := history.Normalise([]byte(`{"not":"array"}`), now, maxDur); err == nil {
		t.Fatal("want error")
	}
}

// askTask is a task paused on (or resumed from) an ask_user question, shaped
// as kagent stores it: while input-required, the confirmation is only in the
// status message; once answered, it is in the history, followed by the user's
// decision.
func askTask(answered bool) string {
	conf := `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
	 "data":{"name":"adk_request_confirmation","id":"adk-conf-1","args":{
	  "originalFunctionCall":{"name":"ask_user","id":"call_ask","args":{"questions":[
	   {"question":"Which env?","choices":["dev","prod"]},{"question":"Why?"}]}},
	  "toolConfirmation":{"confirmed":false}}}}`
	head := `{"id":"T1","contextId":"S1","kind":"task",`
	hist := `{"role":"user","messageId":"u1","parts":[{"kind":"text","text":"deploy it"}]},
	 {"role":"agent","messageId":"a1","parts":[{"kind":"data","metadata":{"kagent_type":"function_call"},
	   "data":{"id":"call_ask","name":"ask_user","args":{"questions":[]}}}]},
	 {"role":"agent","messageId":"a2","parts":[{"kind":"data","metadata":{"kagent_type":"function_response"},
	   "data":{"id":"call_ask","name":"ask_user","response":{"status":"pending"}}}]}`
	if !answered {
		return head + `"status":{"state":"input-required","timestamp":"` + doneTS + `",
		 "message":{"role":"agent","messageId":"c1","parts":[` + conf + `]}},"history":[` + hist + `]}`
	}
	return head + `"status":{"state":"completed","timestamp":"` + doneTS + `"},"history":[` + hist + `,
	 {"role":"agent","messageId":"c1","parts":[` + conf + `]},
	 {"role":"user","messageId":"d1","parts":[{"kind":"data","data":{"decision_type":"approve",
	   "ask_user_answers":[{"answer":["prod"]},{"answer":["because"]}]}},{"kind":"text","text":"Answered questions"}]},
	 {"role":"agent","messageId":"a3","parts":[{"kind":"data","metadata":{"kagent_type":"function_response"},
	   "data":{"id":"call_ask","name":"ask_user","response":{"result":"ok"}}}]},
	 {"role":"agent","messageId":"a4","parts":[{"kind":"text","text":"Deploying to prod."}]}]}`
}

func TestNormalise_PendingAsk(t *testing.T) {
	tr := mustNormalise(t, askTask(false))
	if tr.Running || tr.Pending == nil || len(tr.Pending.Items) != 1 {
		t.Fatalf("%+v", tr)
	}
	p := tr.Pending
	q := p.Items[0]
	if p.TaskID != "T1" || q.ConfID != "adk-conf-1" || len(q.Questions) != 2 || q.Questions[0].Choices[1] != "prod" {
		t.Fatalf("pending %+v", p)
	}
	tu := tr.Turns[0]
	if tu.User != "deploy it" {
		t.Fatalf("turn %+v", tu)
	}
	for _, it := range tu.Items {
		if it.Kind == "notice" || it.Kind == "ask" || it.Result != "" {
			t.Fatalf("unexpected item %+v", it)
		}
	}
	b, _ := json.Marshal(tr)
	if !strings.Contains(string(b), `"pending":{"task_id":"T1","items":[{"key":"call_ask","conf_id":"adk-conf-1","kind":"questions"`) {
		t.Fatalf("json %s", b)
	}
}

func TestNormalise_AnsweredAsk(t *testing.T) {
	tr := mustNormalise(t, askTask(true))
	if tr.Pending != nil {
		t.Fatalf("pending %+v", tr.Pending)
	}
	tu := tr.Turns[0]
	if tu.User != "deploy it" || len(tu.Items) != 3 {
		t.Fatalf("turn %+v", tu)
	}
	if it := tu.Items[0]; it.Kind != "tool" || it.Name != "ask_user" || it.Result != "ok" {
		t.Fatalf("item0 %+v", it)
	}
	it := tu.Items[1]
	if it.Kind != "ask" || len(it.Questions) != 2 || !reflect.DeepEqual(it.Answers, [][]string{{"prod"}, {"because"}}) {
		t.Fatalf("item1 %+v", it)
	}
	if it := tu.Items[2]; it.Kind != "text" || it.Text != "Deploying to prod." {
		t.Fatalf("item2 %+v", it)
	}
}

func TestNormalise_UnansweredEarlierStep(t *testing.T) {
	tr := mustNormalise(t, askTask(false), docTask("completed", doneTS))
	if tr.Pending != nil {
		t.Fatalf("pending %+v", tr.Pending)
	}
	if it := lastItem(tr.Turns[0]); it.Kind != "notice" || it.Text != "This request wasn't answered." {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_SkippedAsk(t *testing.T) {
	task := strings.Replace(askTask(true), `"decision_type":"approve",
	   "ask_user_answers":[{"answer":["prod"]},{"answer":["because"]}]`, `"decision_type":"reject","rejection_reason":"skipped"`, 1)
	it := mustNormalise(t, task).Turns[0].Items[1]
	if it.Kind != "ask" || !it.Skipped || it.Answers != nil {
		t.Fatalf("%+v", it)
	}
}

const approvalPart = `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_confirmation","id":"conf-del","args":{
 "originalFunctionCall":{"name":"delete_pod","id":"call_del","args":{"name":"web-1","namespace":"prod"}},
 "toolConfirmation":{"confirmed":false,"payload":null}}}}`

const askPart = `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_confirmation","id":"adk-conf-1","args":{
 "originalFunctionCall":{"name":"ask_user","id":"call_ask","args":{"questions":[
  {"question":"Which env?","choices":["dev","prod"]}]}},
 "toolConfirmation":{"confirmed":false}}}}`

const nestedPart = `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_confirmation","id":"conf-sub","args":{
 "originalFunctionCall":{"name":"ops__NS__k8s_agent","id":"call_outer","args":{}},
 "toolConfirmation":{"confirmed":false,"payload":{"subagent_name":"k8s_agent","hitl_parts":[
   {"originalFunctionCall":{"name":"a__NS__b","id":"in_1","args":{}}}]}}}}}`

// pausedTask is a task paused on the given confirmation parts.
func pausedTask(parts ...string) string {
	return `{"id":"t1","contextId":"s1","kind":"task","status":{"state":"input-required","timestamp":"` + doneTS + `",
	 "message":{"role":"agent","messageId":"c1","parts":[` + strings.Join(parts, ",") + `]}},
	 "history":[{"role":"user","messageId":"u1","parts":[{"kind":"text","text":"go"}]}]}`
}

// decidedTask has the confirmations twice (as Python records them), then the
// user's decision data part.
func decidedTask(decision string, parts ...string) string {
	conf := strings.Join(parts, ",")
	return `{"id":"t1","contextId":"s1","kind":"task","status":{"state":"completed","timestamp":"` + doneTS + `"},
	 "history":[{"role":"user","messageId":"u1","parts":[{"kind":"text","text":"go"}]},
	  {"role":"agent","messageId":"c1","parts":[` + conf + `]},
	  {"role":"agent","messageId":"c2","parts":[` + conf + `]},
	  {"role":"user","messageId":"d1","parts":[{"kind":"data","data":` + decision + `},{"kind":"text","text":"Decided"}]}]}`
}

func TestNormalise_PendingApproval(t *testing.T) {
	tr := mustNormalise(t, pausedTask(approvalPart))
	if tr.Pending == nil || tr.Pending.TaskID != "t1" || len(tr.Pending.Items) != 1 || tr.Pending.Items[0].Key != "call_del" {
		t.Fatalf("%+v", tr.Pending)
	}
	if n := len(tr.Turns[0].Items); n != 0 {
		t.Fatalf("items %+v", tr.Turns[0].Items)
	}
}

func TestNormalise_PendingMixed(t *testing.T) {
	tr := mustNormalise(t, pausedTask(askPart, approvalPart))
	if tr.Pending == nil || len(tr.Pending.Items) != 2 ||
		tr.Pending.Items[0].Key != "call_ask" || tr.Pending.Items[1].Key != "call_del" {
		t.Fatalf("%+v", tr.Pending)
	}
}

func TestNormalise_PendingUnsupported(t *testing.T) {
	tr := mustNormalise(t, pausedTask(nestedPart))
	if tr.Pending == nil || tr.Pending.Unsupported != "nested-subagent" {
		t.Fatalf("%+v", tr.Pending)
	}
}

func TestNormalise_PendingLargeArgs(t *testing.T) {
	big := strings.Repeat("x", 200<<10)
	part := strings.Replace(approvalPart, `"web-1"`, `"`+big+`"`, 1)
	tr := mustNormalise(t, pausedTask(part))
	if tr.Pending == nil || !strings.Contains(tr.Pending.Items[0].Args, big) {
		t.Fatal("args truncated")
	}
}

func TestNormalise_DecidedApproval(t *testing.T) {
	tr := mustNormalise(t, decidedTask(`{"decision_type":"batch","decisions":{"call_del":"reject"},"rejection_reasons":{"call_del":"prod"}}`, approvalPart))
	items := tr.Turns[0].Items
	if len(items) != 1 {
		t.Fatalf("items %+v", items)
	}
	it := items[0]
	if it.Kind != "approval" || it.Name != "delete_pod" || it.Approved || it.Reason != "prod" ||
		!strings.Contains(it.Args, `"namespace": "prod"`) {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_ApprovedByAnswers(t *testing.T) {
	tr := mustNormalise(t, decidedTask(`{"decision_type":"approve","ask_user_answers":[{"answer":["prod"]}]}`, askPart, approvalPart))
	items := tr.Turns[0].Items
	if len(items) != 2 {
		t.Fatalf("items %+v", items)
	}
	if it := items[0]; it.Kind != "ask" || it.Skipped || !reflect.DeepEqual(it.Answers, [][]string{{"prod"}}) {
		t.Fatalf("%+v", it)
	}
	if it := items[1]; it.Kind != "approval" || !it.Approved || it.Reason != "" {
		t.Fatalf("%+v", it)
	}
}

func TestNormalise_DecidedNoItemParts(t *testing.T) {
	cred := `{"kind":"data","metadata":{"kagent_type":"function_call","kagent_is_long_running":true},
"data":{"name":"adk_request_credential","id":"cred-1","args":{}}}`
	malformed := strings.Replace(approvalPart, `"id":"conf-del"`, `"id":5`, 1)
	for name, part := range map[string]string{"credential": cred, "malformed": malformed} {
		tr := mustNormalise(t, decidedTask(`{"decision_type":"approve"}`, part))
		for _, it := range tr.Turns[0].Items {
			if it.Kind == "approval" || it.Kind == "ask" {
				t.Fatalf("%s: %+v", name, it)
			}
		}
	}
}

func TestClassify(t *testing.T) {
	recentTS := "2026-11-20T11:50:00Z"
	oldTS := "2026-11-20T11:29:00Z" // 31 min before now
	paused := `{"id":"p","status":{"state":"input-required","timestamp":"2026-11-20T11:34:22Z","message":{"role":"agent","parts":[` + approvalPart + `]}},"history":[]}`
	bare := `{"id":"b","status":{"state":"input-required","timestamp":"2026-11-20T11:34:22Z"},"history":[]}`
	cases := []struct {
		name  string
		tasks string
		want  string
	}{
		{"working", docTask("working", recentTS), history.StateWorking},
		{"submitted", docTask("submitted", recentTS), history.StateWorking},
		{"stale working", docTask("working", oldTS), history.StateUnknown},
		{"paused", paused, history.StateInputRequired},
		{"unparseable pause", bare, history.StateInputRequired},
		{"completed", docTask("completed", doneTS), history.StateCompleted},
		{"failed", docTask("failed", doneTS), history.StateFailed},
		{"rejected", docTask("rejected", doneTS), history.StateFailed},
		{"canceled", docTask("canceled", doneTS), history.StateFailed},
		{"empty", ``, history.StateUnknown},
		{"bad json", `{`, history.StateUnknown},
		{"last counts", docTask("completed", doneTS) + "," + docTask("working", recentTS), history.StateWorking},
	}
	for _, c := range cases {
		in := "[" + c.tasks + "]"
		switch c.name {
		case "empty":
			in = "[]"
		case "bad json":
			in = "not json"
		}
		if got := history.Classify([]byte(in), now, maxDur); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
