package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSafeNext(t *testing.T) {
	good := []string{"/home?q=prod", "/clusters/site-1/c-abc12", "/clusters/site-1/c-abc12?agent=ns%2Fa&c=0b9e2f4c-8d1a-4b6e-9f3a-2c7d5e8f1a2b", "/feedback?from=%2Fhome"}
	for _, g := range good {
		if got := safeNext(g); got != g {
			t.Errorf("safeNext(%q) = %q", g, got)
		}
	}
	bad := []string{"", "/", "home", "//evil.example/x", `/\evil.example`, "https://evil.example/home", "/login", "/logout",
		"/static/chat.js", "/clusters", "/home\nx", "/clusters/a/b\\c", "/" + strings.Repeat("a", 3000), "javascript:alert(1)"}
	for _, b := range bad {
		if got := safeNext(b); got != "" {
			t.Errorf("safeNext(%q) = %q, want empty", b, got)
		}
	}
}

func TestDeepLink_RedirectsToLoginWithNext(t *testing.T) {
	hs := newHarness(t, true)
	target := "/clusters/site-1/c-abc12?c=0b9e2f4c-8d1a-4b6e-9f3a-2c7d5e8f1a2b"
	rr := hs.do("GET", target, nil, nil)
	want := "/?next=" + url.QueryEscape(target)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != want {
		t.Fatalf("status %d location %q, want %q", rr.Code, rr.Header().Get("Location"), want)
	}
	body := hs.do("GET", want, nil, nil).Body.String()
	if !strings.Contains(body, `name="next" value="/clusters/site-1/c-abc12?c=0b9e2f4c-8d1a-4b6e-9f3a-2c7d5e8f1a2b"`) {
		t.Fatal("login form has no next field")
	}
	// Home is the default, so it needs no next.
	if rr := hs.do("GET", "/home", nil, nil); rr.Header().Get("Location") != "/" {
		t.Fatalf("home location %q", rr.Header().Get("Location"))
	}
}

func TestLogin_FollowsNext(t *testing.T) {
	hs := newHarness(t, true)
	next := "/clusters/site-1/c-abc12?agent=ns%2Fa"
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}, "next": {next}}, nil)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != next {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
	rr = hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}, "next": {"//evil.example/"}}, nil)
	if rr.Header().Get("Location") != "/home" {
		t.Fatalf("unsafe next followed: %q", rr.Header().Get("Location"))
	}
}

func TestLogin_FailureKeepsNext(t *testing.T) {
	hs := newHarness(t, true)
	hs.stub.result.OK = false
	next := "/clusters/site-1/c-abc12"
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}, "next": {next}}, nil)
	if want := "/?e=failed&next=" + url.QueryEscape(next); rr.Header().Get("Location") != want {
		t.Fatalf("location %q, want %q", rr.Header().Get("Location"), want)
	}
	rr = hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "next": {next}}, nil)
	if !strings.Contains(rr.Body.String(), `name="next" value="/clusters/site-1/c-abc12"`) {
		t.Fatal("empty-field re-render lost next")
	}
}

func TestIndex_LoggedInFollowsNext(t *testing.T) {
	hs := newHarness(t, true)
	c := hs.login(t)
	rr := hs.do("GET", "/?next="+url.QueryEscape("/clusters/site-1/c-abc12"), nil, c)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/clusters/site-1/c-abc12" {
		t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}

// Links opened from other sites (chat apps, mail, wikis) are cross-site
// navigations: a Strict cookie is not sent on them, so the user looked
// logged out and a second login ended the session the other tabs used.
func TestCookie_SameSiteLax(t *testing.T) {
	hs := newHarness(t, true)
	rr := hs.do("POST", "/login", url.Values{"username": {"jdoe"}, "password": {"pw"}}, nil)
	if sc := rr.Header().Get("Set-Cookie"); !strings.Contains(sc, "SameSite=Lax") {
		t.Fatalf("Set-Cookie %q", sc)
	}
}
