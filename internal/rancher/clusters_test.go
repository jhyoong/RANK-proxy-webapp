package rancher_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher"
	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher/ranchertest"
)

func listSetup(t *testing.T, f *ranchertest.Fake) (*rancher.Client, string) {
	t.Helper()
	c := newClient(t, f, 5*time.Second)
	tok, err := c.Login(context.Background(), "jdoe", "pw", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return c, tok.Bearer
}

func TestListClusters_Fields(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{
		{ID: "c-aaa11", DisplayName: "prod", State: "active", Conditions: []ranchertest.Condition{
			{Type: "Connected", Status: "True"}, {Type: "Ready", Status: "True"}, {Type: "Other", Status: "True"}}},
		{ID: "c-bbb22", DisplayName: "dev", State: "unavailable", Conditions: []ranchertest.Condition{
			{Type: "Connected", Status: "False", Reason: "Disconnected"}}},
	}
	c, bearer := listSetup(t, f)
	got, err := c.ListClusters(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d clusters", len(got))
	}
	a, b := got[0], got[1]
	if a.ID != "c-aaa11" || a.DisplayName != "prod" || a.State != "active" || !a.Connected {
		t.Fatalf("bad cluster a: %+v", a)
	}
	if len(a.Conditions) != 2 || a.Conditions[0] != (rancher.Condition{Type: "Connected", Status: "True"}) ||
		a.Conditions[1] != (rancher.Condition{Type: "Ready", Status: "True"}) {
		t.Fatalf("bad conditions a: %+v", a.Conditions)
	}
	if b.ID != "c-bbb22" || b.DisplayName != "dev" || b.State != "unavailable" || b.Connected {
		t.Fatalf("bad cluster b: %+v", b)
	}
	if len(b.Conditions) != 1 || b.Conditions[0] != (rancher.Condition{Type: "Connected", Status: "False", Reason: "Disconnected"}) {
		t.Fatalf("bad conditions b: %+v", b.Conditions)
	}
	// The fake only answers a bearer it issued, so success proves the header.
	if _, err := c.ListClusters(context.Background(), "bogus"); err == nil {
		t.Fatal("unknown bearer must fail")
	}
}

func TestListClusters_ConnectedFallback(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{
		{ID: "c-1", State: "active"},
		{ID: "c-2", State: "unavailable"},
	}
	c, bearer := listSetup(t, f)
	got, err := c.ListClusters(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Connected || got[1].Connected {
		t.Fatalf("fallback wrong: %+v", got)
	}
}

func TestListClusters_DisplayNameFallback(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-1", State: "active"}}
	c, bearer := listSetup(t, f)
	got, err := c.ListClusters(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].DisplayName != "c-1" {
		t.Fatalf("DisplayName = %q", got[0].DisplayName)
	}
}

func TestListClusters_Pagination(t *testing.T) {
	f := newFake()
	for _, id := range []string{"c-1", "c-2", "c-3", "c-4", "c-5"} {
		f.Clusters = append(f.Clusters, ranchertest.FakeCluster{ID: id, State: "active"})
	}
	f.PageSize = 2
	c, bearer := listSetup(t, f)
	got, err := c.ListClusters(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d clusters", len(got))
	}
	for i, id := range []string{"c-1", "c-2", "c-3", "c-4", "c-5"} {
		if got[i].ID != id {
			t.Fatalf("order wrong at %d: %+v", i, got)
		}
	}
	if f.ListCalls() != 3 {
		t.Fatalf("list calls = %d", f.ListCalls())
	}
}

func TestListClusters_PaginationTopLevelContinue(t *testing.T) {
	f := newFake()
	for _, id := range []string{"c-1", "c-2", "c-3", "c-4", "c-5"} {
		f.Clusters = append(f.Clusters, ranchertest.FakeCluster{ID: id, State: "active"})
	}
	f.PageSize = 2
	f.TopLevelContinue = true
	c, bearer := listSetup(t, f)
	got, err := c.ListClusters(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d clusters", len(got))
	}
	for i, id := range []string{"c-1", "c-2", "c-3", "c-4", "c-5"} {
		if got[i].ID != id {
			t.Fatalf("order wrong at %d: %+v", i, got)
		}
	}
}

func TestListClusters_PaginationCap(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-1", State: "active"}}
	f.LoopPages = true
	c, bearer := listSetup(t, f)
	_, err := c.ListClusters(context.Background(), bearer)
	if err == nil || !strings.Contains(err.Error(), "50 pages") {
		t.Fatalf("want 50 pages error, got %v", err)
	}
	if f.ListCalls() != 50 {
		t.Fatalf("list calls = %d, want 50", f.ListCalls())
	}
}

func TestListClusters_Unauthorized(t *testing.T) {
	f := newFake()
	f.ListStatus = 401
	c, bearer := listSetup(t, f)
	_, err := c.ListClusters(context.Background(), bearer)
	var se *rancher.StatusError
	if !errors.As(err, &se) || se.Code != 401 {
		t.Fatalf("want StatusError 401, got %v", err)
	}
}

func TestListClusters_BadJSON(t *testing.T) {
	f := newFake()
	f.ListStatus = 200
	f.ListBody = "<html>not json</html>"
	c, bearer := listSetup(t, f)
	_, err := c.ListClusters(context.Background(), bearer)
	if !errors.Is(err, rancher.ErrBadResponse) {
		t.Fatalf("want ErrBadResponse, got %v", err)
	}
	if errors.Is(err, rancher.ErrBodyTooLarge) {
		t.Fatalf("short body must not be reported as too large: %v", err)
	}
}

// The live-test runbook tells a cut reply apart from the size limit by this text.
func TestListClusters_TruncatedBodyMessage(t *testing.T) {
	f := newFake()
	f.ListStatus = 200
	f.ListBody = `{"data":[{"id":"c-1"`
	c, bearer := listSetup(t, f)
	_, err := c.ListClusters(context.Background(), bearer)
	if err == nil || errors.Is(err, rancher.ErrBodyTooLarge) || !strings.Contains(err.Error(), "decode /v1/management.cattle.io.clusters: unexpected end of JSON input") {
		t.Fatalf("got %v", err)
	}
}

func TestListClusters_LargePage(t *testing.T) {
	f := newFake()
	long := strings.Repeat("x", 1024)
	f.IgnoreLimit = true
	for i := range 1500 { // ~1.6 MiB in one page
		f.Clusters = append(f.Clusters, ranchertest.FakeCluster{ID: fmt.Sprintf("c-%04d", i), DisplayName: long, State: "active"})
	}
	c, bearer := listSetup(t, f)
	got, err := c.ListClusters(context.Background(), bearer)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1500 {
		t.Fatalf("got %d clusters", len(got))
	}
}

func TestListClusters_BodyTooLarge(t *testing.T) {
	rancher.SetMaxListBody(t, 4096)
	f := newFake()
	f.IgnoreLimit = true
	long := strings.Repeat("x", 1024)
	for i := range 20 {
		f.Clusters = append(f.Clusters, ranchertest.FakeCluster{ID: fmt.Sprintf("c-%d", i), DisplayName: long, State: "active"})
	}
	c, bearer := listSetup(t, f)
	_, err := c.ListClusters(context.Background(), bearer)
	if !errors.Is(err, rancher.ErrBodyTooLarge) || !errors.Is(err, rancher.ErrBadResponse) {
		t.Fatalf("got %v", err)
	}
	var be *rancher.BadResponseError
	if !errors.As(err, &be) || be.Code != 200 {
		t.Fatalf("code: %v", err)
	}
	if want := "response from /v1/management.cattle.io.clusters exceeds 4096 bytes"; !strings.Contains(err.Error(), want) {
		t.Fatalf("msg %q", err)
	}
}

func TestDo_BodyLimitBoundary(t *testing.T) {
	body := `{"data":[{"id":"c-1"}]}` + strings.Repeat(" ", 100)
	for _, tc := range []struct {
		limit  int64
		tooBig bool
	}{{int64(len(body)), false}, {int64(len(body)) - 1, true}} {
		rancher.SetMaxListBody(t, tc.limit)
		f := newFake()
		f.ListStatus = 200
		f.ListBody = body
		c, bearer := listSetup(t, f)
		got, err := c.ListClusters(context.Background(), bearer)
		if tc.tooBig {
			if !errors.Is(err, rancher.ErrBodyTooLarge) {
				t.Fatalf("limit %d: want ErrBodyTooLarge, got %v", tc.limit, err)
			}
			continue
		}
		if err != nil || len(got) != 1 {
			t.Fatalf("limit %d: got %v, %v", tc.limit, got, err)
		}
	}
}

var kagentAttrs = rancher.AccessAttrs{
	Namespace: "kagent", Verb: "create", Resource: "services",
	Subresource: "proxy", Name: "http:kagent-controller:8083",
}

func accessSetup(t *testing.T, f *ranchertest.Fake) (*rancher.Client, string) {
	t.Helper()
	if f.Clusters == nil {
		f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active"}}
	}
	return listSetup(t, f)
}

func TestCanI_Allowed(t *testing.T) {
	f := newFake()
	c, bearer := accessSetup(t, f)
	allowed, _, err := c.CanI(context.Background(), bearer, "c-abc12", kagentAttrs)
	if err != nil || !allowed {
		t.Fatalf("allowed=%v err=%v", allowed, err)
	}
	ra := f.LastSSAR()["spec"].(map[string]any)["resourceAttributes"].(map[string]any)
	want := map[string]any{
		"namespace": "kagent", "verb": "create", "resource": "services",
		"subresource": "proxy", "name": "http:kagent-controller:8083",
	}
	if len(ra) != len(want) {
		t.Fatalf("resourceAttributes = %v", ra)
	}
	for k, v := range want {
		if ra[k] != v {
			t.Fatalf("resourceAttributes[%s] = %v, want %v", k, ra[k], v)
		}
	}
	if b := f.LastSSAR(); b["apiVersion"] != "authorization.k8s.io/v1" || b["kind"] != "SelfSubjectAccessReview" {
		t.Fatalf("bad body: %v", b)
	}
	// The fake only answers a bearer it issued, so success proves the header.
	_, _, err = c.CanI(context.Background(), "bogus", "c-abc12", kagentAttrs)
	var se *rancher.StatusError
	if !errors.As(err, &se) || se.Code != 401 {
		t.Fatalf("bogus bearer: err = %v", err)
	}
}

func TestCanI_Denied(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", Deny: map[string]bool{"jdoe": true}}}
	c, bearer := accessSetup(t, f)
	allowed, reason, err := c.CanI(context.Background(), bearer, "c-abc12", kagentAttrs)
	if err != nil || allowed {
		t.Fatalf("allowed=%v err=%v", allowed, err)
	}
	if reason == "" {
		t.Fatal("expected a reason from the fake")
	}
}

func TestCanI_UnknownCluster(t *testing.T) {
	f := newFake()
	c, bearer := accessSetup(t, f)
	_, _, err := c.CanI(context.Background(), bearer, "c-nope", kagentAttrs)
	var se *rancher.StatusError
	if !errors.As(err, &se) || se.Code != 404 {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentCard_OK(t *testing.T) {
	f := newFake()
	c, bearer := accessSetup(t, f)
	card, err := c.AgentCard(context.Background(), bearer, "c-abc12", "kagent", "http:kagent-controller:8083", "kagent", "test-agent")
	if err != nil {
		t.Fatal(err)
	}
	if card.Name != "test-agent" || card.Description == "" || card.Version == "" || !card.Streaming {
		t.Fatalf("card = %+v", card)
	}
	want := "/k8s/clusters/c-abc12/api/v1/namespaces/kagent/services/http:kagent-controller:8083/proxy/api/a2a/kagent/test-agent/.well-known/agent-card.json"
	if got := f.LastCardPath(); got != want {
		t.Fatalf("path = %q\nwant   %q", got, want)
	}
	if _, err := c.AgentCard(context.Background(), "bogus", "c-abc12", "kagent", "http:kagent-controller:8083", "kagent", "test-agent"); err == nil {
		t.Fatal("unknown bearer must fail")
	}
}

func TestAgentCard_Status(t *testing.T) {
	for _, code := range []int{401, 403, 404, 502, 503} {
		f := newFake()
		f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", CardStatus: code}}
		c, bearer := accessSetup(t, f)
		_, err := c.AgentCard(context.Background(), bearer, "c-abc12", "kagent", "svc", "kagent", "a")
		var se *rancher.StatusError
		if !errors.As(err, &se) || se.Code != code {
			t.Fatalf("code %d: err = %v", code, err)
		}
	}
}

func TestAgentCard_BadJSON(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", CardBody: "<html>"}}
	c, bearer := accessSetup(t, f)
	_, err := c.AgentCard(context.Background(), bearer, "c-abc12", "kagent", "svc", "kagent", "a")
	if !errors.Is(err, rancher.ErrBadResponse) {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentCard_OverOneMiB(t *testing.T) {
	f := newFake()
	card := `{"name":"a","capabilities":{"streaming":true}}`
	card += strings.Repeat(" ", 1<<20+1-len(card))
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", CardBody: card}}
	c, bearer := accessSetup(t, f)
	_, err := c.AgentCard(context.Background(), bearer, "c-abc12", "kagent", "svc", "kagent", "a")
	if !errors.Is(err, rancher.ErrBodyTooLarge) {
		t.Fatalf("want ErrBodyTooLarge, got %v", err)
	}
}

func TestAgentCard_Hang(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", CardDelay: 2 * time.Second}}
	c := newClient(t, f, 100*time.Millisecond)
	tok, err := c.Login(context.Background(), "jdoe", "pw", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := c.AgentCard(context.Background(), tok.Bearer, "c-abc12", "kagent", "svc", "kagent", "a"); err == nil {
		t.Fatal("expected timeout")
	}
	if time.Since(start) > time.Second {
		t.Fatal("timeout not honoured")
	}
}

func TestAgentCard_ClusterIDEscaped(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-a/b", State: "active"}}
	c, bearer := accessSetup(t, f)
	if _, err := c.AgentCard(context.Background(), bearer, "c-a/b", "kagent", "svc", "kagent", "a"); err != nil {
		t.Fatal(err)
	}
	if got := f.LastCardPath(); !strings.HasPrefix(got, "/k8s/clusters/c-a%2Fb/") {
		t.Fatalf("path = %q", got)
	}
}

func TestListAgents_OK(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", Agents: []ranchertest.FakeAgent{
		{Namespace: "kagent", Name: "k8s-agent", Description: "Kubernetes expert"},
		{Namespace: "team-a", Name: "db-agent", Description: "Databases", NotReady: true},
	}}}
	c, bearer := accessSetup(t, f)
	got, err := c.ListAgents(context.Background(), bearer, "c-abc12", "kagent", "http:kagent-controller:8083")
	if err != nil {
		t.Fatal(err)
	}
	want := []rancher.AgentInfo{
		{Namespace: "kagent", Name: "k8s-agent", Description: "Kubernetes expert", Ready: true},
		{Namespace: "team-a", Name: "db-agent", Description: "Databases", Ready: false},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("agents = %+v\nwant %+v", got, want)
	}
	if f.AgentsCalls() != 1 {
		t.Fatalf("agents calls = %d", f.AgentsCalls())
	}
}

// TestListAgents_KagentShape decodes a response in the shape kagent's
// handler writes (go/api/httpapi/types.go AgentResponse), including fields
// the portal ignores, an unaccepted agent and an entry with no metadata.
func TestListAgents_KagentShape(t *testing.T) {
	body := `{"error":false,"message":"Successfully listed agents","data":[
	 {"id":"kagent__NS__k8s_agent","agent":{"apiVersion":"kagent.dev/v1alpha2","kind":"Agent",
	   "metadata":{"name":"k8s-agent","namespace":"kagent","uid":"u1","creationTimestamp":"2026-10-01T00:00:00Z"},
	   "spec":{"type":"Declarative","description":"Kubernetes expert agent","declarative":{"modelConfig":"default-model-config"}},
	   "status":{"conditions":[{"type":"Accepted","status":"True"},{"type":"Ready","status":"True","reason":"DeploymentReady"}]}},
	  "modelProvider":"OpenAI","model":"gpt-4.1-mini","modelConfigRef":"kagent/default-model-config",
	  "memoryRefs":null,"tools":[{"type":"McpServer"}],"deploymentReady":true,"accepted":true},
	 {"id":"team__NS__x","agent":{"metadata":{"name":"x","namespace":"team"},"spec":{}},"deploymentReady":true,"accepted":false},
	 {"id":"broken","agent":{},"deploymentReady":true,"accepted":true}]}`
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", AgentsBody: body}}
	c, bearer := accessSetup(t, f)
	got, err := c.ListAgents(context.Background(), bearer, "c-abc12", "kagent", "svc")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (rancher.AgentInfo{Namespace: "kagent", Name: "k8s-agent", Description: "Kubernetes expert agent", Ready: true}) ||
		got[1] != (rancher.AgentInfo{Namespace: "team", Name: "x"}) {
		t.Fatalf("agents = %+v", got)
	}
}

func TestListAgents_Errors(t *testing.T) {
	for _, code := range []int{401, 403, 404, 503} {
		f := newFake()
		f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", AgentsStatus: code}}
		c, bearer := accessSetup(t, f)
		_, err := c.ListAgents(context.Background(), bearer, "c-abc12", "kagent", "svc")
		var se *rancher.StatusError
		if !errors.As(err, &se) || se.Code != code {
			t.Fatalf("code %d: err = %v", code, err)
		}
	}
	for _, body := range []string{"<html>", `{"error":true,"message":"boom"}`} {
		f := newFake()
		f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", AgentsBody: body}}
		c, bearer := accessSetup(t, f)
		if _, err := c.ListAgents(context.Background(), bearer, "c-abc12", "kagent", "svc"); !errors.Is(err, rancher.ErrBadResponse) {
			t.Fatalf("body %q: err = %v", body, err)
		}
	}
}

func TestAgentCard_UnknownAgent(t *testing.T) {
	f := newFake()
	f.Clusters = []ranchertest.FakeCluster{{ID: "c-abc12", State: "active", Agents: []ranchertest.FakeAgent{{Namespace: "kagent", Name: "a"}}}}
	c, bearer := accessSetup(t, f)
	if _, err := c.AgentCard(context.Background(), bearer, "c-abc12", "kagent", "svc", "kagent", "a"); err != nil {
		t.Fatal(err)
	}
	_, err := c.AgentCard(context.Background(), bearer, "c-abc12", "kagent", "svc", "team", "b")
	var se *rancher.StatusError
	if !errors.As(err, &se) || se.Code != 404 || !strings.HasPrefix(se.Body, "Agent team/b not found") {
		t.Fatalf("err = %v body %q", err, se.Body)
	}
}
