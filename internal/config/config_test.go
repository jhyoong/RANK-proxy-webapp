package config

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"image"
	"image/png"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCA(t *testing.T, dir string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	ca := writeCA(t, dir)
	bad := filepath.Join(dir, "bad.pem")
	_ = os.WriteFile(bad, []byte("not a cert"), 0o600)
	body = strings.ReplaceAll(body, "CAFILE", ca)
	body = strings.ReplaceAll(body, "BADFILE", bad)
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const sitesOnly = `
sites:
  - name: site-1
    url: https://r1.example
    ca_file: CAFILE
`

const minimal = "kagent:\n  agent_name: test-agent\n" + sitesOnly

func TestLoad_Defaults(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || !c.SecureCookies() || c.Session.IdleTimeout != 30*time.Minute ||
		c.Session.AbsoluteTimeout != 8*time.Hour || c.Login.Timeout != 15*time.Second {
		t.Fatalf("bad defaults: %+v", c)
	}
	if len(c.Sites) != 1 || c.Sites[0].Name != "site-1" || c.Sites[0].URL != "https://r1.example" {
		t.Fatalf("bad sites: %+v", c.Sites)
	}
}

func TestLoad_ChatDefaults(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	want := ChatConfig{MaxDuration: 30 * time.Minute, IdleTimeout: 10 * time.Minute, MaxMessageBytes: 8192, Heartbeat: 15 * time.Second}
	if c.Chat != want {
		t.Fatalf("chat = %+v, want %+v", c.Chat, want)
	}
}

func TestLoad_KagentDefaults(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Kagent.Namespace != "kagent" || c.Kagent.Service != "http:kagent-controller:8083" ||
		c.Kagent.AgentNamespace != "kagent" || c.Kagent.AgentName != "test-agent" ||
		c.Clusters.CacheTTL != 2*time.Minute || c.Clusters.IncludeLocal || c.API.Timeout != 15*time.Second {
		t.Fatalf("bad defaults: %+v %+v %+v", c.Kagent, c.Clusters, c.API)
	}
}

func TestLoad_FallbackAgents(t *testing.T) {
	c, err := Load(writeConfig(t, "kagent:\n  agent_name: k8s-agent\n  agent_namespace: kagent\n  agents:\n    - name: helm-agent\n    - namespace: team-a\n      name: db.agent\n"+sitesOnly))
	if err != nil {
		t.Fatal(err)
	}
	want := []AgentRef{{"kagent", "helm-agent"}, {"team-a", "db.agent"}}
	if len(c.Kagent.Agents) != 2 || c.Kagent.Agents[0] != want[0] || c.Kagent.Agents[1] != want[1] {
		t.Fatalf("agents = %+v, want %+v", c.Kagent.Agents, want)
	}
	if d := c.Kagent.Default(); d != (AgentRef{"kagent", "k8s-agent"}) {
		t.Fatalf("default = %+v", d)
	}
}

func TestParseAgentRef(t *testing.T) {
	for _, s := range []string{"kagent/k8s-agent", "team-a/db.agent", "a/b", "ns1/x"} {
		if a, ok := ParseAgentRef(s); !ok || a.String() != s {
			t.Errorf("ParseAgentRef(%q) = %+v, %v", s, a, ok)
		}
	}
	long := strings.Repeat("a", 64)
	for _, s := range []string{"", "x", "/x", "x/", "a/b/c", "A/b", "a/B", "-a/b", "a-/b", "a/-b", "a/b.", "a/.b",
		"a.b/c", "a/b%2Fc", "a/b?c", "a/b#c", "a/b c", long + "/x", "x/" + long, "ns/" + "é"} {
		if a, ok := ParseAgentRef(s); ok {
			t.Errorf("ParseAgentRef(%q) = %+v, want invalid", s, a)
		}
	}
}

func TestLoad_IncludeLocal(t *testing.T) {
	c, err := Load(writeConfig(t, "clusters:\n  include_local: true\n"+minimal))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Clusters.IncludeLocal {
		t.Fatal("include_local not parsed")
	}
}

func TestLoad_Durations(t *testing.T) {
	c, err := Load(writeConfig(t, "session:\n  idle_timeout: 2m\n"+minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Session.IdleTimeout != 2*time.Minute {
		t.Fatalf("idle = %v", c.Session.IdleTimeout)
	}
}

func TestLoad_CookieSecureFalse(t *testing.T) {
	c, err := Load(writeConfig(t, "cookie_secure: false\n"+minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.SecureCookies() {
		t.Fatal("expected insecure cookies")
	}
}

func TestLoad_TrimsTrailingSlash(t *testing.T) {
	c, err := Load(writeConfig(t, strings.Replace(minimal, "r1.example", "r1.example/", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if c.Sites[0].URL != "https://r1.example" {
		t.Fatalf("url = %q", c.Sites[0].URL)
	}
}

func TestLoad_EmptyCAFileAllowed(t *testing.T) {
	_, err := Load(writeConfig(t, "kagent:\n  agent_name: test-agent\nsites:\n  - name: a\n    url: https://a.example\n"))
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoad_Rejects(t *testing.T) {
	site := func(name, url, ca string) string {
		return "  - name: " + name + "\n    url: " + url + "\n    ca_file: " + ca + "\n"
	}
	cases := []struct{ name, body, want string }{
		{"no sites", "listen: \":8080\"\n", "sites"},
		{"dup names", "sites:\n" + site("a", "https://a.example", "CAFILE") + site("a", "https://b.example", "CAFILE"), "duplicate"},
		{"empty name", "sites:\n" + site("\"\"", "https://a.example", "CAFILE"), "name"},
		{"http url", "sites:\n" + site("a", "http://a.example", "CAFILE"), "https"},
		{"url path", "sites:\n" + site("a", "https://a.example/rancher", "CAFILE"), "path"},
		{"ca missing", "sites:\n" + site("a", "https://a.example", "/nonexistent/ca.pem"), "ca_file"},
		{"ca no pem", "sites:\n" + site("a", "https://a.example", "BADFILE"), "ca_file"},
		{"idle > absolute", "session:\n  idle_timeout: 9h\n  absolute_timeout: 8h\n" + minimal, "idle_timeout"},
		{"half tls", "tls:\n  cert_file: /x.pem\n" + minimal, "tls"},
		{"unknown key", "bogus: 1\n" + minimal, "bogus"},
		{"agent_name missing", sitesOnly, "kagent.agent_name is required"},
		{"agent_name slash", "kagent:\n  agent_name: a/b\n" + sitesOnly, "agent_name"},
		{"namespace slash", "kagent:\n  agent_name: x\n  namespace: a/b\n" + sitesOnly, "namespace"},
		{"service query", "kagent:\n  agent_name: x\n  service: a?b\n" + sitesOnly, "service"},
		{"agent_namespace hash", "kagent:\n  agent_name: x\n  agent_namespace: a#b\n" + sitesOnly, "agent_namespace"},
		{"negative cache_ttl", "clusters:\n  cache_ttl: -1s\n" + minimal, "cache_ttl"},
		{"negative api timeout", "api:\n  timeout: -1s\n" + minimal, "api.timeout"},
		{"negative chat max_duration", "chat:\n  max_duration: -1s\n" + minimal, "chat.max_duration"},
		{"negative chat idle_timeout", "chat:\n  idle_timeout: -1s\n" + minimal, "chat.idle_timeout"},
		{"negative chat heartbeat", "chat:\n  heartbeat: -1s\n" + minimal, "chat.heartbeat"},
		{"chat message too big", "chat:\n  max_message_bytes: 70000\n" + minimal, "max_message_bytes"},
		{"chat message negative", "chat:\n  max_message_bytes: -1\n" + minimal, "max_message_bytes"},
		{"chat idle > max", "chat:\n  idle_timeout: 40m\n  max_duration: 30m\n" + minimal, "idle_timeout"},
		{"unknown chat key", "chat:\n  mode: send\n" + minimal, "mode"},
		{"unknown clusters key", "clusters:\n  include_remote: true\n" + minimal, "include_remote"},
		{"fallback agent no name", "kagent:\n  agent_name: x\n  agents:\n    - namespace: team\n" + sitesOnly, "kagent.agents[0]"},
		{"fallback agent bad name", "kagent:\n  agent_name: x\n  agents:\n    - name: Team_Agent\n" + sitesOnly, "kagent.agents[0]"},
		{"fallback agent bad namespace", "kagent:\n  agent_name: x\n  agents:\n    - namespace: a/b\n      name: y\n" + sitesOnly, "kagent.agents[0]"},
		{"fallback agent unknown key", "kagent:\n  agent_name: x\n  agents:\n    - nme: y\n" + sitesOnly, "nme"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLoad_ExampleOnlyFailsOnCA(t *testing.T) {
	_, err := Load("../../config.example.yaml")
	if err == nil || !strings.Contains(err.Error(), "ca_file") {
		t.Fatalf("expected only a ca_file error, got %v", err)
	}
}

func TestLoginDefaults(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Login.MaxAttemptsPerUser != 3 || c.Login.MaxAttemptsPerIP != 20 || c.Login.AttemptWindow != 15*time.Minute {
		t.Fatalf("bad defaults: %+v", c.Login)
	}
}

func TestLoginNegativeRejected(t *testing.T) {
	for _, k := range []string{"max_attempts_per_user: -1", "max_attempts_per_ip: -1", "attempt_window: -1m"} {
		if _, err := Load(writeConfig(t, "login:\n  "+k+"\n"+minimal)); err == nil {
			t.Fatalf("%s accepted", k)
		}
	}
}

func TestTrustedProxiesBadCIDRRejected(t *testing.T) {
	if _, err := Load(writeConfig(t, "login:\n  trusted_proxies: [\"10.0.0.0/8\", \"nope\"]\n"+minimal)); err == nil {
		t.Fatal("bad CIDR accepted")
	}
	c, err := Load(writeConfig(t, "login:\n  trusted_proxies: [\"10.0.0.0/8\"]\n"+minimal))
	if err != nil || len(c.Login.TrustedProxies) != 1 {
		t.Fatalf("good CIDR: %v %+v", err, c)
	}
}

func TestSessionMaxPerUser(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil || c.Session.MaxPerUser != 5 {
		t.Fatalf("default: %v %+v", err, c.Session)
	}
	c, err = Load(writeConfig(t, "session:\n  max_per_user: 2\n"+minimal))
	if err != nil || c.Session.MaxPerUser != 2 {
		t.Fatalf("set: %v %+v", err, c.Session)
	}
	if _, err := Load(writeConfig(t, "session:\n  max_per_user: -1\n"+minimal)); err == nil {
		t.Fatal("negative accepted")
	}
}

func TestUI_Defaults(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.BannerLevel != "info" || c.UI.Banner != "" || c.UI.LoginHelp != "" || c.UI.SupportEmail != "" {
		t.Fatalf("bad ui defaults: %+v", c.UI)
	}
}

func TestUI_Valid(t *testing.T) {
	c, err := Load(writeConfig(t, minimal+"ui:\n  banner_level: warning\n  support_email: platform@example.com\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.BannerLevel != "warning" || c.UI.SupportEmail != "platform@example.com" {
		t.Fatalf("ui not loaded unchanged: %+v", c.UI)
	}
}

func TestUI_Invalid(t *testing.T) {
	cases := map[string]string{
		"bad level":           "banner_level: loud",
		"name and address":    `support_email: "Jane <j@example.com>"`,
		"not an address":      "support_email: nope",
		"long banner":         "banner: " + strings.Repeat("a", 301),
		"long help":           "login_help: " + strings.Repeat("a", 2001),
		"banner newline":      `banner: "one\ntwo"`,
		"feedback http":       "feedback_url: http://wiki.example/form",
		"feedback relative":   "feedback_url: /form",
		"feedback no host":    "feedback_url: https:///form",
		"feedback userinfo":   "feedback_url: https://u:p@wiki.example/form",
		"feedback js":         "feedback_url: javascript:alert(1)",
		"feedback space":      `feedback_url: "https://wiki.example/a b"`,
		"long placeholder":    "username_placeholder: " + strings.Repeat("a", 101),
		"placeholder newline": `username_placeholder: "a\nb"`,
		"long title":          "login_title: " + strings.Repeat("a", 121),
		"title newline":       `login_title: "a\nb"`,
		"long intro":          "login_intro: " + strings.Repeat("a", 601),
	}
	dir := t.TempDir()
	notPNG := filepath.Join(dir, "fav.txt")
	_ = os.WriteFile(notPNG, []byte("nope"), 0o600)
	bigFav := filepath.Join(dir, "big.png")
	_ = os.WriteFile(bigFav, append(pngBytes(t), make([]byte, MaxFaviconBytes)...), 0o600)
	cases["favicon missing"] = "favicon_file: " + filepath.Join(dir, "nope.png")
	cases["favicon not png"] = "favicon_file: " + notPNG
	cases["favicon too big"] = "favicon_file: " + bigFav
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, minimal+"ui:\n  "+line+"\n")); err == nil {
				t.Fatalf("expected error for %q", name)
			}
		})
	}
}

func TestUI_UsernamePlaceholder(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"unset":  {"", DefaultUsernamePlaceholder},
		"empty":  {"ui:\n  username_placeholder: \"\"\n", ""},
		"custom": {"ui:\n  username_placeholder: opsuser\n", "opsuser"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := Load(writeConfig(t, minimal+tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if got := c.UI.Placeholder(); got != tc.want {
				t.Fatalf("placeholder %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUI_FeedbackURL(t *testing.T) {
	const u = "https://wiki.example/pages/viewpage.action?pageId=123&x=y"
	c, err := Load(writeConfig(t, minimal+"ui:\n  feedback_url: \""+u+"\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.FeedbackURL != u {
		t.Fatalf("feedback_url %q", c.UI.FeedbackURL)
	}
}

// pngBytes is a valid 2x1 PNG.
func pngBytes(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 1))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestUI_LogoFile(t *testing.T) {
	logo := filepath.Join(t.TempDir(), "logo.png")
	want := pngBytes(t)
	if err := os.WriteFile(logo, want, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(writeConfig(t, minimal+"ui:\n  logo_file: "+logo+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c.UI.Logo, want) {
		t.Fatalf("logo not loaded: %d bytes", len(c.UI.Logo))
	}
	c, err = Load(writeConfig(t, minimal))
	if err != nil || c.UI.Logo != nil {
		t.Fatalf("no logo_file: err %v, logo %d bytes", err, len(c.UI.Logo))
	}
}

func TestUI_LogoFileInvalid(t *testing.T) {
	dir := t.TempDir()
	notPNG := filepath.Join(dir, "logo.svg")
	_ = os.WriteFile(notPNG, []byte("<svg/>"), 0o600)
	big := filepath.Join(dir, "big.png")
	_ = os.WriteFile(big, append(pngBytes(t), make([]byte, MaxLogoBytes)...), 0o600)
	for name, path := range map[string]string{"missing": filepath.Join(dir, "nope.png"), "not png": notPNG, "too big": big} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, minimal+"ui:\n  logo_file: "+path+"\n"))
			if err == nil || !strings.Contains(err.Error(), "ui.logo_file") {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestUI_TitleIntroDefaults(t *testing.T) {
	c, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.Title() != DefaultLoginTitle || c.UI.Intro() != DefaultLoginIntro {
		t.Fatalf("defaults: %q %q", c.UI.Title(), c.UI.Intro())
	}
	c, err = Load(writeConfig(t, minimal+"ui:\n  login_title: Hi\n  login_intro: Body\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.Title() != "Hi" || c.UI.Intro() != "Body" {
		t.Fatalf("custom: %q %q", c.UI.Title(), c.UI.Intro())
	}
}

func TestUI_FaviconLoaded(t *testing.T) {
	fav := filepath.Join(t.TempDir(), "fav.png")
	want := pngBytes(t)
	if err := os.WriteFile(fav, want, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(writeConfig(t, minimal+"ui:\n  favicon_file: "+fav+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c.UI.Favicon, want) {
		t.Fatalf("favicon not loaded: %d bytes", len(c.UI.Favicon))
	}
	if _, err := hex.DecodeString(c.UI.FaviconSum); err != nil || len(c.UI.FaviconSum) != 12 {
		t.Fatalf("favicon sum %q", c.UI.FaviconSum)
	}
	if c.UI.LogoSum != "" {
		t.Fatalf("logo sum %q without a logo", c.UI.LogoSum)
	}
}

func TestLoadUI(t *testing.T) {
	badSite := "kagent:\n  agent_name: a\nsites:\n  - name: s\n    url: ://bad\nui:\n  login_title: Hi\n"
	u, _, err := LoadUI(writeConfig(t, badSite))
	if err != nil || u.Title() != "Hi" || u.BannerLevel != "info" {
		t.Fatalf("LoadUI with bad site: %+v, %v", u, err)
	}
	if _, _, err := LoadUI(writeConfig(t, minimal+"bogus: 1\n")); err == nil {
		t.Fatal("unknown top-level key accepted")
	}
	if _, _, err := LoadUI(writeConfig(t, minimal+"ui:\n  bogus: 1\n")); err == nil {
		t.Fatal("unknown ui key accepted")
	}
	if _, _, err := LoadUI(writeConfig(t, minimal+"ui:\n  banner_level: loud\n")); err == nil {
		t.Fatal("invalid ui accepted")
	}
	p := writeConfig(t, minimal+"ui:\n  banner: one\n")
	_, d1, err := LoadUI(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if err := os.WriteFile(p, bytes.ReplaceAll(raw, []byte("banner: one"), []byte("banner: two\n  login_title: x")), 0o600); err != nil {
		t.Fatal(err)
	}
	_, d2, err := LoadUI(p)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatalf("digest differs across ui-only changes: %s %s", d1, d2)
	}
	if err := os.WriteFile(p, append(bytes.Clone(raw), "api:\n  timeout: 5s\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	_, d3, err := LoadUI(p)
	if err != nil {
		t.Fatal(err)
	}
	if d3 == d1 {
		t.Fatal("digest unchanged after api.timeout change")
	}
}

func TestLoad_OtherDigest(t *testing.T) {
	p := writeConfig(t, minimal+"ui:\n  banner: x\n")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	_, d, err := LoadUI(p)
	if err != nil || c.OtherDigest == "" || c.OtherDigest != d {
		t.Fatalf("OtherDigest %q, LoadUI digest %q, err %v", c.OtherDigest, d, err)
	}
}
