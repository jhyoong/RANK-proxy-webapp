// Package history reads past kagent conversations of an agent through
// Rancher, as the user, and turns them into transcripts. It sends kagent no
// user_id, so every user with access to the agent sees the same history.
package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/a2a"
	"github.com/jhyoong/RANK-proxy-webapp/internal/auth"
	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher"
)

var (
	ErrNotFound  = errors.New("history: not found")
	ErrExpired   = errors.New("history: expired")
	ErrForbidden = errors.New("history: forbidden")

	// ErrNotListed means kagent answered the session list with 404. It does
	// for an agent its database doesn't have, and also when its database is
	// unreachable, so the empty list says nothing about which conversations
	// exist. List returns it with an empty, non-nil list.
	ErrNotListed = errors.New("history: kagent did not list the agent's sessions")

	// ErrNotPaused means the task isn't the conversation's last, or isn't
	// waiting for a decision.
	ErrNotPaused = errors.New("history: task is not waiting for a decision")
)

const (
	maxConversations = 50
	maxListBody      = 4 << 20
	maxTasksBody     = 16 << 20
	maxLogBody       = 300
)

// Conversation is one kagent session. Updated is zero if kagent's timestamp
// could not be parsed.
type Conversation struct {
	ID, Title string
	Updated   time.Time
}

// Service reads conversations from kagent on each cluster.
type Service struct {
	clients     map[string]*rancher.Client
	kagent      config.KagentConfig
	maxDuration time.Duration
	now         func() time.Time
	log         *slog.Logger
}

// New builds a Service. maxDuration is the chat reply cap, used to tell a
// running turn from an abandoned one.
func New(clients []*rancher.Client, k config.KagentConfig, maxDuration time.Duration, log *slog.Logger) *Service {
	m := make(map[string]*rancher.Client, len(clients))
	for _, c := range clients {
		m[c.Name] = c
	}
	return &Service{clients: m, kagent: k, maxDuration: maxDuration, now: time.Now, log: log}
}

// wrapped is kagent's REST envelope.
type wrapped struct {
	Error   bool            `json:"error"`
	Data    json.RawMessage `json:"data"`
	Message string          `json:"message"`
}

func (s *Service) client(sites []auth.SiteResult, row clusters.Row) (*rancher.Client, string, error) {
	c := s.clients[row.Site]
	for _, sr := range sites {
		if sr.Site == row.Site && sr.Status == auth.StatusOK && c != nil {
			return c, sr.Token.Bearer, nil
		}
	}
	return nil, "", ErrExpired
}

func (s *Service) base(row clusters.Row) string {
	e := url.PathEscape
	return "/k8s/clusters/" + e(row.ID) + "/api/v1/namespaces/" + e(s.kagent.Namespace) +
		"/services/" + e(s.kagent.Service) + "/proxy/api/sessions/"
}

// mapErr turns Rancher status codes into the package errors.
func mapErr(err error, notFound bool) error {
	var se *rancher.StatusError
	if errors.As(err, &se) {
		switch {
		case se.Code == 401:
			return ErrExpired
		case se.Code == 403:
			return ErrForbidden
		case se.Code == 404 && notFound:
			return ErrNotFound
		}
	}
	return fmt.Errorf("history: %w", err)
}

func (s *Service) get(ctx context.Context, c *rancher.Client, bearer, path string, limit int64) (json.RawMessage, error) {
	var w wrapped
	if err := c.GetJSON(ctx, bearer, path, limit, &w); err != nil {
		return nil, err
	}
	if w.Error {
		return nil, fmt.Errorf("history: kagent error: %s", w.Message)
	}
	return w.Data, nil
}

// List returns up to 50 conversations of agent, newest first.
// Sessions whose id isn't a UUID are skipped: the portal can't open them.
// On kagent's 404 it returns an empty list and ErrNotListed. Each call logs one
// event=history_list line (counts and outcome, no titles), so an empty
// sidebar can be explained.
func (s *Service) List(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef) ([]Conversation, error) {
	out, st, err := s.list(ctx, sites, row, agent)
	args := []any{"event", "history_list", "site", row.Site, "cluster", row.ID,
		"agent", agent.String(), "result", st.result}
	if st.result == "ok" {
		args = append(args, "sessions", st.sessions, "shown", len(out), "skipped_ids", st.skipped)
	}
	if st.code != 0 {
		args = append(args, "http_code", st.code)
	}
	if st.body != "" {
		args = append(args, "kagent_body", st.body)
	}
	if st.result == "not-found" {
		err = ErrNotListed
	}
	if err != nil && st.result == "error" {
		args = append(args, "err", err.Error())
	}
	if st.result == "ok" {
		s.log.Info("conversation list", args...)
	} else {
		s.log.Warn("conversation list", args...)
	}
	return out, err
}

// listStats describes one list call for the log.
type listStats struct {
	result   string // ok, not-found, expired, forbidden, error
	code     int    // Rancher/kagent HTTP status on failure
	body     string // kagent's error body on a 404, capped
	sessions int    // sessions kagent returned
	skipped  int    // of those, ids the portal can't open
}

func (s *Service) list(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef) ([]Conversation, listStats, error) {
	c, bearer, err := s.client(sites, row)
	if err != nil {
		return nil, listStats{result: "expired"}, err
	}
	e := url.PathEscape
	path := s.base(row) + "agent/" + e(agent.Namespace) + "/" + e(agent.Name)
	data, err := s.get(ctx, c, bearer, path, maxListBody)
	if err != nil {
		st := listStats{result: "error"}
		var se *rancher.StatusError
		if errors.As(err, &se) {
			st.code = se.Code
			if se.Code == 404 {
				// kagent answers 404 "Agent not found" when its database has no
				// such agent; Rancher's own 404 means the service is missing.
				st.result, st.body = "not-found", capRunes(se.Body, maxLogBody)
				return []Conversation{}, st, nil
			}
		}
		err = mapErr(err, false)
		switch {
		case errors.Is(err, ErrExpired):
			st.result = "expired"
		case errors.Is(err, ErrForbidden):
			st.result = "forbidden"
		}
		return nil, st, err
	}
	var raw []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		UpdatedAt string `json:"updated_at"`
	}
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, listStats{result: "error"}, fmt.Errorf("history: decode sessions: %w", err)
		}
	}
	st := listStats{result: "ok", sessions: len(raw)}
	out := make([]Conversation, 0, min(len(raw), maxConversations))
	for _, r := range raw {
		if !a2a.ValidUUID(r.ID) {
			st.skipped++
			continue // the portal can only open UUID context ids
		}
		if len(out) == maxConversations {
			break
		}
		cv := Conversation{ID: r.ID, Title: r.Name}
		if t, err := time.Parse(time.RFC3339Nano, r.UpdatedAt); err == nil {
			cv.Updated = t
		}
		if cv.Title == "" {
			cv.Title = "Conversation"
			if !cv.Updated.IsZero() {
				cv.Title = "Conversation · " + cv.Updated.Format("2 Jan 2006")
			}
		}
		out = append(out, cv)
	}
	return out, st, nil
}

func capRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// fetchTasks returns the tasks JSON of conversation id, which must be one
// List returns for agent: a conversation is only read through the agent it
// belongs to. It does not check who owns the conversation (spec 6.3 step 3).
func (s *Service) fetchTasks(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, id string) ([]byte, error) {
	list, _, err := s.list(ctx, sites, row, agent)
	if err != nil {
		return nil, err
	}
	found := false
	for _, cv := range list {
		found = found || cv.ID == id
	}
	if !found || id == "" {
		return nil, ErrNotFound
	}
	c, bearer, err := s.client(sites, row)
	if err != nil {
		return nil, err
	}
	data, err := s.get(ctx, c, bearer, s.base(row)+url.PathEscape(id)+"/tasks", maxTasksBody)
	if err != nil {
		return nil, mapErr(err, true)
	}
	return data, nil
}

// Transcript returns conversation id, which must be one List returns for agent.
func (s *Service) Transcript(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, id string) (Transcript, error) {
	data, err := s.fetchTasks(ctx, sites, row, agent, id)
	if err != nil {
		return Transcript{}, err
	}
	return Normalise(data, s.now(), s.maxDuration)
}

// Paused re-reads what taskID is waiting on, from kagent. taskID must be the
// conversation's last task and be input-required, else ErrNotPaused. The
// conversation must be one List returns for agent.
func (s *Service) Paused(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, contextID, taskID string) (*a2a.Pause, error) {
	data, err := s.fetchTasks(ctx, sites, row, agent, contextID)
	if err != nil {
		return nil, err
	}
	var tasks []task
	if err := json.Unmarshal(data, &tasks); err != nil {
		return nil, fmt.Errorf("history: decode tasks: %w", err)
	}
	if len(tasks) == 0 {
		return nil, ErrNotPaused
	}
	t := tasks[len(tasks)-1]
	if t.ID != taskID || t.Status.State != "input-required" {
		return nil, ErrNotPaused
	}
	p := pausedStep(t)
	if p == nil {
		return nil, ErrNotPaused
	}
	return p, nil
}
