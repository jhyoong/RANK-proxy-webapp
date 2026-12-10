package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jhyoong/RANK-proxy-webapp/internal/config"
)

func sum12(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:6])
}

// withUI rebuilds hs's handler with the given ui section, returning the
// live holder so tests can swap it.
func withUI(t *testing.T, hs harness, ui config.UIConfig) (http.Handler, *config.LiveUI) {
	t.Helper()
	cfg := *hs.srv.cfg
	cfg.UI = ui
	live := config.NewLiveUI(ui)
	_, h, err := build(&cfg, live, hs.stub, hs.cl, hs.ch, hs.hist, hs.store, "v-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return h, live
}

// withLogo rebuilds hs's handler with ui.logo_file loaded as logo.
func withLogo(t *testing.T, hs harness, logo []byte) (http.Handler, *config.LiveUI) {
	return withUI(t, hs, config.UIConfig{Logo: logo, LogoSum: sum12(logo)})
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
	return rr
}

func TestBranding_Logo(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 2)))
	h, _ := withLogo(t, newHarness(t, true), b.Bytes())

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
	if rr := hs.do("GET", "/favicon.ico", nil, nil); rr.Code != http.StatusFound || rr.Header().Get("Location") != "/static/favicon.svg" {
		t.Fatalf("/favicon.ico: status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestBranding_CustomFavicon(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	h, _ := withUI(t, newHarness(t, true), config.UIConfig{Favicon: b.Bytes(), FaviconSum: sum12(b.Bytes())})
	page := get(h, "/").Body.String()
	url := "/brand/favicon.png?v=" + sum12(b.Bytes())
	if !strings.Contains(page, `<link rel="icon" href="`+url+`" type="image/png">`) {
		t.Fatalf("no custom favicon link:\n%s", page)
	}
	rr := get(h, url)
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rr.Body.Bytes(), b.Bytes()) {
		t.Fatalf("favicon: status %d type %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if rr := get(h, "/favicon.ico"); rr.Code != http.StatusFound || rr.Header().Get("Location") != url {
		t.Fatalf("/favicon.ico: status %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestBranding_LiveSwap(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 2)))
	h, live := withUI(t, newHarness(t, true), config.UIConfig{})
	live.Set(config.UIConfig{Logo: b.Bytes(), LogoSum: sum12(b.Bytes()), Banner: "Hello", BannerLevel: "info", LoginTitle: "Ask kagent"})
	page := get(h, "/").Body.String()
	for _, want := range []string{`<img class="brand-logo" src="/brand/logo.png?v=`, "Hello", "<h1>Ask kagent</h1>"} {
		if !strings.Contains(page, want) {
			t.Fatalf("after swap, page lacks %q:\n%s", want, page)
		}
	}
	if rr := get(h, "/brand/logo.png"); rr.Code != 200 {
		t.Fatalf("logo after swap: %d", rr.Code)
	}
	live.Set(config.UIConfig{BannerLevel: "info"})
	page = get(h, "/").Body.String()
	if !strings.Contains(page, `class="mark-glyph"`) || !strings.Contains(page, "<h1>"+config.UIConfig{}.Title()+"</h1>") {
		t.Fatalf("after reset, page:\n%s", page)
	}
	if rr := get(h, "/brand/logo.png"); rr.Code != http.StatusNotFound {
		t.Fatalf("logo after reset: %d", rr.Code)
	}
}

func TestBranding_FeedbackURLLive(t *testing.T) {
	h, live := withUI(t, newHarness(t, true), config.UIConfig{})
	live.Set(config.UIConfig{FeedbackURL: "https://forms.example/x"})
	if rr := get(h, "/feedback"); rr.Code != http.StatusFound || rr.Header().Get("Location") != "https://forms.example/x" {
		t.Fatalf("GET /feedback: %d %q", rr.Code, rr.Header().Get("Location"))
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/feedback", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("POST /feedback: %d", rr.Code)
	}
}

func TestBranding_ImageCacheOnlyForCurrentVersion(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 2)))
	img := b.Bytes()
	h, _ := withUI(t, newHarness(t, true), config.UIConfig{
		Logo: img, LogoSum: sum12(img), Favicon: img, FaviconSum: sum12(img),
	})
	for _, path := range []string{"/brand/logo.png", "/brand/favicon.png"} {
		cur := get(h, path+"?v="+sum12(img))
		if cc := cur.Header().Get("Cache-Control"); cur.Code != 200 || !strings.Contains(cc, "immutable") {
			t.Fatalf("%s current v: status %d cache-control %q", path, cur.Code, cc)
		}
		for _, q := range []string{"", "?v=stale0000000"} {
			rr := get(h, path+q)
			if rr.Code != 200 || rr.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rr.Body.Bytes(), img) {
				t.Fatalf("%s%s: status %d, %d bytes", path, q, rr.Code, rr.Body.Len())
			}
			if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("%s%s cache-control %q", path, q, cc)
			}
		}
	}
}
