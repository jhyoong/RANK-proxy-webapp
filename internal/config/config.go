// Package config loads and validates the portal's YAML configuration file.
package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Config is the whole portal configuration.
type Config struct {
	Listen       string         `yaml:"listen"`
	CookieSecure *bool          `yaml:"cookie_secure"`
	TLS          TLSConfig      `yaml:"tls"`
	Session      SessionConfig  `yaml:"session"`
	Login        LoginConfig    `yaml:"login"`
	Kagent       KagentConfig   `yaml:"kagent"`
	Clusters     ClustersConfig `yaml:"clusters"`
	API          APIConfig      `yaml:"api"`
	Chat         ChatConfig     `yaml:"chat"`
	UI           UIConfig       `yaml:"ui"`
	// Sites are tried in order at login; Sites[0] is "site 1".
	Sites []Site `yaml:"sites"`
	// OtherDigest is a digest of the file without its ui: section, so a
	// watcher can tell when something other than ui: changed.
	OtherDigest string `yaml:"-"`
}

// TLSConfig enables HTTPS on the portal itself. Both empty means plain HTTP.
type TLSConfig struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// SessionConfig holds the portal session timeouts.
type SessionConfig struct {
	IdleTimeout     time.Duration `yaml:"idle_timeout"`
	AbsoluteTimeout time.Duration `yaml:"absolute_timeout"`
	// MaxPerUser caps live sessions per user; the oldest is ended when
	// exceeded. Default 5.
	MaxPerUser int `yaml:"max_per_user"`
}

// LoginConfig holds settings for calls to Rancher.
type LoginConfig struct {
	// Timeout applies to each request to a Rancher site.
	Timeout time.Duration `yaml:"timeout"`
	// MaxAttemptsPerUser and MaxAttemptsPerIP cap login attempts per
	// username and per client IP within AttemptWindow.
	MaxAttemptsPerUser int           `yaml:"max_attempts_per_user"`
	MaxAttemptsPerIP   int           `yaml:"max_attempts_per_ip"`
	AttemptWindow      time.Duration `yaml:"attempt_window"`
	// TrustedProxies are CIDRs whose X-Forwarded-For header is believed.
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// KagentConfig locates kagent and its default agent inside each downstream
// cluster. All four values become URL path segments.
type KagentConfig struct {
	Namespace      string `yaml:"namespace"`
	Service        string `yaml:"service"`
	AgentNamespace string `yaml:"agent_namespace"`
	AgentName      string `yaml:"agent_name"`
	// Agents is offered in the agent picker only when kagent's own agent
	// list can't be read. Namespace defaults to AgentNamespace.
	Agents []AgentRef `yaml:"agents"`
}

// Default is the agent used when none is chosen.
func (k KagentConfig) Default() AgentRef {
	return AgentRef{Namespace: k.AgentNamespace, Name: k.AgentName}
}

// AgentRef names one kagent agent.
type AgentRef struct {
	Namespace string `yaml:"namespace"`
	Name      string `yaml:"name"`
}

// String is "namespace/name", the form used in URLs and logs.
func (a AgentRef) String() string { return a.Namespace + "/" + a.Name }

// ParseAgentRef parses "namespace/name". Both parts must be valid
// Kubernetes names: the namespace a DNS-1123 label, the name a DNS-1123
// subdomain. Neither can then hold '/', '?', '#' or '%'.
func ParseAgentRef(s string) (AgentRef, bool) {
	ns, name, ok := strings.Cut(s, "/")
	a := AgentRef{Namespace: ns, Name: name}
	return a, ok && a.Valid()
}

// Valid reports whether both parts are valid Kubernetes names.
func (a AgentRef) Valid() bool {
	return dnsLabel(a.Namespace) && dnsSubdomain(a.Name)
}

// dnsLabel reports whether s is a DNS-1123 label.
func dnsLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if !alnum && (c != '-' || i == 0 || i == len(s)-1) {
			return false
		}
	}
	return true
}

// dnsSubdomain reports whether s is a DNS-1123 subdomain.
func dnsSubdomain(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if !dnsLabel(l) {
			return false
		}
	}
	return true
}

// ClustersConfig holds cluster list settings.
type ClustersConfig struct {
	// CacheTTL is how long a session's cluster list is cached.
	CacheTTL time.Duration `yaml:"cache_ttl"`
	// IncludeLocal lists each site's "local" management cluster. Off by
	// default; turn on only where kagent is deployed in the local cluster.
	IncludeLocal bool `yaml:"include_local"`
}

// APIConfig holds settings for Rancher/cluster API calls after login.
type APIConfig struct {
	// Timeout applies to each such request.
	Timeout time.Duration `yaml:"timeout"`
}

// ChatConfig holds settings for chat replies streamed from kagent.
type ChatConfig struct {
	// MaxDuration is the total cap per reply.
	MaxDuration time.Duration `yaml:"max_duration"`
	// IdleTimeout caps the silence between upstream events.
	IdleTimeout time.Duration `yaml:"idle_timeout"`
	// MaxMessageBytes is the longest message a user can send.
	MaxMessageBytes int `yaml:"max_message_bytes"`
	// Heartbeat is how often a comment line goes to the browser while upstream is silent.
	Heartbeat time.Duration `yaml:"heartbeat"`
	// LogEvents logs the shape (never content) of every upstream event.
	LogEvents bool `yaml:"log_events"`
}

// UIConfig holds optional end-user text shown by the web UI. Empty means the
// element is not shown.
type UIConfig struct {
	// Banner is a one-line announcement at the top of the login page.
	Banner string `yaml:"banner"`
	// BannerLevel styles the banner: "info" (default) or "warning".
	BannerLevel string `yaml:"banner_level"`
	// LoginHelp is a help box on the login page; blank lines separate paragraphs.
	LoginHelp string `yaml:"login_help"`
	// SupportEmail is a bare address shown as a mailto: link.
	SupportEmail string `yaml:"support_email"`
	// FeedbackURL is an external feedback form (https). When set, the
	// "Give feedback" links open it instead of the built-in feedback page,
	// and the chat's feedback strip is not shown.
	FeedbackURL string `yaml:"feedback_url"`
	// UsernamePlaceholder is the login form's username placeholder. Unset
	// means DefaultUsernamePlaceholder; "" shows none. Read it through
	// Placeholder.
	UsernamePlaceholder *string `yaml:"username_placeholder"`
	// LogoFile is a PNG on the portal's disk (e.g. a mounted ConfigMap or
	// Secret) shown as the brand logo in the top bar and on the login page.
	// It is read at startup and again whenever the ui section is reloaded;
	// Logo holds its bytes.
	LogoFile string `yaml:"logo_file"`
	Logo     []byte `yaml:"-"`
	// LogoSum is a 12-hex-character tag of Logo's bytes, "" with no logo.
	LogoSum string `yaml:"-"`
	// LoginTitle is the login page heading, one line of at most 120
	// characters. Read it through Title.
	LoginTitle string `yaml:"login_title"`
	// LoginIntro is the plain-text paragraph under the heading, at most 600
	// characters. Read it through Intro.
	LoginIntro string `yaml:"login_intro"`
	// FaviconFile is a PNG of at most MaxFaviconBytes; empty means the
	// built-in favicon.
	FaviconFile string `yaml:"favicon_file"`
	Favicon     []byte `yaml:"-"`
	FaviconSum  string `yaml:"-"`
}

// MaxFaviconBytes caps ui.favicon_file.
const MaxFaviconBytes = 128 << 10

// Defaults for ui.login_title and ui.login_intro.
const (
	DefaultLoginTitle = "Ask about your clusters in plain language"
	DefaultLoginIntro = "kagent is an AI assistant for Rancher-managed clusters. It looks things up for you and explains what it finds, and it asks before it changes anything."
)

// Title returns the login page heading.
func (u UIConfig) Title() string {
	if u.LoginTitle == "" {
		return DefaultLoginTitle
	}
	return u.LoginTitle
}

// Intro returns the login page intro paragraph.
func (u UIConfig) Intro() string {
	if u.LoginIntro == "" {
		return DefaultLoginIntro
	}
	return u.LoginIntro
}

// MaxLogoBytes caps ui.logo_file.
const MaxLogoBytes = 512 << 10

// DefaultUsernamePlaceholder is the login placeholder when
// ui.username_placeholder is not set.
const DefaultUsernamePlaceholder = "adminxyz"

// Placeholder returns the login form's username placeholder.
func (u UIConfig) Placeholder() string {
	if u.UsernamePlaceholder == nil {
		return DefaultUsernamePlaceholder
	}
	return *u.UsernamePlaceholder
}

// Site is one Rancher site.
type Site struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
	// CAFile is a PEM bundle used to verify the site. Empty means system roots.
	CAFile string `yaml:"ca_file"`
}

// SecureCookies reports whether the session cookie gets the Secure attribute.
func (c *Config) SecureCookies() bool {
	return c.CookieSecure == nil || *c.CookieSecure
}

// Load reads, defaults and validates the config file at path.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	digest, err := otherDigest(raw)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	c.OtherDigest = digest
	return &c, nil
}

// LoadUI reads only the ui: section of the config file at path, validated as
// in Load. Nothing else is validated, though unknown keys anywhere are
// rejected. The second result is the digest of the rest of the file (see
// Config.OtherDigest).
func LoadUI(path string) (UIConfig, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return UIConfig{}, "", fmt.Errorf("read config: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return UIConfig{}, "", fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := c.UI.load(); err != nil {
		return UIConfig{}, "", fmt.Errorf("config %s: %w", path, err)
	}
	digest, err := otherDigest(raw)
	if err != nil {
		return UIConfig{}, "", fmt.Errorf("parse config %s: %w", path, err)
	}
	return c.UI, digest, nil
}

// otherDigest is the hex SHA-256 of the YAML with its top-level ui key removed.
func otherDigest(raw []byte) (string, error) {
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	delete(m, "ui")
	b, err := yaml.Marshal(m)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.Session.IdleTimeout == 0 {
		c.Session.IdleTimeout = 30 * time.Minute
	}
	if c.Session.AbsoluteTimeout == 0 {
		c.Session.AbsoluteTimeout = 8 * time.Hour
	}
	if c.Session.MaxPerUser == 0 {
		c.Session.MaxPerUser = 5
	}
	if c.Login.Timeout == 0 {
		c.Login.Timeout = 15 * time.Second
	}
	if c.Login.MaxAttemptsPerUser == 0 {
		c.Login.MaxAttemptsPerUser = 3
	}
	if c.Login.MaxAttemptsPerIP == 0 {
		c.Login.MaxAttemptsPerIP = 20
	}
	if c.Login.AttemptWindow == 0 {
		c.Login.AttemptWindow = 15 * time.Minute
	}
	k := &c.Kagent
	for _, f := range []struct {
		v *string
		d string
	}{
		{&k.Namespace, "kagent"},
		{&k.Service, "http:kagent-controller:8083"},
		{&k.AgentNamespace, "kagent"},
	} {
		if *f.v == "" {
			*f.v = f.d
		}
	}
	for i := range k.Agents {
		if k.Agents[i].Namespace == "" {
			k.Agents[i].Namespace = k.AgentNamespace
		}
	}
	if c.Clusters.CacheTTL == 0 {
		c.Clusters.CacheTTL = 2 * time.Minute
	}
	if c.API.Timeout == 0 {
		c.API.Timeout = 15 * time.Second
	}
	if c.Chat.MaxDuration == 0 {
		c.Chat.MaxDuration = 30 * time.Minute
	}
	if c.Chat.IdleTimeout == 0 {
		c.Chat.IdleTimeout = 10 * time.Minute
	}
	if c.Chat.MaxMessageBytes == 0 {
		c.Chat.MaxMessageBytes = 8192
	}
	if c.Chat.Heartbeat == 0 {
		c.Chat.Heartbeat = 15 * time.Second
	}
}

func (c *Config) validate() error {
	if len(c.Sites) == 0 {
		return errors.New("sites: at least one site is required")
	}
	if (c.TLS.CertFile == "") != (c.TLS.KeyFile == "") {
		return errors.New("tls: set both cert_file and key_file, or neither")
	}
	if c.Session.IdleTimeout < 0 || c.Session.AbsoluteTimeout < 0 || c.Login.Timeout < 0 {
		return errors.New("session/login: timeouts must be positive")
	}
	if c.Session.MaxPerUser < 0 {
		return errors.New("session.max_per_user must not be negative")
	}
	if c.Login.MaxAttemptsPerUser < 0 || c.Login.MaxAttemptsPerIP < 0 || c.Login.AttemptWindow < 0 {
		return errors.New("login: max_attempts_per_user, max_attempts_per_ip and attempt_window must not be negative")
	}
	for _, p := range c.Login.TrustedProxies {
		if _, err := netip.ParsePrefix(p); err != nil {
			return fmt.Errorf("login.trusted_proxies: %q: %w", p, err)
		}
	}
	if c.Session.IdleTimeout > c.Session.AbsoluteTimeout {
		return errors.New("session: idle_timeout must not exceed absolute_timeout")
	}
	if c.Clusters.CacheTTL < 0 {
		return errors.New("clusters.cache_ttl must be positive")
	}
	if c.API.Timeout < 0 {
		return errors.New("api.timeout must be positive")
	}
	if c.Chat.MaxDuration < 0 {
		return errors.New("chat.max_duration must be positive")
	}
	if c.Chat.IdleTimeout < 0 {
		return errors.New("chat.idle_timeout must be positive")
	}
	if c.Chat.Heartbeat < 0 {
		return errors.New("chat.heartbeat must be positive")
	}
	if c.Chat.MaxMessageBytes < 1 || c.Chat.MaxMessageBytes > 65536 {
		return errors.New("chat.max_message_bytes must be between 1 and 65536")
	}
	if c.Chat.IdleTimeout > c.Chat.MaxDuration {
		return errors.New("chat: idle_timeout must not exceed max_duration")
	}
	if err := c.UI.load(); err != nil {
		return err
	}
	for _, f := range []struct{ name, v string }{
		{"namespace", c.Kagent.Namespace},
		{"service", c.Kagent.Service},
		{"agent_namespace", c.Kagent.AgentNamespace},
		{"agent_name", c.Kagent.AgentName},
	} {
		if strings.ContainsAny(f.v, "/?#") {
			return fmt.Errorf("kagent.%s %q must not contain '/', '?' or '#'", f.name, f.v)
		}
	}
	seen := map[string]bool{}
	for i := range c.Sites {
		s := &c.Sites[i]
		if s.Name == "" {
			return fmt.Errorf("sites[%d]: name is required", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("sites[%d]: duplicate name %q", i, s.Name)
		}
		seen[s.Name] = true
		u, err := url.Parse(s.URL)
		if err != nil || u.Host == "" {
			return fmt.Errorf("sites[%d] %s: url %q is not a valid URL", i, s.Name, s.URL)
		}
		if u.Scheme != "https" {
			return fmt.Errorf("sites[%d] %s: url must use https", i, s.Name)
		}
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("sites[%d] %s: url must not have a path, query or fragment", i, s.Name)
		}
		s.URL = strings.TrimSuffix(s.URL, "/")
		if s.CAFile != "" {
			pem, err := os.ReadFile(s.CAFile)
			if err != nil {
				return fmt.Errorf("sites[%d] %s: ca_file: %w", i, s.Name, err)
			}
			if !x509.NewCertPool().AppendCertsFromPEM(pem) {
				return fmt.Errorf("sites[%d] %s: ca_file %s contains no PEM certificate", i, s.Name, s.CAFile)
			}
		}
	}
	if c.Kagent.AgentName == "" {
		return errors.New("kagent.agent_name is required: set it to the name of the deployed kagent agent")
	}
	for i, a := range c.Kagent.Agents {
		if !a.Valid() {
			return fmt.Errorf("kagent.agents[%d]: %q is not a valid namespace and agent name", i, a.String())
		}
	}
	return nil
}

// readPNG reads a PNG of at most max bytes.
func readPNG(path string, max int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > max {
		return nil, fmt.Errorf("%s is larger than %d KiB", path, max>>10)
	}
	if _, err := png.DecodeConfig(bytes.NewReader(b)); err != nil {
		return nil, fmt.Errorf("%s is not a PNG image", path)
	}
	return b, nil
}

// load applies the ui defaults, validates the section and reads its images.
func (u *UIConfig) load() error {
	if u.BannerLevel == "" {
		u.BannerLevel = "info"
	}
	if u.BannerLevel != "info" && u.BannerLevel != "warning" {
		return fmt.Errorf("ui.banner_level %q must be info or warning", u.BannerLevel)
	}
	if utf8.RuneCountInString(u.Banner) > 300 {
		return errors.New("ui.banner must be at most 300 characters")
	}
	if strings.ContainsAny(u.Banner, "\r\n") {
		return errors.New("ui.banner must be a single line")
	}
	if utf8.RuneCountInString(u.LoginTitle) > 120 || strings.ContainsAny(u.LoginTitle, "\r\n") {
		return errors.New("ui.login_title must be a single line of at most 120 characters")
	}
	if utf8.RuneCountInString(u.LoginIntro) > 600 {
		return errors.New("ui.login_intro must be at most 600 characters")
	}
	if utf8.RuneCountInString(u.LoginHelp) > 2000 {
		return errors.New("ui.login_help must be at most 2000 characters")
	}
	if e := u.SupportEmail; e != "" {
		addr, err := mail.ParseAddress(e)
		if err != nil || addr.Name != "" || addr.Address != e {
			return fmt.Errorf("ui.support_email %q must be a bare email address", e)
		}
	}
	if p := u.Placeholder(); utf8.RuneCountInString(p) > 100 || strings.ContainsAny(p, "\r\n") {
		return errors.New("ui.username_placeholder must be a single line of at most 100 characters")
	}
	u.Logo, u.LogoSum, u.Favicon, u.FaviconSum = nil, "", nil, ""
	if f := u.LogoFile; f != "" {
		logo, err := readPNG(f, MaxLogoBytes)
		if err != nil {
			return fmt.Errorf("ui.logo_file: %w", err)
		}
		u.Logo, u.LogoSum = logo, imageSum(logo)
	}
	if f := u.FaviconFile; f != "" {
		fav, err := readPNG(f, MaxFaviconBytes)
		if err != nil {
			return fmt.Errorf("ui.favicon_file: %w", err)
		}
		u.Favicon, u.FaviconSum = fav, imageSum(fav)
	}
	if f := u.FeedbackURL; f != "" {
		u, err := url.Parse(f)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(f, " \t\r\n") || len(f) > 2048 {
			return fmt.Errorf("ui.feedback_url %q must be an absolute https:// URL", f)
		}
	}
	return nil
}

// imageSum is the first 6 bytes of the SHA-256 of b in hex, the tag the
// web UI puts in image URLs.
func imageSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}
