package clusters_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/auth"
	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher"
	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher/ranchertest"
)

func agentsSetup(t *testing.T, k config.KagentConfig, c ranchertest.FakeCluster) (env, clusters.Row) {
	t.Helper()
	f := newFakes([]ranchertest.FakeCluster{c})[0]
	site := config.Site{Name: "site-1"}
	site.URL, site.CAFile = ranchertest.NewTLS(t, f)
	cli, err := rancher.NewClient(site, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	res := auth.New([]*rancher.Client{cli}, time.Hour, log).Login(context.Background(), "jdoe", "pw")
	row := clusters.Row{Site: "site-1", Cluster: rancher.Cluster{ID: c.ID, Connected: true}}
	return env{clusters.New([]*rancher.Client{cli}, k, false, log), res.Sites, logs}, row
}

func refs(l clusters.AgentList) []string {
	var out []string
	for _, a := range l.Agents {
		out = append(out, a.Ref.String())
	}
	return out
}

func ref(s string) config.AgentRef {
	a, ok := config.ParseAgentRef(s)
	if !ok {
		panic(s)
	}
	return a
}

func TestAgents_Live(t *testing.T) {
	c := cl("c-1", "one")
	c.Agents = []ranchertest.FakeAgent{
		{Namespace: "team-b", Name: "zeta"},
		{Namespace: "kagent", Name: "test-agent", Description: "Default"},
		{Namespace: "team-a", Name: "db-agent", Description: "Databases"},
		{Namespace: "team-a", Name: "broken", NotReady: true},
	}
	k := kagentCfg
	k.Agents = []config.AgentRef{ref("cfg/unused")}
	e, row := agentsSetup(t, k, c)
	l := e.svc.Agents(context.Background(), e.sites, row, k.Default())
	if l.Source != clusters.AgentSourceLive || !eq(refs(l), []string{"kagent/test-agent", "team-a/db-agent", "team-b/zeta"}) {
		t.Fatalf("list = %v %s", refs(l), l.Source)
	}
	if l.Agents[0].Description != "Default" || l.Agents[1].Description != "Databases" {
		t.Fatalf("descriptions: %+v", l.Agents)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, `"event":"agent_list"`) || !strings.Contains(logs, `"source":"live"`) ||
		!strings.Contains(logs, `"listed":4`) || !strings.Contains(logs, `"ready":3`) || !strings.Contains(logs, `"offered":3`) {
		t.Fatalf("log: %s", logs)
	}
}

// The default and the current agent are offered even when kagent doesn't
// list them as ready.
func TestAgents_DefaultAndCurrentAlwaysOffered(t *testing.T) {
	c := cl("c-1", "one")
	c.Agents = []ranchertest.FakeAgent{{Namespace: "team-a", Name: "db-agent"}, {Namespace: "team-a", Name: "slow", NotReady: true}}
	e, row := agentsSetup(t, kagentCfg, c)
	l := e.svc.Agents(context.Background(), e.sites, row, ref("team-a/slow"))
	if !eq(refs(l), []string{"kagent/test-agent", "team-a/db-agent", "team-a/slow"}) {
		t.Fatalf("list = %v", refs(l))
	}
}

func TestAgents_Fallback(t *testing.T) {
	c := cl("c-1", "one")
	c.AgentsStatus = 403
	k := kagentCfg
	k.Agents = []config.AgentRef{ref("team-b/x"), ref("kagent/test-agent"), ref("team-a/y")}
	e, row := agentsSetup(t, k, c)
	l := e.svc.Agents(context.Background(), e.sites, row, k.Default())
	if l.Source != clusters.AgentSourceFallback || !eq(refs(l), []string{"kagent/test-agent", "team-a/y", "team-b/x"}) {
		t.Fatalf("list = %v %s", refs(l), l.Source)
	}
	if logs := e.logs.String(); !strings.Contains(logs, `"source":"fallback"`) || !strings.Contains(logs, `"http_code":403`) {
		t.Fatalf("log: %s", logs)
	}
}

// The fallback is only for a failed list: an empty live list isn't one.
func TestAgents_EmptyLiveListIsNotFallback(t *testing.T) {
	k := kagentCfg
	k.Agents = []config.AgentRef{ref("team-b/x")}
	e, row := agentsSetup(t, k, cl("c-1", "one"))
	l := e.svc.Agents(context.Background(), e.sites, row, k.Default())
	if l.Source != clusters.AgentSourceLive || !eq(refs(l), []string{"kagent/test-agent"}) {
		t.Fatalf("list = %v %s", refs(l), l.Source)
	}
}

func TestAgents_NoFallback(t *testing.T) {
	c := cl("c-1", "one")
	c.AgentsBody = "<html>"
	e, row := agentsSetup(t, kagentCfg, c)
	l := e.svc.Agents(context.Background(), e.sites, row, ref("team-a/y"))
	if l.Source != clusters.AgentSourceNone || !eq(refs(l), []string{"kagent/test-agent", "team-a/y"}) {
		t.Fatalf("list = %v %s", refs(l), l.Source)
	}
}

func TestAgents_NotLoggedIn(t *testing.T) {
	e, row := agentsSetup(t, kagentCfg, cl("c-1", "one"))
	l := e.svc.Agents(context.Background(), nil, row, kagentCfg.Default())
	if l.Source != clusters.AgentSourceNone || !eq(refs(l), []string{"kagent/test-agent"}) {
		t.Fatalf("list = %v %s", refs(l), l.Source)
	}
}
