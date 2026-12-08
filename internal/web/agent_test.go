package web

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/history"
)

var teamAgent = config.AgentRef{Namespace: "team-a", Name: "db-agent"}

const clusterPage = "/clusters/site-1/c-abc12"

func threeAgents() clusters.AgentList {
	return clusters.AgentList{Source: clusters.AgentSourceLive, Agents: []clusters.Agent{
		{Ref: testDefaultAgent, Description: "General Kubernetes help"},
		{Ref: teamAgent, Description: "Team A's databases"},
		{Ref: config.AgentRef{Namespace: "team-b", Name: "db-agent"}},
		{Ref: config.AgentRef{Namespace: "team-b", Name: "helm"}},
	}}
}

func TestCluster_AgentPicker(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.cl.agents = threeAgents()
	hs.hist.convs = []history.Conversation{{ID: convA, Title: "Slow queries"}}
	c := hs.login(t)

	rr := hs.do("GET", clusterPage+"?agent=team-a/db-agent&c="+convA, nil, c)
	body := rr.Body.String()
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	if hs.cl.checkAgent != teamAgent || hs.cl.agentsCalls != 1 || !slices.Equal(hs.hist.agents, []string{"team-a/db-agent"}) {
		t.Fatalf("check agent %v, agents calls %d, history agents %v", hs.cl.checkAgent, hs.cl.agentsCalls, hs.hist.agents)
	}
	for _, want := range []string{
		`<details class="agent-picker">`,
		// Two agents are named db-agent, so both show their namespace.
		`<span class="agent-name">team-a/db-agent</span>`,
		`<a href="/clusters/site-1/c-abc12"><span class="agent-opt-name">default-agent</span><span class="agent-opt-desc">General Kubernetes help</span></a>`,
		`<a href="/clusters/site-1/c-abc12?agent=team-a/db-agent" aria-current="page"><span class="agent-opt-name">team-a/db-agent</span><span class="agent-opt-desc">Team A&#39;s databases</span></a>`,
		`<a href="/clusters/site-1/c-abc12?agent=team-b/db-agent"><span class="agent-opt-name">team-b/db-agent</span></a>`,
		`<span class="agent-opt-name">helm</span>`,
		`data-agent-query="agent=team-a/db-agent"`,
		`data-transcript-url="/clusters/site-1/c-abc12/conversations/` + convA + `?agent=team-a/db-agent"`,
		`<a href="?agent=team-a/db-agent&c=` + convA + `"`,
		`class="btn btn-new" href="/clusters/site-1/c-abc12?agent=team-a/db-agent"`,
		`placeholder="Ask team-a/db-agent about prod-east"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
}

func TestCluster_DefaultAgentPage(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.cl.agents = threeAgents()
	c := hs.login(t)
	for _, path := range []string{clusterPage, clusterPage + "?agent=kagent/default-agent"} {
		body := hs.do("GET", path, nil, c).Body.String()
		if hs.cl.checkAgent != testDefaultAgent {
			t.Fatalf("%s: check agent %v", path, hs.cl.checkAgent)
		}
		for _, want := range []string{`data-agent-query=""`, `<span class="agent-name">default-agent</span>`,
			`<a href="/clusters/site-1/c-abc12" aria-current="page">`, `placeholder="Ask kagent about prod-east"`,
			`class="btn btn-new" href="/clusters/site-1/c-abc12"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: body missing %q", path, want)
			}
		}
	}
}

// With only one agent on offer, the header shows its name, not a menu.
func TestCluster_SingleAgent(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	c := hs.login(t)
	body := hs.do("GET", clusterPage, nil, c).Body.String()
	if strings.Contains(body, "<details class=\"agent-picker\"") ||
		!strings.Contains(body, `<span class="agent-picker agent-single"><span class="agent-key">Agent</span><span class="agent-name">default-agent</span></span>`) {
		t.Fatalf("single agent header wrong: %s", body)
	}
}

func TestCluster_BadAgentParam(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	c := hs.login(t)
	for _, q := range []string{"agent=", "agent=nope", "agent=a/B", "agent=a/b/c", "agent=a%2Fb%3Fx", "agent=a/b&agent=c/d",
		"agent=../x", "agent=team-a/db-agent&c=" + convA + "&c=" + convB} {
		rr := hs.do("GET", clusterPage+"?"+q, nil, c)
		want := clusterPage
		if strings.HasPrefix(q, "agent=team-a/") {
			want += "?agent=team-a/db-agent" // a bad ?c= keeps a good agent
		}
		if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != want {
			t.Errorf("%s: status %d location %q, want %q", q, rr.Code, rr.Header().Get("Location"), want)
		}
	}
	if hs.cl.checkCalls != 0 {
		t.Fatalf("check ran %d times", hs.cl.checkCalls)
	}
}

// A conversation opens only under the agent it belongs to: a ?c= the
// chosen agent doesn't list starts a new conversation with that agent.
func TestCluster_ConversationOfOtherAgent(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.hist.convs = []history.Conversation{{ID: convA, Title: "mine"}}
	c := hs.login(t)
	rr := hs.do("GET", clusterPage+"?agent=team-a/db-agent&c="+convB, nil, c)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != clusterPage+"?agent=team-a/db-agent" {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
	// When the list can't be read, the conversation still opens (as before).
	hs.hist.listErr = errors.New("boom")
	if rr := hs.do("GET", clusterPage+"?c="+convB, nil, c); rr.Code != 200 || !strings.Contains(rr.Body.String(), `data-context-id="`+convB+`"`) {
		t.Fatalf("status %d", rr.Code)
	}
}

// kagent answers the session list with 404 when its database is down: the
// open conversation stays open (no redirect to a new one) and no history
// error is shown, as for an agent kagent has no sessions for.
func TestCluster_ConversationKeptWhenNotListed(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.hist.convs = []history.Conversation{}
	hs.hist.listErr = history.ErrNotListed
	c := hs.login(t)
	rr := hs.do("GET", clusterPage+"?agent=team-a/db-agent&c="+convB, nil, c)
	body := rr.Body.String()
	if rr.Code != 200 || !strings.Contains(body, `data-context-id="`+convB+`"`) {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
	if strings.Contains(body, "Couldn't load conversation history") || strings.Contains(body, "isn't available for your account") {
		t.Fatal("history error shown for kagent's 404")
	}
}

func TestCluster_AgentNotFound(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeAgentNotFound, Message: "This agent isn't available on this cluster"}
	c := hs.login(t)
	body := hs.do("GET", clusterPage+"?agent=team-a/db-agent", nil, c).Body.String()
	for _, want := range []string{"<h1>The agent db-agent isn't available on this cluster</h1>",
		`<a class="btn btn-primary" href="/clusters/site-1/c-abc12">Use the default agent</a>`,
		"Reference: agent-not-found · prod-east · team-a/db-agent"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, "kagent isn't available on this cluster") || hs.cl.agentsCalls != 0 || hs.hist.callCount() != 0 {
		t.Fatal("agent-not-found page wrong")
	}
}

func TestChat_Agent(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	csrf := hs.csrfOf(t, c)
	for _, tc := range []struct {
		query string
		code  int
		agent config.AgentRef
	}{
		{"", 200, testDefaultAgent},
		{"?agent=team-a/db-agent", 200, teamAgent},
		{"?agent=team-a", 400, config.AgentRef{}},
		{"?agent=team-a/DB", 400, config.AgentRef{}},
		{"?agent=a/b&agent=c/d", 400, config.AgentRef{}},
	} {
		n := hs.ch.count()
		rr := hs.postChat(chatPath+tc.query, chatBody("hi", testCtxID), "application/json", csrf, c)
		if rr.Code != tc.code {
			t.Fatalf("%q: status %d", tc.query, rr.Code)
		}
		if tc.code != 200 {
			if hs.ch.count() != n {
				t.Fatalf("%q: chat called", tc.query)
			}
			continue
		}
		if got := hs.ch.calls[n].agent; got != tc.agent {
			t.Fatalf("%q: agent %v", tc.query, got)
		}
	}
}

func TestChat_DecideUsesAgent(t *testing.T) {
	hs := newHarness(t, true)
	hs.hist.paused = testPause()
	c := hs.login(t)
	rr := hs.postChat(chatPath+"?agent=team-a/db-agent", decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 200 || hs.ch.count() != 1 || hs.ch.calls[0].agent != teamAgent {
		t.Fatalf("status %d calls %d", rr.Code, hs.ch.count())
	}
	if !slices.Equal(hs.hist.agents, []string{"team-a/db-agent"}) {
		t.Fatalf("history agents %v", hs.hist.agents)
	}
}

func TestTranscript_Agent(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	path := "/clusters/site-1/c-abc12/conversations/" + convA
	if rr := hs.do("GET", path+"?agent=team-a/db-agent", nil, c); rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	if rr := hs.do("GET", path, nil, c); rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	if !slices.Equal(hs.hist.agents, []string{"team-a/db-agent", "kagent/default-agent"}) {
		t.Fatalf("history agents %v", hs.hist.agents)
	}
	if rr := hs.do("GET", path+"?agent=bad", nil, c); rr.Code != 404 || len(hs.hist.agents) != 2 {
		t.Fatalf("bad agent: status %d", rr.Code)
	}
}
