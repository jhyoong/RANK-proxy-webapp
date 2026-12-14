package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/a2a"
	"github.com/jhyoong/RANK-proxy-webapp/internal/auth"
	"github.com/jhyoong/RANK-proxy-webapp/internal/chat"
	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/history"
)

// Chat is what the web layer needs from chat.Service. Send emits done last
// and returns once the reply is over.
type Chat interface {
	Send(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, principal, text, contextID string, resume *chat.Resume, emit func(chat.Out))
}

const (
	// maxQuestions caps the answer lists of one ask_user reply.
	maxQuestions = 50
	// maxItems caps the decisions in one request.
	maxItems = a2a.MaxPauseItems
	// maxReasonBytes caps one rejection reason.
	maxReasonBytes = 1000
	// maxLoggedReason caps a rejection reason in the audit log, in runes.
	maxLoggedReason = 500
	// maxKeyBytes is the longest decision key a2a.ValidTaskID accepts.
	maxKeyBytes = 128
	// maxEscape is the most bytes JSON may spend on one byte of a string
	// (a \u00XX escape).
	maxEscape = 6
)

// bodyLimit is the most bytes a chat request body may take: a message or
// answers of limit bytes plus every rejection reason, all fully
// JSON-escaped, each item's key twice (decision and reason), and 16 KiB of
// room for the rest of the JSON.
func bodyLimit(limit int) int64 {
	text := limit + maxItems*maxReasonBytes
	keys := maxItems * 2 * (maxKeyBytes + 16)
	return int64(maxEscape*text + keys + 16<<10)
}

// forbiddenMsg answers a decision when kagent refuses the read-back.
const forbiddenMsg = "You don't have kagent access on this cluster"

// Copy for a decision refused before the reply starts.
const (
	staleMsg = "This request has already been decided or has changed. Reopen the conversation to see where it is."
	lockMsg  = "This request is already being decided"
)

// chatRequest is a new message (Text), or the decision on the step paused in
// TaskID: one entry per waiting item in Decisions ("approve" or "reject"),
// Reasons for rejected items, and the ask_user Answers (one list per
// question, in order) when the questions are answered.
type chatRequest struct {
	Text      string            `json:"text"`
	ContextID string            `json:"context_id"`
	TaskID    string            `json:"task_id"`
	Decisions map[string]string `json:"decisions"`
	Reasons   map[string]string `json:"reasons"`
	Answers   [][]string        `json:"answers"`
}

// decision is a decision request that passed the shape checks.
type decision struct {
	choices map[string]a2a.Choice
	answers [][]string
}

// decision checks the decision fields' shape: it returns nil for a plain
// message, or the HTTP status for a bad request. Whether the decision fits
// the paused step is checked later, against kagent.
func (req chatRequest) decision(limit int) (*decision, int) {
	if req.TaskID == "" {
		if req.Decisions != nil || req.Reasons != nil || req.Answers != nil {
			return nil, http.StatusBadRequest
		}
		return nil, 0
	}
	if !a2a.ValidTaskID(req.TaskID) || len(req.Decisions) == 0 || len(req.Decisions) > maxItems {
		return nil, http.StatusBadRequest
	}
	choices := make(map[string]a2a.Choice, len(req.Decisions))
	for k, v := range req.Decisions {
		if !a2a.ValidTaskID(k) || v != "approve" && v != "reject" {
			return nil, http.StatusBadRequest
		}
		choices[k] = a2a.Choice{Approve: v == "approve"}
	}
	tooLong := false
	for k, reason := range req.Reasons {
		c, ok := choices[k]
		if !ok || c.Approve {
			return nil, http.StatusBadRequest
		}
		tooLong = tooLong || len(reason) > maxReasonBytes
		c.Reason = reason
		choices[k] = c
	}
	if tooLong {
		return nil, http.StatusRequestEntityTooLarge
	}
	if req.Answers != nil {
		if len(req.Answers) == 0 || len(req.Answers) > maxQuestions {
			return nil, http.StatusBadRequest
		}
		size := 0
		for _, list := range req.Answers {
			answered := false
			for _, a := range list {
				size += len(a)
				answered = answered || strings.TrimSpace(a) != ""
			}
			if !answered || len(list) > maxQuestions {
				return nil, http.StatusBadRequest
			}
		}
		if size > limit {
			return nil, http.StatusRequestEntityTooLarge
		}
	}
	return &decision{choices: choices, answers: req.Answers}, 0
}

// auditItem is one decided item in the hitl_decision log record. Key, Name
// and Subagent come from the step as read back from kagent.
type auditItem struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Subagent string `json:"subagent"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// auditItems lists p's waiting items, in order, with the user's choices.
func auditItems(p *a2a.Pause, choices map[string]a2a.Choice) []auditItem {
	items := make([]auditItem, 0, len(p.Items))
	for _, k := range p.Keys() {
		it, _ := p.Item(k)
		c := choices[k]
		ai := auditItem{Key: it.Key, Name: it.Name, Subagent: it.Subagent, Decision: "approve"}
		if !c.Approve {
			ai.Decision, ai.Reason = "reject", capRunes(c.Reason, maxLoggedReason)
		}
		items = append(items, ai)
	}
	return items
}

// capRunes cuts s to at most n runes.
func capRunes(s string, n int) string {
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// chat streams one kagent reply as server-sent events, from the agent in
// ?agent= (default: the configured one). Every check answers with a plain
// status code before Send is called.
//
// A plain message isn't checked against the agent's conversations: the page
// only continues a conversation it opened under this agent, and a new one
// gets a fresh id. kagent's agents load a session by id alone, so a
// hand-built request could make one agent continue another's conversation;
// the user has the same access to both agents and their shared history, so
// nothing is exposed. Decisions are checked: Paused reads the step through
// the chosen agent's conversations.
func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		http.Error(w, "not logged in", http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sess.CSRF)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	agent, ok := s.agentParam(r)
	if !ok {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	limit := s.cfg.Chat.MaxMessageBytes
	s.setBodyDeadline(w)
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit(limit))
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "message too long", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "bad request", http.StatusBadRequest)
		}
		return
	}
	// Defensive: net/http already clears the deadline when the body hits EOF;
	// this guards future changes so the (long) SSE reply is never cut.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	if len(req.Text) > limit {
		http.Error(w, "message too long", http.StatusRequestEntityTooLarge)
		return
	}
	dec, code := req.decision(limit)
	if code == 0 && (dec == nil && strings.TrimSpace(req.Text) == "" || !a2a.ValidUUID(req.ContextID)) {
		code = http.StatusBadRequest
	}
	if code != 0 {
		msg := "bad request"
		if code == http.StatusRequestEntityTooLarge {
			msg = "message too long"
		}
		http.Error(w, msg, code)
		return
	}
	row, found := s.listing(r, sess).Find(r.PathValue("site"), r.PathValue("id"))
	if !found {
		http.Error(w, "cluster not found", http.StatusNotFound)
		return
	}
	if !row.Connected {
		http.Error(w, "cluster disconnected", http.StatusConflict)
		return
	}
	switch s.claim(sess.ID, req.ContextID) {
	case claimBusy:
		http.Error(w, "a reply is already running in this conversation", http.StatusTooManyRequests)
		return
	case claimTooMany:
		http.Error(w, "Too many replies are running. Wait for one to finish.", http.StatusTooManyRequests)
		return
	}
	defer s.unclaim(sess.ID, req.ContextID)

	text := req.Text
	var resume *chat.Resume
	if dec != nil {
		// kagent approves any waiting item a decision leaves out, and hands a
		// stale decision to the model as a new message: so lock the task,
		// re-read what it waits on, and require an exact match.
		key := row.Site + "/" + row.ID + "/" + req.TaskID // task ids are unique per kagent, across agents
		if !s.claimTask(key) {
			http.Error(w, lockMsg, http.StatusConflict)
			return
		}
		defer s.unclaimTask(key)
		pause, err := s.hist.Paused(r.Context(), sess.Sites, row, agent, req.ContextID, req.TaskID)
		switch {
		case err == nil && pause != nil:
		case errors.Is(err, history.ErrExpired):
			s.expire(sess)
			s.setCookie(w, "", -1)
			http.Error(w, "session expired", http.StatusUnauthorized)
			return
		case errors.Is(err, history.ErrForbidden):
			http.Error(w, forbiddenMsg, http.StatusForbidden)
			return
		case err == nil, errors.Is(err, history.ErrNotFound), errors.Is(err, history.ErrNotPaused):
			http.Error(w, staleMsg, http.StatusConflict)
			return
		default:
			s.log.Warn("paused read-back failed", "event", "history_failed", "site", row.Site, "cluster", row.ID, "err", err)
			http.Error(w, "history unavailable", http.StatusBadGateway)
			return
		}
		switch err := a2a.Validate(pause, dec.choices, dec.answers); {
		case err == nil:
		case errors.Is(err, a2a.ErrKeysMismatch), errors.Is(err, a2a.ErrUnsupported):
			http.Error(w, staleMsg, http.StatusConflict)
			return
		default: // ErrAnswersMismatch, ErrAnswersAndReject
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.log.Info("hitl decision", "event", "hitl_decision", "site", row.Site, "cluster", row.ID, "agent", agent.String(),
			"principal", sess.Principal, "context_id", req.ContextID, "task_id", req.TaskID,
			"items", auditItems(pause, dec.choices), "answered", len(dec.answers))
		text = ""
		resume = &chat.Resume{TaskID: req.TaskID, Pause: pause, Choices: dec.choices, Answers: dec.answers}
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	expired := false
	// Residual window: if the browser disconnects, Send returns and the
	// deferred unclaimTask releases the task lock while kagent may still
	// briefly report the task as input-required. A second decision in that
	// window passes the read-back and reaches kagent; the likely outcome is a
	// stray user turn, since kagent filters confirmations already responded to.
	s.ch.Send(r.Context(), sess.Sites, row, agent, sess.Principal, text, req.ContextID, resume, func(o chat.Out) {
		if e, ok := o.Data.(chat.Error); ok && o.Type == "error" && e.Code == "expired" {
			expired = true
		}
		// A write error means the browser went away; Send sees the
		// cancelled context and finishes.
		if writeEvent(w, o) == nil {
			_ = rc.Flush()
		}
	})
	// The headers are sent, so the cookie stays; the browser's next request
	// finds no session.
	if expired {
		s.expire(sess)
	}
}

// transcript returns one past conversation of the agent in ?agent= as JSON.
// The cluster page has already run the kagent check, so this doesn't.
func (s *server) transcript(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_logged_in"})
		return
	}
	row, found := s.listing(r, sess).Find(r.PathValue("site"), r.PathValue("id"))
	cid := r.PathValue("cid")
	agent, agentOK := s.agentParam(r)
	if !found || !a2a.ValidUUID(cid) || !agentOK {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	tr, err := s.hist.Transcript(r.Context(), sess.Sites, row, agent, cid)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, tr)
	case errors.Is(err, history.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	case errors.Is(err, history.ErrExpired):
		s.expire(sess)
		s.setCookie(w, "", -1)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "expired"})
	case errors.Is(err, history.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	default:
		s.log.Warn("transcript failed", "event", "history_failed", "site", row.Site, "cluster", row.ID, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed"})
	}
}

// maxStatusIDs caps how many conversations one status request may ask about.
const maxStatusIDs = 10

// status returns the state of the conversations in ?ids= (comma-separated
// UUIDs) of the agent in ?agent= as a JSON object keyed by ID.
func (s *server) status(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_logged_in"})
		return
	}
	row, found := s.listing(r, sess).Find(r.PathValue("site"), r.PathValue("id"))
	agent, agentOK := s.agentParam(r)
	if !found || !agentOK {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	ids := strings.Split(r.URL.Query().Get("ids"), ",")
	seen := make(map[string]bool, len(ids))
	valid := len(ids) <= maxStatusIDs
	for _, id := range ids {
		if !a2a.ValidUUID(id) || seen[id] {
			valid = false
			break
		}
		seen[id] = true
	}
	if !valid {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return
	}
	st, err := s.hist.Status(r.Context(), sess.Sites, row, agent, ids)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, st)
	case errors.Is(err, history.ErrExpired):
		s.expire(sess)
		s.setCookie(w, "", -1)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "expired"})
	case errors.Is(err, history.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	default:
		s.log.Warn("status failed", "event", "history_failed", "site", row.Site, "cluster", row.ID, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed"})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

const maxRepliesPerLogin = 5

type claimResult int

const (
	claimOK claimResult = iota
	claimBusy
	claimTooMany
)

// claim marks a conversation as having a running reply. It refuses if the
// conversation already has one, or if the login is at its cap.
func (s *server) claim(sessID, contextID string) claimResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessID + "/" + contextID
	if s.running[key] {
		return claimBusy
	}
	if s.replies[sessID] >= maxRepliesPerLogin {
		return claimTooMany
	}
	s.running[key] = true
	s.replies[sessID]++
	return claimOK
}

func (s *server) unclaim(sessID, contextID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, sessID+"/"+contextID)
	if s.replies[sessID]--; s.replies[sessID] <= 0 {
		delete(s.replies, sessID)
	}
}

// claimTask marks a paused task as being decided. It reports false if a
// decision on it is already being sent.
func (s *server) claimTask(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deciding[key] {
		return false
	}
	s.deciding[key] = true
	return true
}

func (s *server) unclaimTask(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.deciding, key)
}

// writeEvent writes o as one SSE event. json.Marshal escapes newlines and
// HTML characters, so agent text can't break the framing. A ping is a comment.
func writeEvent(w io.Writer, o chat.Out) error {
	if o.Type == "ping" {
		_, err := io.WriteString(w, ": ping\n\n")
		return err
	}
	b, err := json.Marshal(o.Data)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", o.Type, b)
	return err
}
