package web

import (
	"net/http"
	"net/url"
	"strings"
)

// maxNext caps the length of a ?next= return path.
const maxNext = 2048

// safeNext returns raw when it is a portal page the user may be sent back to
// after signing in (/home, /feedback or a cluster page, with any query), else
// "". It accepts only a local path, so a crafted link cannot send the user to
// another site after login.
func safeNext(raw string) string {
	if len(raw) > maxNext || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.ContainsAny(raw, "\\\x00\r\n\t") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return ""
	}
	p := u.Path
	if p != "/home" && p != "/feedback" && !(strings.HasPrefix(p, "/clusters/") && len(p) > len("/clusters/")) {
		return ""
	}
	return raw
}

// loginURL is the login page with the given notice parameters and, when it
// is safe, the page to return to after signing in.
func loginURL(q url.Values, next string) string {
	if next = safeNext(next); next != "" {
		q.Set("next", next)
	}
	if len(q) == 0 {
		return "/"
	}
	return "/?" + q.Encode()
}

// returnTo is the page a GET request asked for, for ?next=, or "" for other
// methods and for /home (where login lands anyway).
func returnTo(r *http.Request) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ""
	}
	if r.URL.Path == "/home" && r.URL.RawQuery == "" {
		return ""
	}
	return r.URL.RequestURI()
}

// toLogin sends a request without a session to the login page, remembering
// the page it asked for so login can return there.
func (s *server) toLogin(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, loginURL(url.Values{}, returnTo(r)), http.StatusSeeOther)
}
