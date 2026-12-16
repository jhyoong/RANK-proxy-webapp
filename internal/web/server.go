// Package web serves the portal UI: login form, cluster list, per-cluster
// kagent check with a chat panel and conversation history, and logout. The
// scripts are /static/login.js (rotates the login examples), /static/home.js
// (filters the cluster list as you type), /static/markdown.js and
// /static/chat.js, which streams one kagent reply at a time.
package web

import (
	"cmp"
	"context"
	"crypto/subtle"
	"embed"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jhyoong/RANK-proxy-webapp/internal/a2a"
	"github.com/jhyoong/RANK-proxy-webapp/internal/auth"
	"github.com/jhyoong/RANK-proxy-webapp/internal/clusters"
	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
	"github.com/jhyoong/RANK-proxy-webapp/internal/history"
	"github.com/jhyoong/RANK-proxy-webapp/internal/ratelimit"
	"github.com/jhyoong/RANK-proxy-webapp/internal/session"
)

const (
	cookieName  = "portal_session"
	maxFormSize = 4 << 10
	csp         = "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Authn is what the web layer needs from auth.Authenticator.
type Authn interface {
	Login(ctx context.Context, username, password string) auth.Result
	Logout(ctx context.Context, sites []auth.SiteResult) []auth.LogoutResult
}

// Clusters is what the web layer needs from clusters.Service.
type Clusters interface {
	List(ctx context.Context, sites []auth.SiteResult) *clusters.Listing
	Check(ctx context.Context, sites []auth.SiteResult, row clusters.Row, principal string, agent config.AgentRef) clusters.CheckResult
	Agents(ctx context.Context, sites []auth.SiteResult, row clusters.Row, current config.AgentRef) clusters.AgentList
}

// History is what the web layer needs from history.Service.
type History interface {
	List(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef) ([]history.Conversation, error)
	Transcript(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, id string) (history.Transcript, error)
	Paused(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, contextID, taskID string) (*a2a.Pause, error)
	Status(ctx context.Context, sites []auth.SiteResult, row clusters.Row, agent config.AgentRef, ids []string) (map[string]string, error)
}

type server struct {
	cfg     *config.Config
	authn   Authn
	cl      Clusters
	ch      Chat
	hist    History
	now     func() time.Time
	store   *session.Store
	version string
	log     *slog.Logger
	pages   map[string]*template.Template
	userLim *ratelimit.Limiter
	ipLim   *ratelimit.Limiter
	fbLim   *ratelimit.Limiter
	trusted []netip.Prefix
	ui      *config.LiveUI // the hot-reloaded ui section; read once per request

	mu       sync.Mutex
	replies  map[string]int  // session ID -> running chat replies (entry removed at 0)
	running  map[string]bool // sessID+"/"+contextID of conversations with a running reply
	deciding map[string]bool // site+"/"+cluster+"/"+taskID of decisions being sent
}

// New returns the portal's HTTP handler.
func New(cfg *config.Config, ui *config.LiveUI, a Authn, c Clusters, ch Chat, h History, store *session.Store, version string, log *slog.Logger) (http.Handler, error) {
	_, hd, err := build(cfg, ui, a, c, ch, h, store, version, log)
	return hd, err
}

func build(cfg *config.Config, ui *config.LiveUI, a Authn, c Clusters, ch Chat, h History, store *session.Store, version string, log *slog.Logger) (*server, http.Handler, error) {
	s := &server{cfg: cfg, ui: ui, authn: a, cl: c, ch: ch, hist: h, now: time.Now, store: store, version: version, log: log,
		pages: map[string]*template.Template{}, replies: map[string]int{}, running: map[string]bool{}, deciding: map[string]bool{}}
	for _, p := range cfg.Login.TrustedProxies {
		pf, err := netip.ParsePrefix(p)
		if err != nil {
			return nil, nil, err
		}
		s.trusted = append(s.trusted, pf)
	}
	s.userLim = ratelimit.New(cfg.Login.MaxAttemptsPerUser, cfg.Login.AttemptWindow, s.now)
	s.ipLim = ratelimit.New(cfg.Login.MaxAttemptsPerIP, cfg.Login.AttemptWindow, s.now)
	// Through a closure so a clock swapped in after build is used.
	s.fbLim = ratelimit.New(feedbackPerHour, time.Hour, func() time.Time { return s.now() })
	funcs := template.FuncMap{"principal": principalOf, "esc": url.PathEscape, "rfc3339": rfc3339, "rancherURL": s.rancherURL,
		"ratingLabels": func() []string { return ratingLabels }, "add": func(a, b int) int { return a + b },
		"feedbackLink": newFeedbackLink, "initial": initial}
	for _, p := range []string{"login", "home", "cluster", "loggedout", "feedback"} {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, nil, err
		}
		s.pages[p] = t
	}
	// The distroless image has no mime.types: name the font type here.
	if err := mime.AddExtensionType(".woff2", "font/woff2"); err != nil {
		return nil, nil, err
	}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /home", s.home)
	mux.HandleFunc("POST /clusters/refresh", s.refresh)
	mux.HandleFunc("GET /clusters/{site}/{id}", s.cluster)
	mux.HandleFunc("POST /clusters/{site}/{id}/chat", s.chat)
	mux.HandleFunc("GET /clusters/{site}/{id}/conversations/{cid}", s.transcript)
	mux.HandleFunc("GET /clusters/{site}/{id}/status", s.status)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /feedback", s.feedbackPage)
	mux.HandleFunc("POST /feedback", s.feedbackSubmit)
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.Handle("GET /static/", files)
	// Font files never change under the same name: let browsers keep them
	// instead of fetching ~50 KB on every page (other responses are no-store).
	mux.Handle("GET /static/fonts/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		files.ServeHTTP(w, r)
	}))
	// The tab icon: browsers ask for /favicon.ico whatever the page says.
	// Not a permanent redirect: ui.favicon_file can change while running.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		url, _ := faviconLink(s.ui.Get())
		http.Redirect(w, r, url, http.StatusFound)
	})
	// ui.logo_file and ui.favicon_file, swapped live. The page links them
	// with ?v=<hash>, so a changed image is a new URL and the old one can be cached.
	// Only a request whose ?v= is the current hash gets the long-lived cache
	// header; a stale or missing v still gets the current bytes but stays
	// no-store, so old URLs never cache new bytes.
	image := func(get func(config.UIConfig) ([]byte, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, sum := get(s.ui.Get())
			if len(b) == 0 {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			if v := r.URL.Query().Get("v"); v != "" && v == sum {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			_, _ = w.Write(b)
		}
	}
	mux.HandleFunc("GET /brand/logo.png", image(func(u config.UIConfig) ([]byte, string) { return u.Logo, u.LogoSum }))
	mux.HandleFunc("GET /brand/favicon.png", image(func(u config.UIConfig) ([]byte, string) { return u.Favicon, u.FaviconSum }))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(version + "\n")) })
	// Defence in depth on top of the per-form CSRF tokens: reject unsafe
	// cross-origin browser requests. Requests with no Sec-Fetch-Site or Origin
	// header (curl, tests) pass; safe methods always pass.
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.log.Warn("cross-origin request blocked", "event", "cross_origin_blocked",
			"method", r.Method, "path", r.URL.Path, "ip", clientIP(r, s.trusted).String())
		http.Error(w, "cross-origin request blocked", http.StatusForbidden)
	}))
	return s, securityHeaders(cop.Handler(mux), cfg.SecureCookies()), nil
}

// bodyReadTimeout bounds how long a client may take to send a request body.
// It is a var so tests can shorten it.
var bodyReadTimeout = 10 * time.Second

// logoutTimeout bounds token revocation on logout.
const logoutTimeout = 30 * time.Second

// setBodyDeadline sets a read deadline of bodyReadTimeout from now on the
// connection, so a slow client cannot hold the handler while sending a body.
// Socket deadlines use the wall clock, not s.now. Writers that don't support
// deadlines (httptest.ResponseRecorder) are ignored.
func (s *server) setBodyDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
}

func securityHeaders(next http.Handler, secure bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// rfc3339 formats t for a data-updated attribute; the zero time is "".
func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func principalOf(ids []string) string {
	for _, id := range ids {
		if strings.HasPrefix(id, "activedirectory_user://") {
			return id
		}
	}
	return ""
}

type pageData struct {
	Version  string
	UI       config.UIConfig
	Help     [][]Token // UI.LoginHelp split into paragraphs and links
	Expired  bool      // the login page shows the session-expired notice
	Error    string
	Username string
	Next     string // login form: the page to return to after signing in
	Session  *session.Session
	Logout   []auth.LogoutResult
	Listing  *clusters.Listing
	Rows     []clusters.Row
	Groups   []siteGroup // Rows split by site, for the cluster list
	Query    string
	// Cluster list: filter chips (logged-in sites in config order; empty
	// unless several sites are configured), the active chip, banner texts,
	// the shown row count and "N min ago" for the list's age.
	Sites       []string
	Site        string
	SiteNotices []string
	Count       int
	Row         clusters.Row
	Check       clusters.CheckResult
	// Cluster page: the sidebar's conversations, why they are missing
	// ("unavailable" or "failed"), the open conversation (?c=), the chat's
	// A2A context (Current, or a fresh UUID), the textarea cap and the
	// reply cap in milliseconds.
	Conversations []history.Conversation
	HistoryError  string
	Current       string
	ContextID     string
	MaxMessage    int
	MaxDurationMS int64
	// Cluster page: the agent the page is open on, its picker label, the
	// query that selects it ("" for the default, else "agent=ns/name"), the
	// picker's entries and the page for the default agent.
	Agent        config.AgentRef
	AgentLabel   string
	AgentQuery   template.URL // built from a validated AgentRef only
	Agents       []agentOption
	DefaultAgent string
	PageHref     string // this page: agent and open conversation
	// Feedback page: the form's values, or Sent for the thanks card.
	Feedback feedbackForm
	// Path is the request's path and query (the chat strip's page).
	// FeedbackFrom is the from= of the footer and user-menu feedback links:
	// Path, except on the feedback page, where it is the page the user came
	// from (so the links never nest the feedback page's own URL).
	Path         string
	FeedbackFrom string
	// LogoURL is the ui.logo_file image, or "" for the built-in mark.
	LogoURL string
	// FaviconURL and FaviconType: the ui.favicon_file image, or the built-in SVG.
	FaviconURL  string
	FaviconType string
}

func faviconLink(ui config.UIConfig) (url, typ string) {
	if ui.FaviconSum != "" {
		return "/brand/favicon.png?v=" + ui.FaviconSum, "image/png"
	}
	return "/static/favicon.svg", "image/svg+xml"
}

func (s *server) render(w http.ResponseWriter, r *http.Request, code int, page string, d pageData) {
	d.Path = r.URL.RequestURI()
	d.FeedbackFrom = d.Path
	if page == "feedback" {
		d.FeedbackFrom = d.Feedback.From
	}
	d.Version = s.version
	ui := s.ui.Get()
	d.UI = ui
	d.LogoURL = ""
	if ui.LogoSum != "" {
		d.LogoURL = "/brand/logo.png?v=" + ui.LogoSum
	}
	d.FaviconURL, d.FaviconType = faviconLink(ui)
	d.Help = helpParagraphs(ui.LoginHelp)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := s.pages[page].ExecuteTemplate(w, page+".html", d); err != nil {
		s.log.Error("render failed", "page", page, "err", err)
	}
}

func (s *server) current(r *http.Request) (*session.Session, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil, false
	}
	return s.store.Get(c.Value)
}

func (s *server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode,
	})
}

// loginErrors maps the ?e= code set after a failed login to its message.
// Unknown codes are ignored.
var loginErrors = map[string]string{
	"failed":      "Login failed",
	"unavailable": "Rancher is unavailable, try again later",
	"badresponse": "Unexpected response from Rancher; see the portal logs",
	"limited":     "Too many login attempts; try again later",
}

// limitedMessage is the rate-limit error for the ?until= unlock time (Unix
// seconds) set by redirectLimited. A missing or implausible time, such as one
// from an edited link, gives the plain loginErrors message.
func (s *server) limitedMessage(until string) string {
	sec, err := strconv.ParseInt(until, 10, 64)
	now, window := s.now(), s.cfg.Login.AttemptWindow
	if err != nil || sec > now.Add(window+time.Second).Unix() {
		return loginErrors["limited"]
	}
	left := time.Unix(sec, 0).Sub(now)
	if left <= 0 {
		return "Too many login attempts; you can try again now"
	}
	return "Too many login attempts; try again in " + waitText(min(left, window))
}

// waitText writes d in words, rounded up to a whole second: "14 minutes 32
// seconds". Zero parts are left out.
func waitText(d time.Duration) string {
	secs := int64((d + time.Second - 1) / time.Second)
	var parts []string
	for _, p := range []struct {
		n    int64
		unit string
	}{{secs / 3600, "hour"}, {secs / 60 % 60, "minute"}, {secs % 60, "second"}} {
		switch {
		case p.n == 1:
			parts = append(parts, "1 "+p.unit)
		case p.n > 1:
			parts = append(parts, strconv.FormatInt(p.n, 10)+" "+p.unit+"s")
		}
	}
	return strings.Join(parts, " ")
}

// redirectLimited sends a rate-limited login back to the login page with the
// time it may be retried. Both limits must have cleared by then, so the longer
// wait counts; the extra second rounds up, as a limit clears only after its
// window has fully passed.
func (s *server) redirectLimited(w http.ResponseWriter, r *http.Request, ipKey, userKey, next string) {
	wait := max(s.ipLim.Wait(ipKey), s.userLim.Wait(userKey))
	until := strconv.FormatInt(s.now().Add(wait).Unix()+1, 10)
	http.Redirect(w, r, loginURL(url.Values{"e": {"limited"}, "until": {until}}, next), http.StatusSeeOther)
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	next := safeNext(q.Get("next"))
	if _, ok := s.current(r); ok {
		http.Redirect(w, r, cmp.Or(next, "/home"), http.StatusSeeOther)
		return
	}
	msg := loginErrors[q.Get("e")]
	if q.Get("e") == "limited" {
		msg = s.limitedMessage(q.Get("until"))
	}
	s.render(w, r, http.StatusOK, "login", pageData{Error: msg, Expired: q.Get("expired") == "1", Next: next})
}

// failureCode picks the ?e= code for a failed login.
func failureCode(res auth.Result) string {
	allDown := len(res.Sites) > 0
	for _, st := range res.Sites {
		if st.Status == auth.StatusBadResponse {
			return "badresponse"
		}
		if st.Status != auth.StatusUnavailable {
			allDown = false
		}
	}
	if allDown {
		return "unavailable"
	}
	return "failed"
}

// anyTimeout reports whether any site's login timed out.
func anyTimeout(res auth.Result) bool {
	for _, st := range res.Sites {
		if st.Timeout {
			return true
		}
	}
	return false
}

// ipLimitKey is the per-IP limiter key: the address for IPv4, the /64 for
// IPv6 (one host usually holds a whole /64, so per-address buckets are free
// to rotate through).
func ipLimitKey(ip netip.Addr) string {
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	s.setBodyDeadline(w)
	r.Body = http.MaxBytesReader(w, r.Body, maxFormSize)
	if err := r.ParseForm(); err != nil {
		s.render(w, r, http.StatusBadRequest, "login", pageData{Error: "Request too large"})
		return
	}
	username := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")
	next := safeNext(r.PostForm.Get("next"))
	if username == "" || password == "" {
		s.render(w, r, http.StatusBadRequest, "login", pageData{Error: "Enter username and password", Username: username, Next: next})
		return
	}
	// Count the attempt before calling Rancher so parallel requests cannot
	// exceed the limit. The IP is checked first so a blocked IP cannot burn
	// a victim's per-user attempts.
	ip := clientIP(r, s.trusted)
	ipKey := ipLimitKey(ip)
	key := session.UserKey(username)
	if !s.ipLim.Reserve(ipKey) {
		s.log.Warn("login rate limited", "event", "login_rate_limited", "username", key, "ip", ip.String(), "scope", "ip")
		s.redirectLimited(w, r, ipKey, key, next)
		return
	}
	if !s.userLim.Reserve(key) {
		s.log.Warn("login rate limited", "event", "login_rate_limited", "username", key, "ip", ip.String(), "scope", "user")
		s.redirectLimited(w, r, ipKey, key, next)
		return
	}
	// A client that hangs up must not cancel the Rancher call: AD may already
	// have counted the bind, so the attempt has to stay counted. The per-site
	// login.timeout still bounds the call.
	res := s.authn.Login(context.WithoutCancel(r.Context()), username, password)
	if res.OK {
		// A success proves the caller is not guessing.
		s.userLim.Reset(key)
		s.ipLim.Release(ipKey)
	} else {
		code := failureCode(res)
		// Give the attempt back only when Rancher was plainly unreachable: not
		// after a timeout (the bind may have reached AD) and not when the
		// client went away mid-call.
		if code == "unavailable" && !anyTimeout(res) && r.Context().Err() == nil {
			s.userLim.Release(key)
		}
		// POST-redirect-GET: a browser refresh must not re-send the password
		// (each resubmit would be another AD attempt).
		http.Redirect(w, r, loginURL(url.Values{"e": {code}}, next), http.StatusSeeOther)
		return
	}
	if old, ok := s.current(r); ok {
		s.store.End(old.ID, "relogin")
	}
	sess := s.store.Create(session.Session{Username: username, Principal: res.PrincipalID, Sites: res.Sites, Warnings: res.Warnings})
	s.setCookie(w, sess.ID, 0)
	http.Redirect(w, r, cmp.Or(next, "/home"), http.StatusSeeOther)
}

// listing returns the session's cached cluster list, refetching it when
// missing or older than clusters.cache_ttl.
func (s *server) listing(r *http.Request, sess *session.Session) *clusters.Listing {
	if l := sess.Clusters; l != nil && s.now().Sub(l.Fetched) < s.cfg.Clusters.CacheTTL {
		return l
	}
	l := s.cl.List(r.Context(), sess.Sites)
	// A cancelled request's result may be partial; use it for this response only.
	if r.Context().Err() == nil {
		s.store.SetClusters(sess.ID, l)
	}
	return l
}

// siteNotices explains, in end-user words, why a site's clusters are missing.
func siteNotices(sites []auth.SiteResult, l *clusters.Listing) []string {
	var out []string
	for _, st := range sites {
		switch st.Status {
		case auth.StatusUnavailable, auth.StatusBadResponse:
			out = append(out, st.Site+" couldn't be reached when you signed in. Its clusters aren't shown. Sign in again to retry.")
		case auth.StatusRejected:
			out = append(out, st.Site+" didn't accept your sign-in. Its clusters aren't shown.")
		}
	}
	if l != nil {
		for _, sl := range l.Sites {
			if sl.Status == "error" {
				out = append(out, "Couldn't load clusters from "+sl.Site+". Try Refresh.")
			}
		}
	}
	return out
}

// initial is the first letter of a username, upper-cased, for the avatar.
func initial(name string) string {
	for _, r := range name {
		return strings.ToUpper(string(r))
	}
	return ""
}

// siteGroup is one site's clusters on the cluster list.
type siteGroup struct {
	Site string
	Rows []clusters.Row
}

// groupBySite splits rows into runs of the same site, keeping their order
// (the listing keeps each site's rows together, in config order).
func groupBySite(rows []clusters.Row) []siteGroup {
	var gs []siteGroup
	for _, r := range rows {
		if n := len(gs); n > 0 && gs[n-1].Site == r.Site {
			gs[n-1].Rows = append(gs[n-1].Rows, r)
			continue
		}
		gs = append(gs, siteGroup{Site: r.Site, Rows: []clusters.Row{r}})
	}
	return gs
}

// rancherURL is the Rancher dashboard link for a cluster on a site, or "" when
// the site has no URL configured.
func (s *server) rancherURL(site, id string) string {
	for _, cs := range s.cfg.Sites {
		if cs.Name == site && cs.URL != "" {
			return cs.URL + "/dashboard/c/" + url.PathEscape(id) + "/explorer"
		}
	}
	return ""
}

func (s *server) home(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		s.toLogin(w, r)
		return
	}
	l := s.listing(r, sess)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	// Chips list the sites the user is logged in to; with one site there is
	// nothing to filter.
	var chips []string
	if len(s.cfg.Sites) > 1 {
		for _, cs := range s.cfg.Sites {
			for _, st := range sess.Sites {
				if st.Site == cs.Name && st.Status == auth.StatusOK {
					chips = append(chips, cs.Name)
				}
			}
		}
	}
	site := r.URL.Query().Get("site")
	if !slices.Contains(chips, site) {
		site = ""
	}
	rows := l.Filter(q)
	if site != "" {
		var in []clusters.Row
		for _, row := range rows {
			if row.Site == site {
				in = append(in, row)
			}
		}
		rows = in
	}
	s.render(w, r, http.StatusOK, "home", pageData{Session: sess, Listing: l, Rows: rows, Groups: groupBySite(rows), Query: q, Sites: chips, Site: site,
		SiteNotices: siteNotices(sess.Sites, l), Count: len(rows)})
}

func (s *server) refresh(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.setBodyDeadline(w)
	r.Body = http.MaxBytesReader(w, r.Body, maxFormSize)
	_ = r.ParseForm()
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(sess.CSRF)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	s.store.SetClusters(sess.ID, nil)
	http.Redirect(w, r, "/home", http.StatusSeeOther)
}

func (s *server) cluster(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		s.toLogin(w, r)
		return
	}
	page := "/clusters/" + url.PathEscape(r.PathValue("site")) + "/" + url.PathEscape(r.PathValue("id"))
	// A bad or repeated ?agent= falls back to the default agent, and a bad or
	// repeated ?c= is dropped, rather than shown as an error.
	agent, agentOK := s.agentParam(r)
	if !agentOK {
		http.Redirect(w, r, page, http.StatusSeeOther)
		return
	}
	aq := s.agentQuery(agent)
	cs, hasC := r.URL.Query()["c"]
	if hasC && (len(cs) != 1 || !a2a.ValidUUID(cs[0])) {
		http.Redirect(w, r, withQuery(page, aq), http.StatusSeeOther)
		return
	}
	row, found := s.listing(r, sess).Find(r.PathValue("site"), r.PathValue("id"))
	if !found {
		http.Error(w, "cluster not found", http.StatusNotFound)
		return
	}
	res := s.cl.Check(r.Context(), sess.Sites, row, sess.Principal, agent)
	if res.Outcome == clusters.OutcomeExpired {
		s.expireRedirect(w, r, sess)
		return
	}
	d := pageData{Session: sess, Row: row, Check: res, Agent: agent, AgentLabel: agent.Name, AgentQuery: template.URL(aq), DefaultAgent: page}
	if res.Outcome != clusters.OutcomeReady {
		s.render(w, r, http.StatusOK, "cluster", d)
		return
	}
	// The picker's list doesn't depend on the history, so read both at once.
	var agents clusters.AgentList
	agentsDone := make(chan struct{})
	go func() {
		defer close(agentsDone)
		agents = s.cl.Agents(r.Context(), sess.Sites, row, agent)
	}()
	convs, err := s.hist.List(r.Context(), sess.Sites, row, agent)
	<-agentsDone
	d.Agents, d.AgentLabel = agentOptions(page, agents.Agents, agent, s.cfg.Kagent.Default())
	switch {
	case errors.Is(err, history.ErrExpired):
		s.expireRedirect(w, r, sess)
		return
	case errors.Is(err, history.ErrForbidden):
		d.HistoryError = "unavailable"
	case errors.Is(err, history.ErrNotListed):
		// Shown as an empty list. kagent also answers 404 when its database
		// is down, so this list can't rule out ?c= below.
	case err != nil:
		s.log.Warn("conversation list failed", "event", "history_failed", "site", row.Site, "cluster", row.ID, "err", err)
		d.HistoryError = "failed"
	}
	d.Conversations = convs
	if hasC {
		// A conversation opens only under the agent it belongs to.
		if err == nil && !slices.ContainsFunc(convs, func(c history.Conversation) bool { return c.ID == cs[0] }) {
			http.Redirect(w, r, withQuery(page, aq), http.StatusSeeOther)
			return
		}
		d.Current = cs[0]
	}
	d.PageHref = withQuery(page, aq)
	if d.Current != "" {
		d.PageHref = page + pageQuery(aq, d.Current)
	}
	d.ContextID = d.Current
	if d.ContextID == "" {
		d.ContextID = a2a.NewUUID()
	}
	d.MaxMessage = s.cfg.Chat.MaxMessageBytes
	d.MaxDurationMS = s.cfg.Chat.MaxDuration.Milliseconds()
	s.render(w, r, http.StatusOK, "cluster", d)
}

// expire ends sess like /logout: the session is removed at once and its
// Rancher tokens are revoked in the background.
func (s *server) expire(sess *session.Session) {
	if _, ok := s.store.Delete(sess.ID); !ok {
		return // already ended by a concurrent request
	}
	s.log.Info("session expired", "event", "session_expired", "username", sess.Username, "principal", sess.Principal)
	// Not tied to any request: a closed tab must not orphan the tokens.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), logoutTimeout)
		defer cancel()
		s.authn.Logout(ctx, sess.Sites)
	}()
}

// expireRedirect ends sess, clears the cookie and sends the browser to the
// login page with the session-expired notice.
func (s *server) expireRedirect(w http.ResponseWriter, r *http.Request, sess *session.Session) {
	s.expire(sess)
	s.setCookie(w, "", -1)
	http.Redirect(w, r, loginURL(url.Values{"expired": {"1"}}, returnTo(r)), http.StatusSeeOther)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(r)
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.setBodyDeadline(w)
	r.Body = http.MaxBytesReader(w, r.Body, maxFormSize)
	_ = r.ParseForm()
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(sess.CSRF)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	s.store.Delete(sess.ID)
	// The session is already gone, so a closed tab must not cancel the
	// revocation and orphan the tokens.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), logoutTimeout)
	defer cancel()
	results := s.authn.Logout(ctx, sess.Sites)
	s.setCookie(w, "", -1)
	s.render(w, r, http.StatusOK, "loggedout", pageData{Session: sess, Logout: results})
}
