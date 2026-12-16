package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/a2a"
	"github.com/jhyoong/RANK-proxy-webapp/internal/auth"
	"github.com/jhyoong/RANK-proxy-webapp/internal/chat"
	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/history"
	"github.com/jhyoong/RANK-proxy-webapp/internal/rancher"
	"github.com/jhyoong/RANK-proxy-webapp/internal/ratelimit"
	"github.com/jhyoong/RANK-proxy-webapp/internal/session"
)

const principal = "activedirectory_user://CN=Test User (Admin), OU=Example Admins,DC=example,DC=com"

const wantCSP = "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

type stubAuthn struct {
	result      auth.Result
	loginCalls  int
	mu          sync.Mutex
	delay       time.Duration
	logoutSites []auth.SiteResult
	logoutCalls int
	logoutAll   [][]auth.SiteResult
	// onLogin, if set, runs inside Login with its context.
	onLogin func(ctx context.Context)
	// State of the last Logout call's context, taken when it was called.
	logoutCtxErr   error
	logoutDeadline time.Time
	logoutHasDL    bool
	// failRevoke makes Logout report the first site's token as not revoked.
	failRevoke bool
}

func (s *stubAuthn) Login(ctx context.Context, _, _ string) auth.Result {
	s.mu.Lock()
	s.loginCalls++
	res, d, hook := s.result, s.delay, s.onLogin
	s.mu.Unlock()
	time.Sleep(d)
	if hook != nil {
		hook(ctx)
	}
	return res
}

func (s *stubAuthn) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loginCalls
}
func (s *stubAuthn) Logout(ctx context.Context, sites []auth.SiteResult) []auth.LogoutResult {
	s.mu.Lock()
	s.logoutCalls++
	s.logoutCtxErr = ctx.Err()
	s.logoutDeadline, s.logoutHasDL = ctx.Deadline()
	s.logoutSites = sites
	s.logoutAll = append(s.logoutAll, sites)
	s.mu.Unlock()
	var out []auth.LogoutResult
	for i, st := range sites {
		out = append(out, auth.LogoutResult{Site: st.Site, LoggedOut: true, Revoked: !(s.failRevoke && i == 0)})
	}
	return out
}

func okResult() auth.Result {
	u := &rancher.User{ID: "u-abc", Username: "jdoe", PrincipalIDs: []string{"local://u-abc", principal}}
	site := func(n string) auth.SiteResult {
		return auth.SiteResult{Site: n, Status: auth.StatusOK, HTTPCode: 200, User: u, Latency: 40 * time.Millisecond,
			Token: rancher.Token{Bearer: "token-abc12:SECRETVALUE", ID: "token-abc12", UserID: "u-abc", ExpiresAt: "2026-11-20T17:00:00Z"}}
	}
	return auth.Result{OK: true, PrincipalID: principal, Sites: []auth.SiteResult{site("site-1"), site("site-2"),
		{Site: "site-3", Status: auth.StatusUnavailable, Error: "connection refused"}}}
}

// testDefaultAgent is the harness's configured kagent agent.
var testDefaultAgent = config.AgentRef{Namespace: "kagent", Name: "default-agent"}

type stubClusters struct {
	listing     *clusters.Listing
	check       clusters.CheckResult
	listCalls   int
	checkCalls  int
	checkAgent  config.AgentRef
	agents      clusters.AgentList // nil Agents: just the default and current
	agentsCalls int
	now         func() time.Time
}

func (s *stubClusters) List(_ context.Context, _ []auth.SiteResult) *clusters.Listing {
	s.listCalls++
	l := *s.listing
	l.Fetched = s.now()
	return &l
}

func (s *stubClusters) Check(_ context.Context, _ []auth.SiteResult, _ clusters.Row, _ string, agent config.AgentRef) clusters.CheckResult {
	s.checkCalls++
	s.checkAgent = agent
	return s.check
}

func (s *stubClusters) Agents(_ context.Context, _ []auth.SiteResult, _ clusters.Row, current config.AgentRef) clusters.AgentList {
	s.agentsCalls++
	if s.agents.Agents != nil {
		return s.agents
	}
	l := clusters.AgentList{Agents: []clusters.Agent{{Ref: testDefaultAgent}}, Source: clusters.AgentSourceNone}
	if current != testDefaultAgent {
		l.Agents = append(l.Agents, clusters.Agent{Ref: current})
	}
	return l
}

func defaultListing() *clusters.Listing {
	return &clusters.Listing{
		Sites: []clusters.SiteList{
			{Site: "site-1", Status: "ok", HTTPCode: 200, Count: 2, Latency: 30 * time.Millisecond},
			{Site: "site-2", Status: "ok", HTTPCode: 200, Count: 1, Latency: 20 * time.Millisecond},
			{Site: "site-3", Status: "skipped"},
		},
		Rows: []clusters.Row{
			{Site: "site-1", Cluster: rancher.Cluster{ID: "c-abc12", DisplayName: "prod-east", State: "active", Connected: true,
				Conditions: []rancher.Condition{{Type: "Ready", Status: "True", Reason: "AllGood"}, {Type: "Connected", Status: "True"}}}},
			{Site: "site-1", Cluster: rancher.Cluster{ID: "c-down1", DisplayName: "dev-west", State: "provisioning", Connected: false}},
			{Site: "site-2", Cluster: rancher.Cluster{ID: "c-xyz99", DisplayName: "prod-south", State: "active", Connected: true}},
		},
	}
}

// stubHistory returns the settable results and records the calls made.
type stubHistory struct {
	mu        sync.Mutex
	convs     []history.Conversation
	listErr   error
	tr        history.Transcript
	trErr     error
	paused    *a2a.Pause
	pausedErr error
	status    map[string]string
	statusErr error
	calls     []string // "list", "transcript:<id>", "paused:<task>" or "status:<id>,<id>"
	agents    []string // the agent of each call, as ns/name
}

func (s *stubHistory) List(_ context.Context, _ []auth.SiteResult, _ clusters.Row, agent config.AgentRef) ([]history.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "list")
	s.agents = append(s.agents, agent.String())
	return s.convs, s.listErr
}

func (s *stubHistory) Transcript(_ context.Context, _ []auth.SiteResult, _ clusters.Row, agent config.AgentRef, id string) (history.Transcript, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "transcript:"+id)
	s.agents = append(s.agents, agent.String())
	return s.tr, s.trErr
}

func (s *stubHistory) Paused(_ context.Context, _ []auth.SiteResult, _ clusters.Row, agent config.AgentRef, _, taskID string) (*a2a.Pause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "paused:"+taskID)
	s.agents = append(s.agents, agent.String())
	return s.paused, s.pausedErr
}

func (s *stubHistory) Status(_ context.Context, _ []auth.SiteResult, _ clusters.Row, agent config.AgentRef, ids []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "status:"+strings.Join(ids, ","))
	s.agents = append(s.agents, agent.String())
	return s.status, s.statusErr
}

func (s *stubHistory) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

type harness struct {
	h     http.Handler
	srv   *server
	stub  *stubAuthn
	store *session.Store
	cl    *stubClusters
	ch    *stubChat
	hist  *stubHistory
	clock *time.Time
}

func newHarness(t *testing.T, secure bool) harness {
	t.Helper()
	cfg := &config.Config{CookieSecure: &secure, Sites: []config.Site{{Name: "site-1", URL: "https://r1.example"}, {Name: "site-2", URL: "https://r2.example"}, {Name: "site-3"}},
		Login:    config.LoginConfig{MaxAttemptsPerUser: 3, MaxAttemptsPerIP: 20, AttemptWindow: 15 * time.Minute},
		Clusters: config.ClustersConfig{CacheTTL: 2 * time.Minute}, Chat: config.ChatConfig{MaxMessageBytes: 8192, MaxDuration: 30 * time.Minute},
		Kagent: config.KagentConfig{AgentNamespace: testDefaultAgent.Namespace, AgentName: testDefaultAgent.Name}}
	stub := &stubAuthn{result: okResult()}
	clock := time.Now()
	hs := &harness{}
	cl := &stubClusters{listing: defaultListing(), now: func() time.Time { return *hs.clock }}
	store := session.NewStore(30*time.Minute, 8*time.Hour, 0, time.Now)
	ch := &stubChat{started: make(chan struct{}, 8), ctxDone: make(chan struct{}, 8), slowErr: make(chan error, 1)}
	hist := &stubHistory{}
	srv, h, err := build(cfg, config.NewLiveUI(cfg.UI), stub, cl, ch, hist, store, "v-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv.now = func() time.Time { return *hs.clock }
	hs.h, hs.srv, hs.stub, hs.store, hs.cl, hs.ch, hs.hist, hs.clock = h, srv, stub, store, cl, ch, hist, &clock
	return *hs
}

func (hs harness) do(method, path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	hs.h.ServeHTTP(rr, req)
	return rr
}

func (hs harness) login(t *testing.T) *http.Cookie {
	t.Helper()
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}}, nil)
	for _, c := range rr.Result().Cookies() {
		if c.Name == "portal_session" {
			return c
		}
	}
	t.Fatalf("no session cookie, status %d", rr.Code)
	return nil
}

func TestLogin_SuccessSetsCookie(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}}, nil)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/home" {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
	sc := rr.Header().Get("Set-Cookie")
	for _, want := range []string{"portal_session=", "HttpOnly", "Secure", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(sc, want) {
			t.Fatalf("Set-Cookie %q missing %q", sc, want)
		}
	}
	if strings.Contains(sc, "Max-Age") || strings.Contains(sc, "Expires") {
		t.Fatalf("cookie must be session-only: %q", sc)
	}
}

func (hs harness) loginFailsWith(t *testing.T, code, text string) {
	t.Helper()
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}}, nil)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/?e="+code || rr.Header().Get("Set-Cookie") != "" {
		t.Fatalf("status %d location %q cookie %q", rr.Code, rr.Header().Get("Location"), rr.Header().Get("Set-Cookie"))
	}
	page := hs.do("GET", "/?e="+code, nil, nil)
	if !strings.Contains(page.Body.String(), text) {
		t.Fatalf("page for %s missing %q", code, text)
	}
}

// A failed login redirects (POST-redirect-GET) so a browser refresh cannot
// re-send the password and cost another AD attempt.
func TestLogin_Failed(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = auth.Result{Sites: []auth.SiteResult{{Site: "site-1", Status: auth.StatusRejected, HTTPCode: 401},
		{Site: "site-2", Status: auth.StatusSkipped}, {Site: "site-3", Status: auth.StatusSkipped}}}
	hs.loginFailsWith(t, "failed", "Login failed")
}

func TestLogin_AllUnavailable(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = auth.Result{Sites: []auth.SiteResult{{Site: "site-1", Status: auth.StatusUnavailable},
		{Site: "site-2", Status: auth.StatusUnavailable}, {Site: "site-3", Status: auth.StatusUnavailable}}}
	hs.loginFailsWith(t, "unavailable", "Rancher is unavailable")
}

func TestLogin_BadResponse(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = auth.Result{Sites: []auth.SiteResult{{Site: "site-1", Status: auth.StatusBadResponse},
		{Site: "site-2", Status: auth.StatusSkipped}, {Site: "site-3", Status: auth.StatusSkipped}}}
	hs.loginFailsWith(t, "badresponse", "Unexpected response from Rancher")
}

func TestIndex_UnknownErrorCodeIgnored(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/?e=%3Cscript%3E", nil, nil).Body.String()
	if strings.Contains(body, "&lt;script") || strings.Contains(body, "<script>") || strings.Contains(body, `class="error"`) {
		t.Fatal("unknown error code rendered")
	}
}

func TestLogin_EmptyFieldsNoCall(t *testing.T) {
	hs := newHarness(t, true)
	for _, f := range []url.Values{{"username": {"jdoe"}}, {"password": {"pw"}}, {"username": {"  "}, "password": {"pw"}}} {
		rr := hs.do("POST", "/login", f, nil)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Enter username and password") {
			t.Fatalf("status %d", rr.Code)
		}
	}
	if hs.stub.loginCalls != 0 {
		t.Fatalf("login called %d times", hs.stub.loginCalls)
	}
}

func TestLogin_OversizedForm(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {strings.Repeat("x", 5000)}}, nil)
	if rr.Code != http.StatusBadRequest || hs.stub.loginCalls != 0 {
		t.Fatalf("status %d calls %d", rr.Code, hs.stub.loginCalls)
	}
}

func TestIndex(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("GET", "/", nil, nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `name="password"`) {
		t.Fatalf("status %d", rr.Code)
	}
	c := hs.login(t)
	rr = hs.do("GET", "/", nil, c)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/home" {
		t.Fatalf("logged-in index: %d", rr.Code)
	}
}

func TestHome_NoWarningsShown(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result.Warnings = []string{"principal ID differs between sites"}
	c := hs.login(t)
	body := hs.do("GET", "/home", nil, c).Body.String()
	if strings.Contains(body, "principal ID differs") {
		t.Fatal("session warning rendered")
	}
}

func TestHome_Columns(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/home", nil, hs.login(t)).Body.String()
	if !strings.Contains(body, "prod-east") {
		t.Fatal("display name missing")
	}
	for _, id := range []string{"c-abc12", "c-down1", "c-xyz99"} {
		if strings.Contains(body, ">"+id+"<") || strings.Contains(body, "<code>") {
			t.Fatalf("ID %s shown", id)
		}
	}
}

func TestHome_RancherLinks(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/home", nil, hs.login(t)).Body.String()
	for _, href := range []string{
		"https://r1.example/dashboard/c/c-abc12/explorer",
		"https://r1.example/dashboard/c/c-down1/explorer",
		"https://r2.example/dashboard/c/c-xyz99/explorer",
	} {
		if !strings.Contains(body, `href="`+href+`" target="_blank" rel="noopener noreferrer"`) {
			t.Fatalf("Rancher link %s missing", href)
		}
	}
}

func TestHome_SiteFilter(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	body := hs.do("GET", "/home?site=site-2", nil, c).Body.String()
	if !strings.Contains(body, "prod-south") || strings.Contains(body, "prod-east") || strings.Contains(body, "dev-west") {
		t.Fatal("site filter wrong")
	}
	body = hs.do("GET", "/home?site=bogus", nil, c).Body.String()
	for _, n := range []string{"prod-south", "prod-east", "dev-west"} {
		if !strings.Contains(body, n) {
			t.Fatalf("unknown site must be ignored; missing %s", n)
		}
	}
}

func TestHome_ChipsHiddenSingleSite(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.cfg.Sites = hs.srv.cfg.Sites[:1]
	hs.stub.result.Sites = hs.stub.result.Sites[:1]
	body := hs.do("GET", "/home", nil, hs.login(t)).Body.String()
	if strings.Contains(body, `class="chip"`) || strings.Contains(body, `class="chip `) {
		t.Fatal("chips shown with a single site")
	}
}

func TestHome_ChipsFourSites(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.cfg.Sites = []config.Site{{Name: "site-1"}, {Name: "site-2"}, {Name: "site-3"}, {Name: "site-4"}}
	r := okResult()
	r.Sites = append(r.Sites[:2], auth.SiteResult{Site: "site-3", Status: auth.StatusOK}, auth.SiteResult{Site: "site-4", Status: auth.StatusOK})
	hs.stub.result = r
	c := hs.login(t)
	body := hs.do("GET", "/home?site=site-2&q=a+b", nil, c).Body.String()
	if n := strings.Count(body, `class="chip"`); n != 5 {
		t.Fatalf("chips %d, want 5", n)
	}
	if strings.Count(body, `aria-current="true"`) != 1 || !strings.Contains(body, `href="/home?site=site-3&amp;q=a%20b"`) {
		t.Fatalf("active chip or href wrong: %s", body)
	}
}

func TestHome_SiteNotices(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result.Sites[1] = auth.SiteResult{Site: "site-2", Status: auth.StatusUnavailable}
	body := hs.do("GET", "/home", nil, hs.login(t)).Body.String()
	if !strings.Contains(body, "site-2 couldn&#39;t be reached when you signed in. Its clusters aren&#39;t shown. Sign in again to retry.") {
		t.Fatal("unavailable notice missing")
	}
	hs = newHarness(t, true)
	hs.stub.result.Sites[1] = auth.SiteResult{Site: "site-2", Status: auth.StatusRejected}
	body = hs.do("GET", "/home", nil, hs.login(t)).Body.String()
	if !strings.Contains(body, "site-2 didn&#39;t accept your sign-in.") {
		t.Fatal("rejected notice missing")
	}
}

func TestHome_EmptyQuery(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	if body := hs.do("GET", "/home?q=zzz", nil, c).Body.String(); !strings.Contains(body, `No clusters match &#34;zzz&#34;`) {
		t.Fatalf("empty-query text missing")
	}
	hs = newHarness(t, true)
	hs.cl.listing.Rows = nil
	c = hs.login(t)
	if body := hs.do("GET", "/home", nil, c).Body.String(); !strings.Contains(body, "No clusters available") {
		t.Fatal("empty text missing")
	}
}

func TestHome_NoUpdatedLabel(t *testing.T) {
	hs := newHarness(t, true)
	if body := hs.do("GET", "/home", nil, hs.login(t)).Body.String(); strings.Contains(body, "Updated ") {
		t.Fatal(`"Updated ..." label still shown`)
	}
}

func TestPages_DoNotLeakToken(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady, Message: "kagent is ready"}
	c := hs.login(t)
	for _, p := range []string{"/home", "/clusters/site-1/c-abc12"} {
		if body := hs.do("GET", p, nil, c).Body.String(); strings.Contains(body, "SECRETVALUE") || strings.Contains(body, "token-abc12:") {
			t.Fatalf("%s: bearer secret rendered", p)
		}
	}
}

func TestHome_StaleCookieRedirects(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("GET", "/home", nil, &http.Cookie{Name: "portal_session", Value: "bogus"})
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/" {
		t.Fatalf("status %d", rr.Code)
	}
	if rr := hs.do("GET", "/home", nil, nil); rr.Code != http.StatusSeeOther {
		t.Fatalf("no cookie: %d", rr.Code)
	}
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfFrom(t *testing.T, hs harness, c *http.Cookie) string {
	t.Helper()
	m := csrfRe.FindStringSubmatch(hs.do("GET", "/home", nil, c).Body.String())
	if m == nil {
		t.Fatal("no csrf field on home")
	}
	return m[1]
}

func TestLogout_RequiresCSRF(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	for _, f := range []url.Values{{"csrf": {"wrong"}}, {}} {
		if rr := hs.do("POST", "/logout", f, c); rr.Code != http.StatusForbidden {
			t.Fatalf("status %d", rr.Code)
		}
	}
	if hs.stub.logoutCalls != 0 {
		t.Fatal("logout called")
	}
	if rr := hs.do("GET", "/home", nil, c); rr.Code != 200 {
		t.Fatal("session should survive a bad CSRF")
	}
}

func TestLogout_Success(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	rr := hs.do("POST", "/logout", url.Values{"csrf": {csrfFrom(t, hs, c)}}, c)
	if rr.Code != 200 || hs.stub.logoutCalls != 1 || len(hs.stub.logoutSites) != 3 {
		t.Fatalf("status %d calls %d", rr.Code, hs.stub.logoutCalls)
	}
	if hs.stub.logoutSites[0].Token.Bearer != "token-abc12:SECRETVALUE" {
		t.Fatal("logout did not get the session's tokens")
	}
	if sc := rr.Header().Get("Set-Cookie"); !strings.Contains(sc, "Max-Age=0") {
		t.Fatalf("cookie not expired: %q", sc)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "You've signed out") && !strings.Contains(body, "You&#39;ve signed out") {
		t.Fatalf("logged-out page missing heading: %s", body)
	}
	if strings.Contains(body, "<table") || strings.Contains(body, "token-abc12") || strings.Contains(body, "couldn") {
		t.Fatalf("logged-out page shows diagnostics: %s", body)
	}
	if rr := hs.do("GET", "/home", nil, c); rr.Code != http.StatusSeeOther {
		t.Fatal("session still valid after logout")
	}
}

func TestLogout_NoSession(t *testing.T) {
	hs := newHarness(t, true)
	if rr := hs.do("POST", "/logout", url.Values{"csrf": {"x"}}, nil); rr.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rr.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	for _, p := range []string{"/", "/home", "/diagnostics", "/healthz", "/version", "/static/style.css", "/static/chat.js", "/nope"} {
		rr := hs.do("GET", p, nil, c)
		h := rr.Header()
		if h.Get("Content-Security-Policy") != wantCSP || h.Get("Cache-Control") != "no-store" ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s: headers %v", p, h)
		}
		if h.Get("X-Frame-Options") != "DENY" || h.Get("Cross-Origin-Opener-Policy") != "same-origin" ||
			h.Get("Strict-Transport-Security") != "max-age=31536000" {
			t.Fatalf("%s: headers %v", p, h)
		}
	}
}

func TestSecurityHeaders_NoHSTSWhenInsecure(t *testing.T) {
	hs := newHarness(t, false)
	rr := hs.do("GET", "/healthz", nil, nil)
	if v := rr.Header().Get("Strict-Transport-Security"); v != "" {
		t.Fatalf("HSTS %q", v)
	}
	if rr.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatal("X-Frame-Options missing")
	}
}

func TestChat_LongReplyNotCutByReadDeadline(t *testing.T) {
	old := bodyReadTimeout
	bodyReadTimeout = 100 * time.Millisecond
	defer func() { bodyReadTimeout = old }()
	hs := newHarness(t, true)
	c := hs.login(t)
	ts := httptest.NewServer(hs.h)
	defer ts.Close()
	resp := liveChat(t, context.Background(), ts.URL, hs, c, "slow", testCtxID)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "event: done\n") {
		t.Fatalf("reply cut: %q", b)
	}
	if err := <-hs.ch.slowErr; err != nil {
		t.Fatalf("reply context cancelled: %v", err)
	}
}

func TestStaticAndHealth(t *testing.T) {
	hs := newHarness(t, true)
	if rr := hs.do("GET", "/static/style.css", nil, nil); rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("css %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if rr := hs.do("GET", "/static/chat.js", nil, nil); rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("js %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if rr := hs.do("GET", "/healthz", nil, nil); rr.Code != 200 {
		t.Fatal("healthz")
	}
	if rr := hs.do("GET", "/version", nil, nil); !strings.Contains(rr.Body.String(), "v-test") {
		t.Fatal("version")
	}
}

func TestStatic_Markdown(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("GET", "/static/markdown.js", nil, nil)
	if rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("markdown.js %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if !strings.Contains(rr.Body.String(), "window.Markdown") {
		t.Fatal("markdown.js body missing API export")
	}
}

func TestCookieSecureFalse(t *testing.T) {
	hs := newHarness(t, false)
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}}, nil)
	if strings.Contains(rr.Header().Get("Set-Cookie"), "Secure") {
		t.Fatal("Secure set when cookie_secure=false")
	}
}

func TestHome_ListsClusters(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	rr := hs.do("GET", "/home", nil, c)
	body := rr.Body.String()
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	for _, want := range []string{"prod-east", "dev-west", "prod-south", "Ask kagent", "Offline",
		`href="/clusters/site-1/c-abc12"`, "Refresh"} {
		if !strings.Contains(body, want) {
			t.Fatalf("home missing %q", want)
		}
	}
	if strings.Contains(body, "/clusters/site-1/c-down1") {
		t.Fatal("disconnected row must not link")
	}
	if !strings.Contains(body, `class="disconnected"`) {
		t.Fatal("disconnected class missing")
	}
}

func TestHome_CachesList(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	hs.do("GET", "/home", nil, c)
	hs.do("GET", "/home", nil, c)
	if hs.cl.listCalls != 1 {
		t.Fatalf("list calls %d, want 1", hs.cl.listCalls)
	}
	*hs.clock = hs.clock.Add(3 * time.Minute)
	hs.do("GET", "/home", nil, c)
	if hs.cl.listCalls != 2 {
		t.Fatalf("list calls %d, want 2 after TTL", hs.cl.listCalls)
	}
}

func TestRefresh_RequiresCSRF(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	hs.do("GET", "/home", nil, c)
	for _, f := range []url.Values{{"csrf": {"wrong"}}, {}} {
		if rr := hs.do("POST", "/clusters/refresh", f, c); rr.Code != http.StatusForbidden {
			t.Fatalf("status %d", rr.Code)
		}
	}
	rr := hs.do("POST", "/clusters/refresh", url.Values{"csrf": {csrfFrom(t, hs, c)}}, c)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/home" {
		t.Fatalf("status %d loc %q", rr.Code, rr.Header().Get("Location"))
	}
	before := hs.cl.listCalls
	hs.do("GET", "/home", nil, c)
	if hs.cl.listCalls != before+1 {
		t.Fatalf("list calls %d -> %d, want refetch", before, hs.cl.listCalls)
	}
}

func TestRefresh_NoSession(t *testing.T) {
	hs := newHarness(t, true)
	if rr := hs.do("POST", "/clusters/refresh", url.Values{"csrf": {"x"}}, nil); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/" {
		t.Fatalf("status %d", rr.Code)
	}
}

func TestHome_SiteErrorBanner(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.listing.Sites[1] = clusters.SiteList{Site: "site-2", Status: "error", HTTPCode: 401, Error: "token expired or revoked: log in again"}
	hs.cl.listing.Rows = hs.cl.listing.Rows[:2]
	c := hs.login(t)
	rr := hs.do("GET", "/home", nil, c)
	body := rr.Body.String()
	if rr.Code != 200 || !strings.Contains(body, "Couldn&#39;t load clusters from site-2. Try Refresh.") || !strings.Contains(body, "banner-info") ||
		!strings.Contains(body, "prod-east") {
		t.Fatalf("status %d, banner/rows missing", rr.Code)
	}
}

func TestHome_Filter(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	body := hs.do("GET", "/home?q=prod", nil, c).Body.String()
	if !strings.Contains(body, "prod-east") || !strings.Contains(body, "prod-south") || strings.Contains(body, "dev-west") {
		t.Fatal("filter result wrong")
	}
	if !strings.Contains(body, `value="prod"`) {
		t.Fatal("filter input lost value")
	}
	// home.js swaps #results from a background fetch of this page.
	if !strings.Contains(body, `<div id="results">`) || !strings.Contains(body, `<script src="/static/home.js" defer>`) {
		t.Fatal("live-filter hooks missing")
	}
}

func TestHome_EscapesClusterName(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.listing.Rows[0].DisplayName = "<b>x</b>"
	c := hs.login(t)
	body := hs.do("GET", "/home", nil, c).Body.String()
	if strings.Contains(body, "<b>x</b>") || !strings.Contains(body, "&lt;b&gt;x&lt;/b&gt;") {
		t.Fatal("display name not escaped")
	}
	if !strings.Contains(body, `href="/clusters/site-1/c-abc12"`) {
		t.Fatal("link must use the ID")
	}
}

func TestCluster_Ready(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady, Message: "kagent is ready",
		Card: &rancher.Card{Name: "k8s-agent", Description: "does things", Version: "1.2.3"}}
	hs.hist.convs = []history.Conversation{{ID: convA, Title: "Pods ready"}}
	c := hs.login(t)
	rr := hs.do("GET", "/clusters/site-1/c-abc12", nil, c)
	body := rr.Body.String()
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	for _, want := range []string{"prod-east", `id="chat"`, `href="/home"`, "Ask kagent about prod-east", `data-id="` + convA + `"`, `id="waiting"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("cluster page missing %q", want)
		}
	}
	for _, bad := range []string{"Diagnostics", "SSAR", "k8s-agent", "kagent is ready"} {
		if strings.Contains(body, bad) {
			t.Fatalf("cluster page shows %q", bad)
		}
	}
	if hs.cl.checkCalls != 1 {
		t.Fatalf("check calls %d", hs.cl.checkCalls)
	}
}

func TestHome_CancelledListNotCached(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/home", nil).WithContext(ctx)
	req.AddCookie(c)
	hs.h.ServeHTTP(httptest.NewRecorder(), req)
	before := hs.cl.listCalls
	if before == 0 {
		t.Fatal("list not called")
	}
	hs.do("GET", "/home", nil, c)
	if hs.cl.listCalls != before+1 {
		t.Fatalf("list calls %d, want %d (cancelled result was cached)", hs.cl.listCalls, before+1)
	}
}

func TestCluster_UnknownIDNoRancherCall(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	for _, p := range []string{"/clusters/site-1/c-nope", "/clusters/site-1/local", "/clusters/nosite/c-abc12"} {
		if rr := hs.do("GET", p, nil, c); rr.Code != http.StatusNotFound {
			t.Fatalf("%s: status %d", p, rr.Code)
		}
	}
	if hs.cl.checkCalls != 0 {
		t.Fatalf("check calls %d", hs.cl.checkCalls)
	}
}

func TestCluster_NoSessionRedirects(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("GET", "/clusters/site-1/c-abc12", nil, nil)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/?next=%2Fclusters%2Fsite-1%2Fc-abc12" {
		t.Fatalf("status %d", rr.Code)
	}
}

func TestCluster_StaleCacheRelists(t *testing.T) {
	hs := newHarness(t, true)
	full := hs.cl.listing
	hs.cl.listing = &clusters.Listing{Sites: full.Sites}
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady, Message: "kagent is ready"}
	c := hs.login(t)
	hs.do("GET", "/home", nil, c)
	if hs.cl.listCalls != 1 {
		t.Fatalf("list calls %d", hs.cl.listCalls)
	}
	hs.cl.listing = full
	*hs.clock = hs.clock.Add(3 * time.Minute)
	rr := hs.do("GET", "/clusters/site-1/c-abc12", nil, c)
	if rr.Code != 200 || hs.cl.listCalls != 2 {
		t.Fatalf("status %d list calls %d", rr.Code, hs.cl.listCalls)
	}
}

type chatCall struct {
	row                        clusters.Row
	agent                      config.AgentRef
	principal, text, contextID string
	resume                     *chat.Resume
}

// stubChat records calls and emits script. A text of "block" waits for the
// request context to end before emitting done.
type stubChat struct {
	mu      sync.Mutex
	calls   []chatCall
	script  []chat.Out
	started chan struct{}
	ctxDone chan struct{}
	slowErr chan error
	// A decision on holdTask waits for hold to be closed.
	holdTask string
	hold     chan struct{}
}

func (s *stubChat) Send(ctx context.Context, _ []auth.SiteResult, row clusters.Row, agent config.AgentRef, principal, text, contextID string, resume *chat.Resume, emit func(chat.Out)) {
	s.mu.Lock()
	s.calls = append(s.calls, chatCall{row, agent, principal, text, contextID, resume})
	script := s.script
	holdTask, hold := s.holdTask, s.hold
	s.mu.Unlock()
	s.started <- struct{}{}
	if resume != nil && resume.TaskID == holdTask && hold != nil {
		<-hold
	}
	for _, o := range script {
		emit(o)
	}
	if text == "slow" {
		select {
		case <-time.After(400 * time.Millisecond):
		case <-ctx.Done():
		}
		s.slowErr <- ctx.Err()
	}
	if text == "block" {
		<-ctx.Done()
		s.ctxDone <- struct{}{}
	}
	emit(chat.Out{Type: "done", Data: chat.Done{State: "completed", Events: len(script)}})
}

func (s *stubChat) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

const testCtxID = "123e4567-e89b-42d3-a456-426614174000"

func chatBody(text, ctxID string) string {
	b, _ := json.Marshal(map[string]string{"text": text, "context_id": ctxID})
	return string(b)
}

func (hs harness) csrfOf(t *testing.T, c *http.Cookie) string {
	t.Helper()
	sess, ok := hs.store.Get(c.Value)
	if !ok {
		t.Fatal("no session")
	}
	return sess.CSRF
}

func (hs harness) postChat(path, body, ctype, csrf string, c *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if c != nil {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	hs.h.ServeHTTP(rr, req)
	return rr
}

func TestChat_StreamsEvents(t *testing.T) {
	hs := newHarness(t, true)
	hs.ch.script = []chat.Out{{Type: "progress", Data: chat.Progress{Text: "thinking"}}, {Type: "answer", Data: chat.Answer{Text: "hello"}}}
	c := hs.login(t)
	rr := hs.postChat("/clusters/site-1/c-abc12/chat", chatBody("why?", testCtxID), "application/json; charset=utf-8", hs.csrfOf(t, c), c)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "text/event-stream" || rr.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("status %d headers %v", rr.Code, rr.Header())
	}
	if rr.Header().Get("Content-Security-Policy") != wantCSP {
		t.Fatal("security headers missing on stream")
	}
	body := rr.Body.String()
	a, d := strings.Index(body, "event: answer\n"), strings.Index(body, "event: done\n")
	if a < 0 || d < a || !strings.Contains(body, `data: {"text":"hello"}`) {
		t.Fatalf("body %q", body)
	}
	if len(hs.ch.calls) != 1 {
		t.Fatalf("calls %d", len(hs.ch.calls))
	}
	call := hs.ch.calls[0]
	if call.row.Site != "site-1" || call.row.ID != "c-abc12" || call.principal != principal || call.text != "why?" || call.contextID != testCtxID {
		t.Fatalf("call %+v", call)
	}
}

// testPause is a step paused on two tool approvals, one from a subagent.
func testPause() *a2a.Pause {
	return &a2a.Pause{Items: []a2a.PauseItem{
		{Key: "call_del", ConfID: "conf-del", Kind: a2a.ItemTool, Name: "delete_pod", Args: `{"name":"web-1"}`},
		{Key: "call_scale", ConfID: "conf-sub", Kind: a2a.ItemTool, Name: "scale", Subagent: "k8s_agent", Args: `{}`},
	}}
}

// askPause is a step paused on one ask_user item with two questions.
func askPause() *a2a.Pause {
	return &a2a.Pause{Items: []a2a.PauseItem{{Key: "call_ask", ConfID: "conf-ask", Kind: a2a.ItemQuestions, Name: "ask_user",
		Questions: []a2a.Question{{Question: "Which env?"}, {Question: "Anything else?"}}}}}
}

func decideBody(taskID string, fields map[string]any) string {
	m := map[string]any{"context_id": testCtxID, "task_id": taskID}
	for k, v := range fields {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

var approveBoth = map[string]any{"decisions": map[string]string{"call_del": "approve", "call_scale": "approve"}}

const chatPath = "/clusters/site-1/c-abc12/chat"

// decisionLogs returns the hitl_decision records in a JSON log.
func decisionLogs(t *testing.T, out string) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if m["event"] == "hitl_decision" {
			recs = append(recs, m)
		}
	}
	return recs
}

func (hs harness) logTo() *syncBuf {
	var buf syncBuf
	hs.srv.log = slog.New(slog.NewJSONHandler(&buf, nil))
	return &buf
}

func TestChat_Decide_OK(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	hs.hist.paused = testPause()
	c := hs.login(t)
	body := decideBody("task-1", map[string]any{"decisions": approveBoth["decisions"], "name": "bogus_tool", "subagent": "bogus"})
	rr := hs.postChat(chatPath, body, "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 200 || hs.ch.count() != 1 {
		t.Fatalf("status %d calls %d body %q", rr.Code, hs.ch.count(), rr.Body.String())
	}
	call := hs.ch.calls[0]
	r := call.resume
	want := map[string]a2a.Choice{"call_del": {Approve: true}, "call_scale": {Approve: true}}
	if r == nil || r.TaskID != "task-1" || r.Pause != hs.hist.paused || !reflect.DeepEqual(r.Choices, want) || r.Answers != nil {
		t.Fatalf("resume %+v", r)
	}
	if call.contextID != testCtxID || call.principal != principal {
		t.Fatalf("call %+v", call)
	}
	if !slices.Equal(hs.hist.calls, []string{"paused:task-1"}) {
		t.Fatalf("history calls %v", hs.hist.calls)
	}
	recs := decisionLogs(t, logs.String())
	if len(recs) != 1 {
		t.Fatalf("records %d: %s", len(recs), logs.String())
	}
	rec := recs[0]
	if rec["principal"] != principal || rec["site"] != "site-1" || rec["cluster"] != "c-abc12" ||
		rec["context_id"] != testCtxID || rec["task_id"] != "task-1" || rec["answered"] != float64(0) {
		t.Fatalf("record %v", rec)
	}
	wantItems := `"items":[{"key":"call_del","name":"delete_pod","subagent":"","decision":"approve","reason":""},` +
		`{"key":"call_scale","name":"scale","subagent":"k8s_agent","decision":"approve","reason":""}]`
	if !strings.Contains(logs.String(), wantItems) {
		t.Fatalf("items: %s", logs.String())
	}
	if strings.Contains(logs.String(), "bogus") {
		t.Fatal("request fields reached the log")
	}
}

func TestChat_Decide_Answers(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	hs.hist.paused = askPause()
	c := hs.login(t)
	body := decideBody("task-1", map[string]any{"decisions": map[string]string{"call_ask": "approve"}, "answers": [][]string{{"prod"}, {"a", "b"}}})
	rr := hs.postChat(chatPath, body, "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 200 || hs.ch.count() != 1 {
		t.Fatalf("status %d calls %d", rr.Code, hs.ch.count())
	}
	if r := hs.ch.calls[0].resume; !reflect.DeepEqual(r.Answers, [][]string{{"prod"}, {"a", "b"}}) {
		t.Fatalf("resume %+v", r)
	}
	recs := decisionLogs(t, logs.String())
	if len(recs) != 1 || recs[0]["answered"] != float64(2) {
		t.Fatalf("records %v", recs)
	}
	if !strings.Contains(logs.String(), `"items":[{"key":"call_ask","name":"ask_user","subagent":"","decision":"approve","reason":""}]`) {
		t.Fatalf("items: %s", logs.String())
	}
}

// wantNoDecision checks that a decision was refused before Send and the audit log.
func wantNoDecision(t *testing.T, hs harness, logs *syncBuf) {
	t.Helper()
	if n := hs.ch.count(); n != 0 {
		t.Fatalf("Send called %d times", n)
	}
	if recs := decisionLogs(t, logs.String()); len(recs) != 0 {
		t.Fatalf("decision logged: %v", recs)
	}
}

const staleCopy = "This request has already been decided or has changed. Reopen the conversation to see where it is."

func TestChat_Decide_Stale(t *testing.T) {
	for _, err := range []error{history.ErrNotPaused, history.ErrNotFound} {
		hs := newHarness(t, true)
		logs := hs.logTo()
		hs.hist.pausedErr = err
		c := hs.login(t)
		rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
		if rr.Code != http.StatusConflict || strings.TrimSpace(rr.Body.String()) != staleCopy {
			t.Fatalf("%v: status %d body %q", err, rr.Code, rr.Body.String())
		}
		wantNoDecision(t, hs, logs)
	}
}

func TestChat_Decide_KeysMismatch(t *testing.T) {
	for name, d := range map[string]map[string]string{
		"missing": {"call_del": "approve"},
		"extra":   {"call_del": "approve", "call_scale": "approve", "call_other": "approve"},
		"other":   {"call_del": "approve", "call_other": "approve"},
	} {
		hs := newHarness(t, true)
		logs := hs.logTo()
		hs.hist.paused = testPause()
		c := hs.login(t)
		rr := hs.postChat(chatPath, decideBody("task-1", map[string]any{"decisions": d}), "application/json", hs.csrfOf(t, c), c)
		if rr.Code != http.StatusConflict || strings.TrimSpace(rr.Body.String()) != staleCopy {
			t.Fatalf("%s: status %d body %q", name, rr.Code, rr.Body.String())
		}
		wantNoDecision(t, hs, logs)
	}
}

func TestChat_Decide_Unsupported(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	p := testPause()
	p.Unsupported = a2a.UnsupportedManyQuestions
	hs.hist.paused = p
	c := hs.login(t)
	rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
	if rr.Code != http.StatusConflict || strings.TrimSpace(rr.Body.String()) != staleCopy {
		t.Fatalf("status %d body %q", rr.Code, rr.Body.String())
	}
	wantNoDecision(t, hs, logs)
}

func TestChat_Decide_ReadBackErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{{history.ErrForbidden, 403}, {fmt.Errorf("boom"), 502}} {
		hs := newHarness(t, true)
		logs := hs.logTo()
		hs.hist.pausedErr = tc.err
		c := hs.login(t)
		rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
		if rr.Code != tc.want {
			t.Fatalf("%v: status %d", tc.err, rr.Code)
		}
		wantNoDecision(t, hs, logs)
		if tc.want == 502 && !strings.Contains(logs.String(), `"event":"history_failed"`) {
			t.Fatalf("log %s", logs.String())
		}
	}
}

func TestChat_Decide_ReadBackExpired(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	hs.hist.pausedErr = history.ErrExpired
	c := hs.login(t)
	rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rr.Code)
	}
	wantNoDecision(t, hs, logs)
	if _, ok := hs.store.Get(c.Value); ok {
		t.Fatal("session still present")
	}
	if rr := hs.do("GET", "/home", nil, c); rr.Code != http.StatusSeeOther {
		t.Fatalf("home after expiry: %d", rr.Code)
	}
}

// postAsync posts in the background and returns the recorder once done.
func (hs harness) postAsync(body, csrf string, c *http.Cookie) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- hs.postChat(chatPath, body, "application/json", csrf, c) }()
	return done
}

func TestChat_Decide_LockHeld(t *testing.T) {
	hs := newHarness(t, true)
	hs.hist.paused = testPause()
	hs.ch.holdTask, hs.ch.hold = "task-1", make(chan struct{})
	c1, c2 := hs.login(t), hs.login(t)
	first := hs.postAsync(decideBody("task-1", approveBoth), hs.csrfOf(t, c1), c1)
	waitFor(t, hs.ch.started, "first Send")

	defer func() {
		select {
		case <-hs.ch.hold:
		default:
			close(hs.ch.hold)
		}
	}()
	// Bounded waits: without the lock the second request would block on hold.
	wait := func(what string, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case rr := <-done:
			return rr
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still running (not locked out?)", what)
			return nil
		}
	}
	rr := wait("second", hs.postAsync(decideBody("task-1", approveBoth), hs.csrfOf(t, c2), c2))
	if rr.Code != http.StatusConflict || strings.TrimSpace(rr.Body.String()) != "This request is already being decided" {
		t.Fatalf("second: status %d body %q", rr.Code, rr.Body.String())
	}
	other := wait("other task", hs.postAsync(decideBody("task-2", approveBoth), hs.csrfOf(t, c2), c2))
	if other.Code != 200 {
		t.Fatalf("other task: status %d", other.Code)
	}
	close(hs.ch.hold)
	if rr := <-first; rr.Code != 200 {
		t.Fatalf("first: status %d", rr.Code)
	}
	if n := hs.ch.count(); n != 2 {
		t.Fatalf("Send calls %d", n)
	}
}

func TestChat_Decide_LockReleasedAfterReply(t *testing.T) {
	hs := newHarness(t, true)
	hs.hist.paused = testPause()
	c1, c2 := hs.login(t), hs.login(t)
	for i, c := range []*http.Cookie{c1, c2, c1} {
		rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
		if rr.Code != 200 {
			t.Fatalf("decision %d: status %d", i, rr.Code)
		}
	}
	hs.srv.mu.Lock()
	n := len(hs.srv.deciding)
	hs.srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("locks held: %d", n)
	}
}

func TestChat_Decide_LockReleasedOnRefusal(t *testing.T) {
	hs := newHarness(t, true)
	hs.hist.pausedErr = history.ErrNotPaused
	c := hs.login(t)
	if rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c); rr.Code != 409 {
		t.Fatalf("status %d", rr.Code)
	}
	hs.hist.pausedErr, hs.hist.paused = nil, testPause()
	if rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c); rr.Code != 200 {
		t.Fatalf("after refusal: status %d", rr.Code)
	}
}

func TestChat_Decide_BadShape(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	hs.hist.paused = testPause()
	c := hs.login(t)
	csrf := hs.csrfOf(t, c)
	many := map[string]string{}
	for i := 0; i < 51; i++ {
		many[fmt.Sprintf("k%d", i)] = "approve"
	}
	manyAnswers := make([][]string, 51)
	for i := range manyAnswers {
		manyAnswers[i] = []string{"x"}
	}
	rej := map[string]string{"call_del": "reject", "call_scale": "approve"}
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"maybe", decideBody("task-1", map[string]any{"decisions": map[string]string{"call_del": "maybe", "call_scale": "approve"}}), 400},
		{"reason on approved key", decideBody("task-1", map[string]any{"decisions": rej, "reasons": map[string]string{"call_scale": "x"}}), 400},
		{"reason on unknown key", decideBody("task-1", map[string]any{"decisions": rej, "reasons": map[string]string{"nope": "x"}}), 400},
		{"reason too long", decideBody("task-1", map[string]any{"decisions": rej, "reasons": map[string]string{"call_del": strings.Repeat("x", 1001)}}), 413},
		{"51 decisions", decideBody("task-1", map[string]any{"decisions": many}), 400},
		{"empty decisions", decideBody("task-1", map[string]any{"decisions": map[string]string{}}), 400},
		{"no decisions", decideBody("task-1", nil), 400},
		{"bad key", decideBody("task-1", map[string]any{"decisions": map[string]string{"a b": "approve"}}), 400},
		{"bad task id", decideBody("../x", approveBoth), 400},
		{"bad context id", `{"context_id":"abc","task_id":"task-1","decisions":{"call_del":"approve"}}`, 400},
		{"decisions without task", decideBody("", approveBoth), 400},
		{"reasons without task", decideBody("", map[string]any{"text": "hi", "reasons": map[string]string{"call_del": "x"}}), 400},
		{"answers without task", decideBody("", map[string]any{"text": "hi", "answers": [][]string{{"x"}}}), 400},
		{"empty answers", decideBody("task-1", map[string]any{"decisions": approveBoth["decisions"], "answers": [][]string{}}), 400},
		{"unanswered question", decideBody("task-1", map[string]any{"decisions": approveBoth["decisions"], "answers": [][]string{{"x"}, {" "}}}), 400},
		{"too many questions", decideBody("task-1", map[string]any{"decisions": approveBoth["decisions"], "answers": manyAnswers}), 400},
		{"answers too long", decideBody("task-1", map[string]any{"decisions": approveBoth["decisions"], "answers": [][]string{{strings.Repeat("x", 8193)}}}), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rr := hs.postChat(chatPath, tc.body, "application/json", csrf, c); rr.Code != tc.want {
				t.Fatalf("status %d, want %d", rr.Code, tc.want)
			}
		})
	}
	wantNoDecision(t, hs, logs)
	if n := hs.hist.callCount(); n != 0 {
		t.Fatalf("history called %d times", n)
	}
}

// TestChat_Decide_MaximalBodyFits checks that the largest valid decision is
// not refused by the body limit: 50 items with 128-byte keys and 1,000-byte
// reasons that JSON-escape to 6 bytes each, plus answers of MaxMessageBytes.
func TestChat_Decide_MaximalBodyFits(t *testing.T) {
	hs := newHarness(t, true)
	p := &a2a.Pause{}
	decisions, reasons := map[string]string{}, map[string]string{}
	for i := 0; i < 50; i++ {
		k := fmt.Sprintf("%03d", i) + strings.Repeat("k", 125)
		p.Items = append(p.Items, a2a.PauseItem{Key: k, ConfID: "conf-" + k, Kind: a2a.ItemTool, Name: "t"})
		decisions[k], reasons[k] = "reject", strings.Repeat("<", 1000) // json.Marshal writes \u003c
	}
	hs.hist.paused = p
	c := hs.login(t)
	csrf := hs.csrfOf(t, c)
	body := decideBody("task-1", map[string]any{"decisions": decisions, "reasons": reasons})
	if rr := hs.postChat(chatPath, body, "application/json", csrf, c); rr.Code != 200 {
		t.Fatalf("reasons only (%d bytes): status %d", len(body), rr.Code)
	}
	// With answers too the decision is refused (answers with a reject), but
	// by validation, not by the body limit.
	body = decideBody("task-1", map[string]any{"decisions": decisions, "reasons": reasons,
		"answers": [][]string{{strings.Repeat("<", 8192)}}})
	if rr := hs.postChat(chatPath, body, "application/json", csrf, c); rr.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("with answers (%d bytes): 413", len(body))
	}
}

// TestChat_Decide_ForbiddenCopy checks that a 403 from the read-back says the
// user lacks kagent access, unlike the CSRF 403.
func TestChat_Decide_ForbiddenCopy(t *testing.T) {
	hs := newHarness(t, true)
	hs.hist.pausedErr = history.ErrForbidden
	c := hs.login(t)
	rr := hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 403 || strings.TrimSpace(rr.Body.String()) != "You don't have kagent access on this cluster" {
		t.Fatalf("status %d body %q", rr.Code, rr.Body.String())
	}
	rr = hs.postChat(chatPath, decideBody("task-1", approveBoth), "application/json", "wrong", c)
	if rr.Code != 403 || strings.TrimSpace(rr.Body.String()) != "invalid CSRF token" {
		t.Fatalf("csrf: status %d body %q", rr.Code, rr.Body.String())
	}
}

func TestChat_Decide_AnswersWithReject(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	hs.hist.paused = &a2a.Pause{Items: append(askPause().Items, testPause().Items[0])}
	c := hs.login(t)
	body := decideBody("task-1", map[string]any{"decisions": map[string]string{"call_ask": "approve", "call_del": "reject"},
		"answers": [][]string{{"prod"}, {"x"}}})
	if rr := hs.postChat(chatPath, body, "application/json", hs.csrfOf(t, c), c); rr.Code != 400 {
		t.Fatalf("status %d", rr.Code)
	}
	// Answers that don't match the questions are a 400 too.
	body = decideBody("task-1", map[string]any{"decisions": map[string]string{"call_ask": "approve", "call_del": "approve"},
		"answers": [][]string{{"prod"}}})
	if rr := hs.postChat(chatPath, body, "application/json", hs.csrfOf(t, c), c); rr.Code != 400 {
		t.Fatalf("mismatch: status %d", rr.Code)
	}
	wantNoDecision(t, hs, logs)
}

func TestChat_Decide_ReasonCappedInLog(t *testing.T) {
	hs := newHarness(t, true)
	logs := hs.logTo()
	hs.hist.paused = testPause()
	c := hs.login(t)
	// 900 runes in 1,000 bytes; a 500-byte cut would split an "é".
	reason := strings.Repeat("x", 399) + strings.Repeat("é", 100) + strings.Repeat("x", 401)
	body := decideBody("task-1", map[string]any{"decisions": map[string]string{"call_del": "reject", "call_scale": "approve"},
		"reasons": map[string]string{"call_del": reason}})
	rr := hs.postChat(chatPath, body, "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	if r := hs.ch.calls[0].resume; r.Choices["call_del"].Reason != reason {
		t.Fatal("reason not passed to Send in full")
	}
	recs := decisionLogs(t, logs.String())
	if len(recs) != 1 {
		t.Fatalf("records %d", len(recs))
	}
	items := recs[0]["items"].([]any)
	got := items[0].(map[string]any)
	if got["decision"] != "reject" || got["reason"] != string([]rune(reason)[:500]) {
		t.Fatalf("item %v", got)
	}
}

func TestChat_Rejects(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	csrf := hs.csrfOf(t, c)
	good := chatBody("hi", testCtxID)
	const p = "/clusters/site-1/c-abc12/chat"
	for _, tc := range []struct {
		name, path, body, ctype, csrf string
		cookie                        *http.Cookie
		want                          int
	}{
		{"no cookie", p, good, "application/json", csrf, nil, 401},
		{"bad cookie", p, good, "application/json", csrf, &http.Cookie{Name: "portal_session", Value: "bogus"}, 401},
		{"bad csrf", p, good, "application/json", "wrong", c, 403},
		{"no csrf", p, good, "application/json", "", c, 403},
		{"text/plain", p, good, "text/plain", csrf, c, 415},
		{"no content type", p, good, "", csrf, c, 415},
		{"text too long", p, chatBody(strings.Repeat("x", 8193), testCtxID), "application/json", csrf, c, 413},
		{"body too large", p, chatBody(strings.Repeat("x", 9300), testCtxID), "application/json", csrf, c, 413},
		{"whitespace", p, chatBody(" \n\t ", testCtxID), "application/json", csrf, c, 400},
		{"bad context id", p, chatBody("hi", "abc"), "application/json", csrf, c, 400},
		{"bad json", p, `{"text":`, "application/json", csrf, c, 400},
		{"unknown cluster", "/clusters/site-1/c-nope/chat", good, "application/json", csrf, c, 404},
		{"local", "/clusters/site-1/local/chat", good, "application/json", csrf, c, 404},
		{"unknown site", "/clusters/nosite/c-abc12/chat", good, "application/json", csrf, c, 404},
		{"disconnected", "/clusters/site-1/c-down1/chat", good, "application/json", csrf, c, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rr := hs.postChat(tc.path, tc.body, tc.ctype, tc.csrf, tc.cookie); rr.Code != tc.want {
				t.Fatalf("status %d, want %d", rr.Code, tc.want)
			}
		})
	}
	if n := hs.ch.count(); n != 0 {
		t.Fatalf("Send called %d times", n)
	}
}

// liveChat posts to a real server so the response streams.
func liveChat(t *testing.T, ctx context.Context, base string, hs harness, c *http.Cookie, text, contextID string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/clusters/site-1/c-abc12/chat", strings.NewReader(chatBody(text, contextID)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", hs.csrfOf(t, c))
	req.AddCookie(c)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func (hs harness) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		hs.srv.mu.Lock()
		n := len(hs.srv.replies)
		hs.srv.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("reply slot not freed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ctxN returns a valid context ID distinct for each n in 0..99.
func ctxN(n int) string {
	return fmt.Sprintf("123e4567-e89b-42d3-a456-4266141740%02d", n)
}

func TestChat_OneReplyPerConversation(t *testing.T) {
	hs := newHarness(t, true)
	ts := httptest.NewServer(hs.h)
	defer ts.Close()
	c1, c2 := hs.login(t), hs.login(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	x, y := ctxN(1), ctxN(2)
	first := liveChat(t, ctx, ts.URL, hs, c1, "block", x)
	defer first.Body.Close()
	if first.StatusCode != 200 {
		t.Fatalf("first %d", first.StatusCode)
	}
	waitFor(t, hs.ch.started, "first Send")

	same := liveChat(t, context.Background(), ts.URL, hs, c1, "hi", x)
	b, _ := io.ReadAll(same.Body)
	same.Body.Close()
	if same.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "already running in this conversation") {
		t.Fatalf("same conversation %d %q, want 429", same.StatusCode, b)
	}
	diff := liveChat(t, context.Background(), ts.URL, hs, c1, "hi", y)
	b, _ = io.ReadAll(diff.Body)
	diff.Body.Close()
	if diff.StatusCode != 200 || !strings.Contains(string(b), "event: done") {
		t.Fatalf("other conversation %d %q", diff.StatusCode, b)
	}
	other := liveChat(t, context.Background(), ts.URL, hs, c2, "hi", x)
	b, _ = io.ReadAll(other.Body)
	other.Body.Close()
	if other.StatusCode != 200 || !strings.Contains(string(b), "event: done") {
		t.Fatalf("other session %d %q", other.StatusCode, b)
	}
	if n := hs.ch.count(); n != 3 {
		t.Fatalf("Send calls %d, want 3", n)
	}
}

func TestChat_ReplyCapPerLogin(t *testing.T) {
	hs := newHarness(t, true)
	ts := httptest.NewServer(hs.h)
	defer ts.Close()
	c := hs.login(t)
	cancels := make([]context.CancelFunc, maxRepliesPerLogin)
	for i := range cancels {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancels[i] = cancel
		resp := liveChat(t, ctx, ts.URL, hs, c, "block", ctxN(i))
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("reply %d: %d", i, resp.StatusCode)
		}
		waitFor(t, hs.ch.started, "Send")
	}
	extra := liveChat(t, context.Background(), ts.URL, hs, c, "hi", ctxN(50))
	b, _ := io.ReadAll(extra.Body)
	extra.Body.Close()
	if extra.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "Too many replies are running") {
		t.Fatalf("over cap %d %q, want 429", extra.StatusCode, b)
	}

	cancels[0]()
	waitFor(t, hs.ch.ctxDone, "Send to see ctx.Done()")
	sess, _ := hs.store.Get(c.Value)
	deadline := time.Now().Add(5 * time.Second)
	for {
		hs.srv.mu.Lock()
		n := hs.srv.replies[sess.ID]
		hs.srv.mu.Unlock()
		if n == maxRepliesPerLogin-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("running replies %d, want %d", n, maxRepliesPerLogin-1)
		}
		time.Sleep(5 * time.Millisecond)
	}
	next := liveChat(t, context.Background(), ts.URL, hs, c, "hi", ctxN(51))
	next.Body.Close()
	if next.StatusCode != 200 {
		t.Fatalf("after one finished %d, want 200", next.StatusCode)
	}
}

func TestChat_CancelFreesSlot(t *testing.T) {
	hs := newHarness(t, true)
	ts := httptest.NewServer(hs.h)
	defer ts.Close()
	c := hs.login(t)
	ctx, cancel := context.WithCancel(context.Background())
	first := liveChat(t, ctx, ts.URL, hs, c, "block", testCtxID)
	waitFor(t, hs.ch.started, "first Send")
	cancel()
	first.Body.Close()
	waitFor(t, hs.ch.ctxDone, "Send to see ctx.Done()")
	hs.waitIdle(t)

	next := liveChat(t, context.Background(), ts.URL, hs, c, "hi", testCtxID)
	next.Body.Close()
	if next.StatusCode != 200 {
		t.Fatalf("after cancel %d, want 200", next.StatusCode)
	}
}

func TestChat_401KeepsSession(t *testing.T) {
	hs := newHarness(t, true)
	hs.ch.script = []chat.Out{{Type: "error", Data: chat.Error{Message: "Your session on site-1 has expired: log in again"}}}
	c := hs.login(t)
	rr := hs.postChat("/clusters/site-1/c-abc12/chat", chatBody("hi", testCtxID), "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "has expired") {
		t.Fatalf("status %d body %q", rr.Code, rr.Body.String())
	}
	if rr := hs.do("GET", "/home", nil, c); rr.Code != 200 {
		t.Fatalf("home after expired chat: %d", rr.Code)
	}
}

func TestWriteEvent_FramingSafe(t *testing.T) {
	var b strings.Builder
	if err := writeEvent(&b, chat.Out{Type: "answer", Data: chat.Answer{Text: "a\n\nevent: done\n<script>"}}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if !strings.HasPrefix(out, "event: answer\ndata: ") || !strings.HasSuffix(out, "\n\n") {
		t.Fatalf("framing %q", out)
	}
	if strings.Count(out, "data:") != 1 || strings.Count(out, "\n") != 3 || strings.Contains(out, "<") {
		t.Fatalf("unsafe output %q", out)
	}
	b.Reset()
	if err := writeEvent(&b, chat.Out{Type: "ping"}); err != nil || b.String() != ": ping\n\n" {
		t.Fatalf("ping %q %v", b.String(), err)
	}
}

var (
	ctxIDRe        = regexp.MustCompile(`data-context-id="([^"]+)"`)
	dataCSRFRe     = regexp.MustCompile(`data-csrf="([^"]+)"`)
	inlineScriptRe = regexp.MustCompile(`<script[^>]*>[^<]+</script>`)
)

func TestCluster_ReadyHasChatPanel(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady, Message: "kagent is ready"}
	c := hs.login(t)
	var ids []string
	for i := 0; i < 2; i++ {
		body := hs.do("GET", "/clusters/site-1/c-abc12", nil, c).Body.String()
		for _, want := range []string{`id="chat"`, `data-chat-url="/clusters/site-1/c-abc12/chat"`, `id="log"`, `<textarea id="msg" maxlength="8192"`,
			`id="send"`, `id="stop"`, `id="count"`, `<a class="btn btn-new" href="/clusters/site-1/c-abc12">`, `New conversation</a>`, `class="starter"`, `data-cluster-name="prod-east"`,
			`data-max-duration-ms="1800000"`, `<script src="/static/markdown.js" defer></script>`, `<script src="/static/convstatus.js" defer></script>`, `<script src="/static/chat.js" defer></script>`} {
			if !strings.Contains(body, want) {
				t.Fatalf("page missing %q", want)
			}
		}
		if m := dataCSRFRe.FindStringSubmatch(body); m == nil || m[1] != hs.csrfOf(t, c) {
			t.Fatalf("data-csrf %v", m)
		}
		m := ctxIDRe.FindStringSubmatch(body)
		if m == nil || !a2a.ValidUUID(m[1]) {
			t.Fatalf("context id %v", m)
		}
		ids = append(ids, m[1])
		if inlineScriptRe.MatchString(body) {
			t.Fatal("inline script content")
		}
		if strings.Contains(body, "kagent isn't available") {
			t.Fatal("ready page shows the unavailable card")
		}
		if strings.Index(body, "markdown.js") > strings.Index(body, "chat.js") {
			t.Fatal("markdown.js must load before chat.js")
		}
		if strings.Index(body, "convstatus.js") > strings.Index(body, "chat.js") {
			t.Fatal("convstatus.js must load before chat.js")
		}
	}
	if ids[0] == ids[1] {
		t.Fatal("context id reused across loads")
	}
}

func TestChatJS_NoInnerHTML(t *testing.T) {
	src, err := staticFS.ReadFile("static/chat.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "eval(", "document.write"} {
		if strings.Contains(string(src), bad) {
			t.Fatalf("chat.js contains %q", bad)
		}
	}
}

func failResult() auth.Result {
	return auth.Result{Sites: []auth.SiteResult{{Site: "site-1", Status: auth.StatusRejected}}}
}

func loginForm(user string) url.Values {
	return url.Values{"username": {user}, "password": {"pw-secret-value"}}
}

func TestLogin_UserLimit(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = failResult()
	for i := 0; i < 3; i++ {
		rr := hs.do("POST", "/login", loginForm("jdoe"), nil)
		if rr.Header().Get("Location") != "/?e=failed" {
			t.Fatalf("attempt %d: %q", i, rr.Header().Get("Location"))
		}
	}
	rr := hs.do("POST", "/login", loginForm("jdoe"), nil)
	if rr.Code != http.StatusSeeOther || !isLimited(rr) || hs.stub.calls() != 3 {
		t.Fatalf("4th: %d %q calls %d", rr.Code, rr.Header().Get("Location"), hs.stub.calls())
	}
	if !strings.Contains(hs.do("GET", "/?e=limited", nil, nil).Body.String(), "Too many login attempts; try again later") {
		t.Fatal("message missing")
	}
}

// isLimited reports whether rr redirects to the rate-limited login page with
// an unlock time.
func isLimited(rr *httptest.ResponseRecorder) bool {
	return limitedRe.MatchString(rr.Header().Get("Location"))
}

var limitedRe = regexp.MustCompile(`^/\?e=limited&until=\d+$`)

func TestLogin_LimitedShowsWait(t *testing.T) {
	hs := newHarness(t, true)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hs.srv.now = func() time.Time { return now }
	hs.srv.cfg.Login.AttemptWindow = 15 * time.Minute
	hs.srv.userLim = ratelimit.New(1, 15*time.Minute, hs.srv.now)
	hs.srv.ipLim = ratelimit.New(2, 15*time.Minute, hs.srv.now)
	hs.stub.result = failResult()
	hs.do("POST", "/login", loginForm("jdoe"), nil)

	page := func(loc string) string { return hs.do("GET", loc, nil, nil).Body.String() }
	now = now.Add(5*time.Minute + 29*time.Second)
	// Refused per user, but the attempt also used up the IP's limit, whose
	// window runs from now: the longer wait is the one that matters.
	rr := hs.do("POST", "/login", loginForm("jdoe"), nil)
	if !isLimited(rr) {
		t.Fatalf("location %q", rr.Header().Get("Location"))
	}
	loc := rr.Header().Get("Location")
	if !strings.Contains(page(loc), "Too many login attempts; try again in 15 minutes<") {
		t.Fatal("wait missing")
	}
	// A refused attempt does not extend the wait, and a refresh counts down.
	now = now.Add(28 * time.Second)
	if got := hs.do("POST", "/login", loginForm("jdoe"), nil).Header().Get("Location"); got != loc {
		t.Fatalf("wait moved: %q then %q", loc, got)
	}
	if !strings.Contains(page(loc), "try again in 14 minutes 33 seconds<") {
		t.Fatal("wait not counted down")
	}
	now = now.Add(15 * time.Minute)
	if !strings.Contains(page(loc), "Too many login attempts; you can try again now") {
		t.Fatal("elapsed wait")
	}
	for _, bad := range []string{"x", "", "99999999999", "9223372036854775807"} {
		if !strings.Contains(page("/?e=limited&until="+bad), "Too many login attempts; try again later") {
			t.Errorf("until=%q: no fallback", bad)
		}
	}
}

func TestWaitText(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Millisecond:             "1 second",
		59*time.Second + 1:           "1 minute",
		61 * time.Second:             "1 minute 1 second",
		2*time.Hour + 30*time.Second: "2 hours 30 seconds",
	} {
		if got := waitText(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

func TestLogin_UsernameCaseFolded(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = failResult()
	for _, u := range []string{"JDoe", "jdoe", " jdoe "} {
		hs.do("POST", "/login", loginForm(u), nil)
	}
	rr := hs.do("POST", "/login", loginForm("JDOE"), nil)
	if !isLimited(rr) || hs.stub.calls() != 3 {
		t.Fatalf("%q calls %d", rr.Header().Get("Location"), hs.stub.calls())
	}
}

func TestLogin_IPLimit(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = failResult()
	for i := 0; i < 20; i++ {
		hs.do("POST", "/login", loginForm("user"+strings.Repeat("x", i)), nil)
	}
	rr := hs.do("POST", "/login", loginForm("another"), nil)
	if !isLimited(rr) || hs.stub.calls() != 20 {
		t.Fatalf("%q calls %d", rr.Header().Get("Location"), hs.stub.calls())
	}
}

func TestLogin_SuccessResetsUser(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = failResult()
	hs.do("POST", "/login", loginForm("jdoe"), nil)
	hs.do("POST", "/login", loginForm("jdoe"), nil)
	hs.stub.result = okResult()
	if rr := hs.do("POST", "/login", loginForm("jdoe"), nil); rr.Header().Get("Location") != "/home" {
		t.Fatalf("success: %q", rr.Header().Get("Location"))
	}
	hs.stub.result = failResult()
	for i := 0; i < 3; i++ {
		if rr := hs.do("POST", "/login", loginForm("jdoe"), nil); rr.Header().Get("Location") != "/?e=failed" {
			t.Fatalf("after reset %d: %q", i, rr.Header().Get("Location"))
		}
	}
}

func TestLogin_UnavailableRefundsUserAttempt(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = auth.Result{Sites: []auth.SiteResult{{Site: "site-1", Status: auth.StatusUnavailable}, {Site: "site-2", Status: auth.StatusUnavailable}}}
	for i := 0; i < 5; i++ {
		if rr := hs.do("POST", "/login", loginForm("jdoe"), nil); rr.Header().Get("Location") != "/?e=unavailable" {
			t.Fatalf("%d: %q", i, rr.Header().Get("Location"))
		}
	}
	if hs.stub.calls() != 5 {
		t.Fatalf("calls %d", hs.stub.calls())
	}
}

func TestLogin_ParallelAttemptsCapped(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = failResult()
	hs.stub.delay = 50 * time.Millisecond
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hs.do("POST", "/login", loginForm("jdoe"), nil)
		}()
	}
	wg.Wait()
	if n := hs.stub.calls(); n > 3 {
		t.Fatalf("calls %d", n)
	}
}

func TestLogin_EmptyFieldsNotCounted(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = failResult()
	for i := 0; i < 10; i++ {
		hs.do("POST", "/login", url.Values{"username": {"jdoe"}}, nil)
	}
	for i := 0; i < 3; i++ {
		if rr := hs.do("POST", "/login", loginForm("jdoe"), nil); rr.Header().Get("Location") != "/?e=failed" {
			t.Fatalf("%d: %q", i, rr.Header().Get("Location"))
		}
	}
}

func TestLogin_RateLimitLogged(t *testing.T) {
	hs := newHarness(t, true)
	var buf syncBuf
	hs.srv.log = slog.New(slog.NewJSONHandler(&buf, nil))
	hs.stub.result = failResult()
	for i := 0; i < 4; i++ {
		hs.do("POST", "/login", loginForm("jdoe"), nil)
	}
	out := buf.String()
	if strings.Count(out, `"event":"login_rate_limited"`) != 1 || !strings.Contains(out, `"scope":"user"`) ||
		!strings.Contains(out, `"username":"jdoe"`) || !strings.Contains(out, `"ip":"192.0.2.1"`) {
		t.Fatalf("log: %s", out)
	}
	if strings.Contains(out, "pw-secret-value") {
		t.Fatal("password logged")
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRevoke_CallsLogoutPerSession(t *testing.T) {
	stub := &stubAuthn{}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	mk := func(name string) *session.Session {
		r := okResult()
		r.Sites[0].Token.Bearer = "bearer-" + name + ":SECRETVALUE"
		return &session.Session{Username: name, Principal: principal, Sites: r.Sites}
	}
	var ended []session.Ended
	for i := range 20 {
		ended = append(ended, session.Ended{Session: mk("user" + strings.Repeat("x", i)), Reason: "evicted"})
	}
	Revoke(context.Background(), stub, ended, log)
	if stub.logoutCalls != 20 || len(stub.logoutAll) != 20 {
		t.Fatalf("logout calls = %d", stub.logoutCalls)
	}
	for _, sites := range stub.logoutAll {
		if len(sites) != 3 {
			t.Fatalf("sites = %d", len(sites))
		}
	}
	out := buf.String()
	if strings.Count(out, `"event":"session_ended"`) != 20 || !strings.Contains(out, `"reason":"evicted"`) {
		t.Fatalf("log: %s", out)
	}
	if strings.Contains(out, "SECRETVALUE") || strings.Contains(out, "bearer-") {
		t.Fatalf("bearer leaked: %s", out)
	}
}

func TestLogin_ReloginEndsOldSession(t *testing.T) {
	hs := newHarness(t, true)
	first := hs.login(t)
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}}, first)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/home" {
		t.Fatalf("status %d", rr.Code)
	}
	if rr := hs.do("GET", "/home", nil, first); rr.Code == 200 {
		t.Fatal("old cookie still opens /home")
	}
	got := hs.store.Sweep()
	if len(got) != 1 || got[0].Session.ID != first.Value || got[0].Reason != "relogin" {
		t.Fatalf("sweep %+v", got)
	}
}

func (hs harness) doHdr(method, path string, form url.Values, cookie *http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	hs.h.ServeHTTP(rr, req)
	return rr
}

var coForm = url.Values{"username": {"jdoe"}, "password": {"pw"}}

func TestCrossOrigin_LoginBlocked(t *testing.T) {
	hs := newHarness(t, false)
	rr := hs.doHdr("POST", "/login", coForm, nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if rr.Code != http.StatusForbidden || hs.stub.loginCalls != 0 {
		t.Fatalf("status %d calls %d", rr.Code, hs.stub.loginCalls)
	}
	if !strings.Contains(rr.Body.String(), "cross-origin request blocked") {
		t.Fatalf("body %q", rr.Body.String())
	}
}

func TestCrossOrigin_OriginMismatchBlocked(t *testing.T) {
	hs := newHarness(t, false)
	rr := hs.doHdr("POST", "/logout", nil, nil, map[string]string{"Origin": "https://evil.example", "Host": "portal.example"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status %d", rr.Code)
	}
}

func TestCrossOrigin_SameOriginAllowed(t *testing.T) {
	hs := newHarness(t, false)
	rr := hs.doHdr("POST", "/login", coForm, nil, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/home" {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestCrossOrigin_NoHeadersAllowed(t *testing.T) {
	hs := newHarness(t, false)
	rr := hs.do("POST", "/login", coForm, nil)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/home" {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestCrossOrigin_GetUnaffected(t *testing.T) {
	hs := newHarness(t, false)
	c := hs.login(t)
	rr := hs.doHdr("GET", "/home", nil, c, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
}

func TestCrossOrigin_Logged(t *testing.T) {
	hs := newHarness(t, false)
	var buf syncBuf
	hs.srv.log = slog.New(slog.NewJSONHandler(&buf, nil))
	hs.doHdr("POST", "/login", coForm, nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	out := buf.String()
	if strings.Count(out, `"event":"cross_origin_blocked"`) != 1 || !strings.Contains(out, `"method":"POST"`) ||
		!strings.Contains(out, `"path":"/login"`) || !strings.Contains(out, `"ip":"192.0.2.1"`) || strings.Contains(out, `"pw"`) {
		t.Fatalf("log: %s", out)
	}
}

func allUnavailable(timeout bool) auth.Result {
	return auth.Result{Sites: []auth.SiteResult{
		{Site: "site-1", Status: auth.StatusUnavailable, Timeout: timeout},
		{Site: "site-2", Status: auth.StatusUnavailable}}}
}

// doCtx posts the login form with the given request context and RemoteAddr
// ("" keeps httptest's default).
func (hs harness) doCtx(ctx context.Context, remote string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if remote != "" {
		req.RemoteAddr = remote
	}
	rr := httptest.NewRecorder()
	hs.h.ServeHTTP(rr, req)
	return rr
}

func TestLogin_ClientAbortNoRefund(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = allUnavailable(false)
	var cancel context.CancelFunc
	var loginCtxErrs []error
	hs.stub.onLogin = func(ctx context.Context) {
		cancel() // the client goes away while Rancher is being asked
		loginCtxErrs = append(loginCtxErrs, ctx.Err())
	}
	for i := 0; i < 3; i++ {
		ctx, c := context.WithCancel(context.Background())
		cancel = c
		hs.doCtx(ctx, "", loginForm("jdoe"))
		c()
	}
	for i, err := range loginCtxErrs {
		if err != nil {
			t.Fatalf("attempt %d: Login context cancelled with the request: %v", i, err)
		}
	}
	hs.stub.onLogin = nil
	rr := hs.do("POST", "/login", loginForm("jdoe"), nil)
	if !isLimited(rr) || hs.stub.calls() != 3 {
		t.Fatalf("4th: %q calls %d", rr.Header().Get("Location"), hs.stub.calls())
	}
}

func TestLogin_TimeoutNoRefund(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result = allUnavailable(true)
	for i := 0; i < 3; i++ {
		if rr := hs.do("POST", "/login", loginForm("jdoe"), nil); rr.Header().Get("Location") != "/?e=unavailable" {
			t.Fatalf("%d: %q", i, rr.Header().Get("Location"))
		}
	}
	rr := hs.do("POST", "/login", loginForm("jdoe"), nil)
	if !isLimited(rr) || hs.stub.calls() != 3 {
		t.Fatalf("4th: %q calls %d", rr.Header().Get("Location"), hs.stub.calls())
	}
}

func TestLogin_DomainFormsShareBucket(t *testing.T) {
	hs := newHarness(t, true)
	var buf syncBuf
	hs.srv.log = slog.New(slog.NewJSONHandler(&buf, nil))
	hs.stub.result = failResult()
	for _, u := range []string{"jdoe", `CORP\jdoe`, "jdoe@corp.example"} {
		hs.do("POST", "/login", loginForm(u), nil)
	}
	for _, u := range []string{" JDoe ", `CORP\JDoe`, "JDOE@corp.example"} {
		rr := hs.do("POST", "/login", loginForm(u), nil)
		if !isLimited(rr) {
			t.Fatalf("%q: %q", u, rr.Header().Get("Location"))
		}
	}
	if hs.stub.calls() != 3 {
		t.Fatalf("calls %d", hs.stub.calls())
	}
	if strings.Count(buf.String(), `"username":"jdoe"`) != 3 {
		t.Fatalf("log should use the limiter key: %s", buf.String())
	}
}

func TestLogin_SuccessReleasesIP(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.ipLim = ratelimit.New(3, 15*time.Minute, hs.srv.now)
	for i := 0; i < 4; i++ {
		rr := hs.do("POST", "/login", loginForm(fmt.Sprintf("user%d", i)), nil)
		if rr.Header().Get("Location") != "/home" {
			t.Fatalf("login %d: %q", i, rr.Header().Get("Location"))
		}
	}
	// Failures still count against the IP.
	hs.stub.result = failResult()
	for i := 0; i < 3; i++ {
		hs.do("POST", "/login", loginForm(fmt.Sprintf("bad%d", i)), nil)
	}
	if rr := hs.do("POST", "/login", loginForm("bad9"), nil); !isLimited(rr) {
		t.Fatalf("after failures: %q", rr.Header().Get("Location"))
	}
}

func TestLogin_IPv6SharesSlash64(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.ipLim = ratelimit.New(2, 15*time.Minute, hs.srv.now)
	hs.stub.result = failResult()
	bg := context.Background()
	hs.doCtx(bg, "[2001:db8::1]:1234", loginForm("a"))
	hs.doCtx(bg, "[2001:db8::2]:1234", loginForm("b"))
	if rr := hs.doCtx(bg, "[2001:db8::ffff:1]:1234", loginForm("c")); !isLimited(rr) {
		t.Fatalf("same /64: %q", rr.Header().Get("Location"))
	}
	if rr := hs.doCtx(bg, "[2001:db8:0:1::1]:1234", loginForm("d")); rr.Header().Get("Location") != "/?e=failed" {
		t.Fatalf("other /64: %q", rr.Header().Get("Location"))
	}
	if rr := hs.doCtx(bg, "198.51.100.7:1234", loginForm("e")); rr.Header().Get("Location") != "/?e=failed" {
		t.Fatalf("ipv4: %q", rr.Header().Get("Location"))
	}
}

func TestLogout_RevokeSurvivesClientDisconnect(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	form := url.Values{"csrf": {csrfFrom(t, hs, c)}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", "/logout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(c)
	hs.h.ServeHTTP(httptest.NewRecorder(), req)
	if hs.stub.logoutCalls != 1 {
		t.Fatalf("logout calls %d", hs.stub.logoutCalls)
	}
	if err := hs.stub.logoutCtxErr; err != nil {
		t.Fatalf("logout context cancelled with the request: %v", err)
	}
	if dl := hs.stub.logoutDeadline; !hs.stub.logoutHasDL || time.Until(dl) > 30*time.Second {
		t.Fatalf("logout context deadline %v %v", dl, hs.stub.logoutHasDL)
	}
}

func TestDiagnostics_Gone(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	if rr := hs.do("GET", "/diagnostics", nil, c); rr.Code != http.StatusNotFound {
		t.Fatalf("status %d", rr.Code)
	}
	if body := hs.do("GET", "/home", nil, c).Body.String(); strings.Contains(body, "/diagnostics") {
		t.Fatal("home still links to diagnostics")
	}
}

func TestLogin_ShowsUIConfig(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.ui.Set(config.UIConfig{Banner: "Maintenance <b>Sat</b>", BannerLevel: "warning",
		LoginHelp: "See https://wiki.example/x\n\nMail ops@example.com", SupportEmail: "platform@example.com"})
	body := hs.do("GET", "/", nil, nil).Body.String()
	for _, want := range []string{"banner-warning", "Maintenance &lt;b&gt;Sat&lt;/b&gt;", `href="https://wiki.example/x"`,
		`href="mailto:ops@example.com"`, `Need help? <a href="mailto:platform@example.com">Send us an email!</a>`, "Sign in", "AI assistant for Rancher-managed clusters"} {
		if !strings.Contains(body, want) {
			t.Errorf("login missing %q", want)
		}
	}
	if strings.Contains(body, "chat test") || strings.Contains(body, "Contact your platform team") {
		t.Fatal("test-harness tag or fallback footer rendered")
	}
}

var bannerClassRe = regexp.MustCompile(`class="[^"]*\bbanner\b`)

func TestLogin_NoUIConfig(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/", nil, nil).Body.String()
	if bannerClassRe.MatchString(body) {
		t.Fatal("banner rendered without config")
	}
	if !strings.Contains(body, "Need help? Contact your platform team.") {
		t.Fatal("fallback footer missing")
	}
	if strings.Contains(body, "Your session has expired") {
		t.Fatal("expired notice without ?expired=1")
	}
}

func TestIndex_ExpiredNotice(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/?expired=1", nil, nil).Body.String()
	if !strings.Contains(body, "Your session has expired. Please sign in again.") {
		t.Fatal("expired notice missing")
	}
}

func TestLogout_PartialRevoke(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.failRevoke = true
	c := hs.login(t)
	body := hs.do("POST", "/logout", url.Values{"csrf": {csrfFrom(t, hs, c)}}, c).Body.String()
	if !strings.Contains(body, "Some sessions couldn") || !strings.Contains(body, "be closed and will expire on their own.") {
		t.Fatalf("partial revoke line missing: %s", body)
	}
}

func TestPages_NoInlineStyleOrScript(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.ui.Set(config.UIConfig{Banner: "b", BannerLevel: "info", LoginHelp: "h", SupportEmail: "p@example.com"})
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady, Message: "kagent is ready"}
	pages := []string{hs.do("GET", "/", nil, nil).Body.String(), hs.do("GET", "/?expired=1", nil, nil).Body.String()}
	c := hs.login(t)
	pages = append(pages, hs.do("GET", "/home", nil, c).Body.String(), hs.do("GET", "/clusters/site-1/c-abc12", nil, c).Body.String())
	pages = append(pages, hs.do("POST", "/logout", url.Values{"csrf": {hs.csrfOf(t, c)}}, c).Body.String())
	for i, body := range pages {
		if strings.Contains(body, "style=") || inlineScriptRe.MatchString(body) || strings.Contains(body, "<style") {
			t.Fatalf("page %d has inline style or script", i)
		}
	}
}

func TestShell_UserMenu(t *testing.T) {
	hs := newHarness(t, true)
	hs.srv.ui.Set(config.UIConfig{SupportEmail: "platform@example.com"})
	c := hs.login(t)
	body := hs.do("GET", "/home", nil, c).Body.String()
	for _, want := range []string{"kagent portal", `<details class="user-menu">`, "jdoe", `Need help? <a href="mailto:platform@example.com">Send us an email!</a>`, "v-test",
		`action="/logout"`, `name="csrf" value="` + hs.csrfOf(t, c) + `"`, "Sign out"} {
		if !strings.Contains(body, want) {
			t.Errorf("shell missing %q", want)
		}
	}
}

func TestHelpParagraphs(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want [][]Token
	}{
		{"", nil},
		{"a\n\nb", [][]Token{{{Text: "a"}}, {{Text: "b"}}}},
		{"a\nb\n\n\n  \nc", [][]Token{{{Text: "a\nb"}}, {{Text: "c"}}}},
		{"go to https://x.example/a?b=1.", [][]Token{{{Text: "go to "}, {Text: "https://x.example/a?b=1", Href: "https://x.example/a?b=1"}, {Text: "."}}}},
		{"(see http://x.example/p), ok", [][]Token{{{Text: "(see "}, {Text: "http://x.example/p", Href: "http://x.example/p"}, {Text: "), ok"}}}},
		{"javascript:alert(1)", [][]Token{{{Text: "javascript:alert(1)"}}}},
		{"x@y.example", [][]Token{{{Text: "x@y.example", Href: "mailto:x@y.example"}}}},
		{"mail ops@example.com.", [][]Token{{{Text: "mail "}, {Text: "ops@example.com", Href: "mailto:ops@example.com"}, {Text: "."}}}},
	} {
		if got := helpParagraphs(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("helpParagraphs(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

const (
	convA = "11111111-1111-4111-8111-111111111111"
	convB = "22222222-2222-4222-8222-222222222222"
)

func (hs harness) logoutCount() int {
	hs.stub.mu.Lock()
	defer hs.stub.mu.Unlock()
	return hs.stub.logoutCalls
}

// waitLogout polls until the stub's Logout has been called n times.
func (hs harness) waitLogout(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for hs.logoutCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("logout calls %d, want %d", hs.logoutCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertExpired checks a 303 to /?expired=1 (with the cluster page as
// next=, so signing in again returns there) that clears the cookie, drops
// the session and revokes its tokens.
func (hs harness) assertExpired(t *testing.T, rr *httptest.ResponseRecorder, c *http.Cookie, before int) {
	t.Helper()
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/?expired=1&next=%2Fclusters%2Fsite-1%2Fc-abc12" {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
	cleared := false
	for _, ck := range rr.Result().Cookies() {
		cleared = cleared || (ck.Name == cookieName && ck.Value == "" && ck.MaxAge < 0)
	}
	if !cleared {
		t.Fatalf("cookie not cleared: %q", rr.Header().Get("Set-Cookie"))
	}
	if n := hs.store.Len(); n != before-1 {
		t.Fatalf("store len %d, want %d", n, before-1)
	}
	if _, ok := hs.store.Get(c.Value); ok {
		t.Fatal("session still present")
	}
	hs.waitLogout(t, 1)
}

func TestCluster_Unavailable(t *testing.T) {
	for _, oc := range []clusters.Outcome{clusters.OutcomeNoAccess, clusters.OutcomeNotInstalled, clusters.OutcomeNotRunning,
		clusters.OutcomeUnreachable, clusters.OutcomeDenied, clusters.OutcomeBadCard, clusters.OutcomeUnexpected, clusters.OutcomeCheckFailed} {
		t.Run(string(oc), func(t *testing.T) {
			hs := newHarness(t, true)
			hs.srv.ui.Set(config.UIConfig{SupportEmail: "platform@example.com"})
			hs.cl.check = clusters.CheckResult{Outcome: oc, Message: "Unexpected response (HTTP 500)", SSARReason: "SSAR said no", Error: "HTTP 500"}
			c := hs.login(t)
			rr := hs.do("GET", "/clusters/site-1/c-abc12", nil, c)
			body := rr.Body.String()
			if rr.Code != 200 {
				t.Fatalf("status %d", rr.Code)
			}
			for _, want := range []string{"kagent isn't available on this cluster",
				"It may not be installed, may not be running, or your account may not have access to it.",
				`<a href="mailto:platform@example.com">Email the platform team</a> for help.`,
				"Reference: " + string(oc) + " · prod-east", ">Back to clusters</a>", `href="/home"`} {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %q", want)
				}
			}
			for _, bad := range []string{"SSAR", "HTTP", `id="chat"`, "chat.js"} {
				if strings.Contains(body, bad) {
					t.Errorf("body contains %q", bad)
				}
			}
			if n := hs.hist.callCount(); n != 0 {
				t.Fatalf("history called %d times", n)
			}
		})
	}
}

func TestCluster_UnavailableNoSupportEmail(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeNotInstalled}
	c := hs.login(t)
	body := hs.do("GET", "/clusters/site-1/c-abc12", nil, c).Body.String()
	if !strings.Contains(body, "Contact your platform team.") || strings.Contains(body, "Email the platform team") {
		t.Fatal("fallback contact line wrong")
	}
}

func TestCluster_ExpiredEndsSession(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeExpired}
	c := hs.login(t)
	before := hs.store.Len()
	rr := hs.do("GET", "/clusters/site-1/c-abc12", nil, c)
	hs.assertExpired(t, rr, c, before)
	if n := hs.hist.callCount(); n != 0 {
		t.Fatalf("history called %d times", n)
	}
}

func TestCluster_ReadyRendersSidebar(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	upd := time.Date(2026, 11, 20, 10, 30, 0, 0, time.UTC)
	hs.hist.convs = []history.Conversation{{ID: convA, Title: "Pods <not> ready", Updated: upd}, {ID: convB, Title: "Ingress 502"}}
	c := hs.login(t)

	body := hs.do("GET", "/clusters/site-1/c-abc12?c="+convB, nil, c).Body.String()
	for _, want := range []string{`<ul id="convs">`, "Everyone who can use kagent on this cluster sees these conversations.",
		`<a href="?c=` + convA + `" data-updated="2026-11-20T10:30:00Z" data-id="` + convA + `">Pods &lt;not&gt; ready</a>`,
		`<a href="?c=` + convB + `" data-updated="" data-id="` + convB + `" aria-current="page">Ingress 502</a>`,
		`data-transcript-url="/clusters/site-1/c-abc12/conversations/` + convB + `"`,
		`data-context-id="` + convB + `"`, `id="sidebar-toggle"`, `<li aria-current="page">prod-east</li>`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, `class="starter"`) {
		t.Fatal("starter questions shown on a resumed conversation")
	}
	if strings.Contains(body, `class="site-footer"`) {
		t.Fatal("chat page has the site footer; its feedback link is in the sidebar")
	}
	if strings.Count(body, `aria-current="page"`) != 2 { // crumb + current conversation
		t.Fatalf("aria-current count %d", strings.Count(body, `aria-current="page"`))
	}

	body = hs.do("GET", "/clusters/site-1/c-abc12", nil, c).Body.String()
	if strings.Contains(body, "data-transcript-url") {
		t.Fatal("transcript url without ?c=")
	}
	if m := ctxIDRe.FindStringSubmatch(body); m == nil || !a2a.ValidUUID(m[1]) || m[1] == convA || m[1] == convB {
		t.Fatalf("context id %v", m)
	}
	if n := hs.hist.callCount(); n != 2 {
		t.Fatalf("history calls %d", n)
	}
}

func TestCluster_BadC(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	c := hs.login(t)
	for _, q := range []string{"?c=not-a-uuid", "?c=" + convA + "&c=" + convA, "?c="} {
		rr := hs.do("GET", "/clusters/site-1/c-abc12"+q, nil, c)
		if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/clusters/site-1/c-abc12" {
			t.Fatalf("%s: status %d location %q", q, rr.Code, rr.Header().Get("Location"))
		}
	}
	if hs.cl.checkCalls != 0 {
		t.Fatalf("check calls %d", hs.cl.checkCalls)
	}
}

func TestCluster_HistoryForbidden(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.hist.listErr = history.ErrForbidden
	c := hs.login(t)
	body := hs.do("GET", "/clusters/site-1/c-abc12", nil, c).Body.String()
	if !strings.Contains(body, "Conversation history isn't available for your account") || !strings.Contains(body, `id="chat"`) {
		t.Fatal("forbidden notice or chat missing")
	}
	if strings.Contains(body, "Retry") {
		t.Fatal("retry link on forbidden")
	}
}

func TestCluster_HistoryFailed(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.hist.listErr = fmt.Errorf("boom")
	c := hs.login(t)
	body := hs.do("GET", "/clusters/site-1/c-abc12?c="+convA, nil, c).Body.String()
	for _, want := range []string{"Couldn't load conversation history", `href="/clusters/site-1/c-abc12?c=` + convA + `">Retry</a>`, `id="chat"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, "boom") {
		t.Fatal("error detail leaked")
	}
}

func TestCluster_HistoryExpired(t *testing.T) {
	hs := newHarness(t, true)
	hs.cl.check = clusters.CheckResult{Outcome: clusters.OutcomeReady}
	hs.hist.listErr = history.ErrExpired
	c := hs.login(t)
	before := hs.store.Len()
	rr := hs.do("GET", "/clusters/site-1/c-abc12", nil, c)
	hs.assertExpired(t, rr, c, before)
}

func TestTranscript_Endpoint(t *testing.T) {
	path := "/clusters/site-1/c-abc12/conversations/" + convA
	for _, tc := range []struct {
		name  string
		err   error
		want  int
		body  string
		ended bool
	}{
		{"ok", nil, 200, `"turns"`, false},
		{"not found", history.ErrNotFound, 404, `{"error":"not_found"}`, false},
		{"forbidden", history.ErrForbidden, 403, "", false},
		{"expired", history.ErrExpired, 401, "", true},
		{"other", fmt.Errorf("boom"), 502, `{"error":"failed"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := newHarness(t, true)
			hs.hist.trErr = tc.err
			c := hs.login(t)
			rr := hs.do("GET", path, nil, c)
			if rr.Code != tc.want || !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("status %d content-type %q", rr.Code, rr.Header().Get("Content-Type"))
			}
			if !strings.Contains(rr.Body.String(), tc.body) || strings.Contains(rr.Body.String(), "boom") {
				t.Fatalf("body %q", rr.Body.String())
			}
			if _, ok := hs.store.Get(c.Value); ok == tc.ended {
				t.Fatalf("session present %v", ok)
			}
			if tc.ended {
				hs.waitLogout(t, 1)
			}
			hs.hist.mu.Lock()
			calls := slices.Clone(hs.hist.calls)
			hs.hist.mu.Unlock()
			if !reflect.DeepEqual(calls, []string{"transcript:" + convA}) {
				t.Fatalf("history calls %v", calls)
			}
			if hs.cl.checkCalls != 0 {
				t.Fatalf("check calls %d", hs.cl.checkCalls)
			}
		})
	}
}

func TestTranscript_Rejects(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	for _, tc := range []struct {
		name, path string
		cookie     *http.Cookie
		want       int
	}{
		{"no session", "/clusters/site-1/c-abc12/conversations/" + convA, nil, 401},
		{"bad cid", "/clusters/site-1/c-abc12/conversations/not-a-uuid", c, 404},
		{"unknown cluster", "/clusters/site-1/c-nope/conversations/" + convA, c, 404},
	} {
		rr := hs.do("GET", tc.path, nil, tc.cookie)
		if rr.Code != tc.want || !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("%s: status %d content-type %q", tc.name, rr.Code, rr.Header().Get("Content-Type"))
		}
	}
	if n := hs.hist.callCount(); n != 0 {
		t.Fatalf("history called %d times", n)
	}
}

func TestStatus_Endpoint(t *testing.T) {
	path := "/clusters/site-1/c-abc12/status?ids=" + convA + "," + convB
	for _, tc := range []struct {
		name  string
		err   error
		want  int
		body  string
		ended bool
	}{
		{"ok", nil, 200, `"` + convA + `":"working"`, false},
		{"forbidden", history.ErrForbidden, 403, `{"error":"forbidden"}`, false},
		{"expired", history.ErrExpired, 401, `{"error":"expired"}`, true},
		{"other", fmt.Errorf("boom"), 502, `{"error":"failed"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := newHarness(t, true)
			hs.hist.status = map[string]string{convA: "working", convB: "completed"}
			hs.hist.statusErr = tc.err
			c := hs.login(t)
			rr := hs.do("GET", path, nil, c)
			if rr.Code != tc.want || !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("status %d content-type %q", rr.Code, rr.Header().Get("Content-Type"))
			}
			if !strings.Contains(rr.Body.String(), tc.body) || strings.Contains(rr.Body.String(), "boom") {
				t.Fatalf("body %q", rr.Body.String())
			}
			if _, ok := hs.store.Get(c.Value); ok == tc.ended {
				t.Fatalf("session present %v", ok)
			}
			if tc.ended {
				hs.waitLogout(t, 1)
			}
			hs.hist.mu.Lock()
			calls := slices.Clone(hs.hist.calls)
			hs.hist.mu.Unlock()
			if !reflect.DeepEqual(calls, []string{"status:" + convA + "," + convB}) {
				t.Fatalf("history calls %v", calls)
			}
			if hs.cl.checkCalls != 0 {
				t.Fatalf("check calls %d", hs.cl.checkCalls)
			}
		})
	}
}

func TestStatus_Rejects(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	base := "/clusters/site-1/c-abc12/status"
	var eleven []string
	for i := 0; i < 11; i++ {
		eleven = append(eleven, fmt.Sprintf("00000000-0000-4000-8000-%012d", i))
	}
	for _, tc := range []struct {
		name, path string
		cookie     *http.Cookie
		want       int
	}{
		{"no session", base + "?ids=" + convA, nil, 401},
		{"ids missing", base, c, 400},
		{"ids empty", base + "?ids=", c, 400},
		{"non-uuid", base + "?ids=not-a-uuid", c, 400},
		{"too many", base + "?ids=" + strings.Join(eleven, ","), c, 400},
		{"duplicate", base + "?ids=" + convA + "," + convA, c, 400},
		{"trailing comma", base + "?ids=" + convA + ",", c, 400},
		{"unknown cluster", "/clusters/site-1/c-nope/status?ids=" + convA, c, 404},
		{"bad agent", base + "?agent=../x&ids=" + convA, c, 404},
	} {
		rr := hs.do("GET", tc.path, nil, tc.cookie)
		if rr.Code != tc.want || !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("%s: status %d content-type %q", tc.name, rr.Code, rr.Header().Get("Content-Type"))
		}
		if tc.want == 400 && !strings.Contains(rr.Body.String(), `{"error":"bad_request"}`) {
			t.Fatalf("%s: body %q", tc.name, rr.Body.String())
		}
	}
	if n := hs.hist.callCount(); n != 0 {
		t.Fatalf("history called %d times", n)
	}
}

func TestChat_ExpiredCodeEndsSession(t *testing.T) {
	hs := newHarness(t, true)
	hs.ch.script = []chat.Out{{Type: "error", Data: chat.Error{Message: "Your session has expired", Code: "expired"}}}
	c := hs.login(t)
	rr := hs.postChat("/clusters/site-1/c-abc12/chat", chatBody("hi", testCtxID), "application/json", hs.csrfOf(t, c), c)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"code":"expired"`) || !strings.Contains(rr.Body.String(), "event: done") {
		t.Fatalf("status %d body %q", rr.Code, rr.Body.String())
	}
	if _, ok := hs.store.Get(c.Value); ok {
		t.Fatal("session still present")
	}
	hs.waitLogout(t, 1)
	time.Sleep(20 * time.Millisecond)
	if n := hs.logoutCount(); n != 1 {
		t.Fatalf("logout calls %d", n)
	}
}

func TestLogin_UsernamePlaceholder(t *testing.T) {
	empty, custom := "", "opsuser"
	cases := map[string]struct {
		set  *string
		want string // "" means no placeholder attribute on the username input
	}{
		"default": {nil, `placeholder="adminxyz"`},
		"custom":  {&custom, `placeholder="opsuser"`},
		"none":    {&empty, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t, true)
			hs.srv.ui.Set(config.UIConfig{UsernamePlaceholder: tc.set})
			body := hs.do("GET", "/", nil, nil).Body.String()
			start := strings.Index(body, `<input id="username"`)
			if start < 0 {
				t.Fatal("no username input")
			}
			input := body[start : start+strings.Index(body[start:], ">")]
			if tc.want == "" {
				if strings.Contains(input, "placeholder") {
					t.Fatalf("unexpected placeholder: %s", input)
				}
			} else if !strings.Contains(input, tc.want) {
				t.Fatalf("username input %s lacks %s", input, tc.want)
			}
		})
	}
}

func TestGroupBySite(t *testing.T) {
	row := func(site, name string) clusters.Row {
		return clusters.Row{Site: site, Cluster: rancher.Cluster{ID: name, DisplayName: name}}
	}
	got := groupBySite([]clusters.Row{row("a", "1"), row("a", "2"), row("b", "3")})
	if len(got) != 2 || got[0].Site != "a" || len(got[0].Rows) != 2 || got[1].Site != "b" || len(got[1].Rows) != 1 {
		t.Fatalf("groups %+v", got)
	}
	if groupBySite(nil) != nil {
		t.Fatal("no rows must give no groups")
	}
}

func TestInitial(t *testing.T) {
	for in, want := range map[string]string{"jdoe": "J", "émile": "É", "": ""} {
		if got := initial(in); got != want {
			t.Errorf("initial(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatic_FontsCachedWithType(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("GET", "/static/fonts/atkinson-hyperlegible-next-latin-400-normal.woff2", nil, nil)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "font/woff2" {
		t.Fatalf("code %d type %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("font Cache-Control %q", cc)
	}
	if cc := hs.do("GET", "/static/style.css", nil, nil).Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("stylesheet Cache-Control %q", cc)
	}
}

func TestHome_GroupedBySite(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/home", nil, hs.login(t)).Body.String()
	if n := strings.Count(body, `<section class="site"`); n < 2 {
		t.Fatalf("site sections %d, want one per site", n)
	}
}

// The login page carries five rotating examples: the first visible, the rest
// hidden until login.js (served as JavaScript under the CSP) switches them.
func TestLogin_RotatingExamples(t *testing.T) {
	hs := newHarness(t, true)
	body := hs.do("GET", "/", nil, nil).Body.String()
	if n := strings.Count(body, `class="example-slide"`); n != 5 {
		t.Fatalf("got %d example slides, want 5", n)
	}
	if n := strings.Count(body, `class="example-slide" aria-hidden="true"`); n != 4 {
		t.Fatalf("got %d hidden slides, want 4", n)
	}
	for _, want := range []string{`data-interval-ms="8000"`, `<script src="/static/login.js" defer></script>`, "Why does my app keep restarting?"} {
		if !strings.Contains(body, want) {
			t.Errorf("login missing %q", want)
		}
	}
	if rr := hs.do("GET", "/static/login.js", nil, nil); rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("login.js %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
}
