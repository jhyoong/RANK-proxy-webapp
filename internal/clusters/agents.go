package clusters

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/auth"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher"
)

// Where an AgentList came from.
const (
	AgentSourceLive     = "live"     // kagent's agent list
	AgentSourceFallback = "fallback" // kagent.agents in the config
	AgentSourceNone     = "none"     // neither: only the default and current agents
)

// Agent is one agent the picker offers.
type Agent struct {
	Ref         config.AgentRef
	Description string
}

// AgentList is the agents offered on one cluster: the default first, then
// the rest by namespace/name. It always holds the default and the current
// agent.
type AgentList struct {
	Agents []Agent
	Source string
}

// Agents lists the agents to offer on row's cluster, as the user. It asks
// kagent first and offers its ready agents; if that fails for any reason,
// it offers kagent.agents from the config instead. current (the agent the
// page is open on) is always included. Each call logs one event=agent_list
// line. Never cached: each cluster page load asks again.
func (s *Service) Agents(ctx context.Context, sites []auth.SiteResult, row Row, current config.AgentRef) AgentList {
	start := time.Now()
	live, err := s.listAgents(ctx, sites, row)
	args := []any{"event", "agent_list", "site", row.Site, "cluster", row.ID, "ms", time.Since(start).Milliseconds()}
	var out AgentList
	if err == nil {
		ready := 0
		var as []Agent
		for _, a := range live {
			if a.Ready {
				ready++
				as = append(as, Agent{Ref: config.AgentRef{Namespace: a.Namespace, Name: a.Name}, Description: a.Description})
			}
		}
		out = s.agentList(as, current, AgentSourceLive)
		args = append(args, "source", out.Source, "listed", len(live), "ready", ready)
	} else {
		var as []Agent
		for _, r := range s.kagent.Agents {
			as = append(as, Agent{Ref: r})
		}
		src := AgentSourceNone
		if len(as) > 0 {
			src = AgentSourceFallback
		}
		out = s.agentList(as, current, src)
		var se *rancher.StatusError
		if errors.As(err, &se) {
			args = append(args, "http_code", se.Code)
		}
		args = append(args, "source", out.Source, "error", auth.ShortErr(err))
	}
	args = append(args, "offered", len(out.Agents))
	if err != nil {
		s.log.Warn("agent list", args...)
	} else {
		s.log.Info("agent list", args...)
	}
	return out
}

func (s *Service) listAgents(ctx context.Context, sites []auth.SiteResult, row Row) ([]rancher.AgentInfo, error) {
	c := s.clients[row.Site]
	for _, sr := range sites {
		if sr.Site == row.Site && sr.Status == auth.StatusOK && c != nil {
			return c.ListAgents(ctx, sr.Token.Bearer, row.ID, s.kagent.Namespace, s.kagent.Service)
		}
	}
	return nil, fmt.Errorf("site %s: not logged in", row.Site)
}

// agentList merges as with the default and current agents, drops entries
// that aren't valid names or repeat, and sorts.
func (s *Service) agentList(as []Agent, current config.AgentRef, source string) AgentList {
	def := s.kagent.Default()
	seen := map[config.AgentRef]bool{def: true}
	var rest []Agent
	defDesc := ""
	for _, a := range as {
		if a.Ref == def {
			defDesc = a.Description
		}
		if seen[a.Ref] || !a.Ref.Valid() {
			continue
		}
		seen[a.Ref] = true
		rest = append(rest, a)
	}
	if !seen[current] {
		rest = append(rest, Agent{Ref: current})
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Ref.String() < rest[j].Ref.String() })
	return AgentList{Agents: append([]Agent{{Ref: def, Description: defDesc}}, rest...), Source: source}
}
