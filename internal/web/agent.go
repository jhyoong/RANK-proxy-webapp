package web

import (
	"net/http"

	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
)

// agentOption is one entry of the cluster page's agent picker.
type agentOption struct {
	Label, Description string
	Href               string // the cluster page open on this agent
	Current            bool
}

// agentParam reads the agent a request is for from ?agent=ns/name. Absent
// means the configured default; ok is false for a repeated or invalid value.
// The agent is never stored: it lives only in the per-cluster URL, so no
// choice carries over to another cluster.
func (s *server) agentParam(r *http.Request) (agent config.AgentRef, ok bool) {
	vs, has := r.URL.Query()["agent"]
	if !has {
		return s.cfg.Kagent.Default(), true
	}
	if len(vs) != 1 {
		return config.AgentRef{}, false
	}
	return config.ParseAgentRef(vs[0])
}

// agentQuery is the query that selects agent: "" for the default, else
// "agent=ns/name". A valid AgentRef has only [a-z0-9.-] and the one '/',
// none of which needs escaping in a query, so the page may mark it as a
// template.URL and write it unescaped.
func (s *server) agentQuery(agent config.AgentRef) string {
	if agent == s.cfg.Kagent.Default() {
		return ""
	}
	return "agent=" + agent.String()
}

// pageQuery is the cluster page's query for conversation c of the agent
// selected by aq (see agentQuery).
func pageQuery(aq, c string) string {
	if aq == "" {
		return "?c=" + c
	}
	return "?" + aq + "&c=" + c
}

// withQuery appends a non-empty query to path.
func withQuery(path, q string) string {
	if q == "" {
		return path
	}
	return path + "?" + q
}

// agentOptions builds the picker for page from agents, marking current. An
// agent is labelled by its name, or namespace/name when another offered
// agent has the same name. It also returns current's label.
func agentOptions(page string, agents []clusters.Agent, current, def config.AgentRef) ([]agentOption, string) {
	names := map[string]int{}
	for _, a := range agents {
		names[a.Ref.Name]++
	}
	label := func(a config.AgentRef) string {
		if names[a.Name] > 1 {
			return a.String()
		}
		return a.Name
	}
	out := make([]agentOption, 0, len(agents))
	for _, a := range agents {
		href := page
		if a.Ref != def {
			href = withQuery(page, "agent="+a.Ref.String())
		}
		out = append(out, agentOption{Label: label(a.Ref), Description: a.Description, Href: href, Current: a.Ref == current})
	}
	return out, label(current)
}
