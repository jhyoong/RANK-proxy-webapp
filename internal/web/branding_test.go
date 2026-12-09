package web

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withLogo rebuilds hs's handler with ui.logo_file loaded as logo.
func withLogo(t *testing.T, hs harness, logo []byte) http.Handler {
	t.Helper()
	cfg := *hs.srv.cfg
	cfg.UI.Logo = logo
	_, h, err := build(&cfg, hs.stub, hs.cl, hs.ch, hs.hist, hs.store, "v-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
	return rr
}

func TestBranding_Logo(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 2)))
	h := withLogo(t, newHarness(t, true), b.Bytes())

	page := get(h, "/").Body.String()
	i := strings.Index(page, `<img class="brand-logo" src="/brand/logo.png?v=`)
	if i < 0 || strings.Contains(page, `class="mark-glyph"`) {
		t.Fatalf("login page has no logo, or still the built-in mark:\n%s", page)
	}
	src := page[i+len(`<img class="brand-logo" src="`):]
	src = strings.ReplaceAll(src[:strings.IndexByte(src, '"')], "&amp;", "&")

	rr := get(h, src)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rr.Body.Bytes(), b.Bytes()) {
		t.Fatalf("logo: status %d type %q, %d bytes", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Len())
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("logo cache-control %q", cc)
	}
}

func TestBranding_NoLogo(t *testing.T) {
	hs := newHarness(t, true)
	page := hs.do("GET", "/", nil, nil).Body.String()
	if strings.Contains(page, "brand-logo") || !strings.Contains(page, `class="mark-glyph"`) {
		t.Fatalf("want the built-in mark:\n%s", page)
	}
	if rr := hs.do("GET", "/brand/logo.png", nil, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("logo without ui.logo_file: status %d", rr.Code)
	}
}

func TestBranding_Favicon(t *testing.T) {
	hs := newHarness(t, true)
	for _, page := range []string{"/", "/home"} {
		var body string
		if page == "/" {
			body = hs.do("GET", page, nil, nil).Body.String()
		} else {
			body = hs.do("GET", page, nil, hs.login(t)).Body.String()
		}
		if !strings.Contains(body, `<link rel="icon" href="/static/favicon.svg" type="image/svg+xml">`) {
			t.Fatalf("%s has no favicon link", page)
		}
	}
	rr := hs.do("GET", "/static/favicon.svg", nil, nil)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(rr.Body.String(), "#942DE7") {
		t.Fatalf("favicon: status %d type %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if rr := hs.do("GET", "/favicon.ico", nil, nil); rr.Code != http.StatusMovedPermanently || rr.Header().Get("Location") != "/static/favicon.svg" {
		t.Fatalf("/favicon.ico: status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}
