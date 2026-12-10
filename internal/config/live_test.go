package config

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func watchSetup(t *testing.T, body string) (string, *LiveUI, *watchState, *bytes.Buffer, *slog.Logger, *Config) {
	t.Helper()
	p := writeConfig(t, body)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	l := NewLiveUI(c.UI)
	fp, _, _, _ := fingerprintLoad(p)
	st := &watchState{lastFP: fp}
	return p, l, st, &buf, log, c
}

func rewrite(t *testing.T, p, body string) {
	t.Helper()
	body = strings.ReplaceAll(body, "CAFILE", filepath.Join(filepath.Dir(p), "ca.pem"))
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWatch_AppliesUIChange(t *testing.T) {
	p, l, st, buf, log, c := watchSetup(t, minimal+"ui:\n  banner: old\n")
	rewrite(t, p, minimal+"ui:\n  banner: \"Maintenance tonight\"\n")
	l.poll(p, c.OtherDigest, st, log)
	if l.Get().Banner != "Maintenance tonight" {
		t.Fatalf("banner %q", l.Get().Banner)
	}
	out := buf.String()
	if strings.Count(out, "event=ui_reloaded") != 1 || !strings.Contains(out, "banner") {
		t.Fatalf("logs: %s", out)
	}
	buf.Reset()
	l.poll(p, c.OtherDigest, st, log)
	if buf.Len() != 0 {
		t.Fatalf("second poll logged: %s", buf.String())
	}
}

func TestWatch_LogsFailureOnce(t *testing.T) {
	p, l, st, buf, log, c := watchSetup(t, minimal+"ui:\n  banner: old\n")
	rewrite(t, p, minimal+"ui:\n  banner: old\n  feedback_url: \"http://x\"\n")
	for i := 0; i < 3; i++ {
		l.poll(p, c.OtherDigest, st, log)
	}
	if l.Get().Banner != "old" {
		t.Fatalf("banner %q", l.Get().Banner)
	}
	if n := strings.Count(buf.String(), "event=ui_reload_failed"); n != 1 {
		t.Fatalf("%d failures logged: %s", n, buf.String())
	}
}

func TestWatch_RecoversAfterFailure(t *testing.T) {
	good := minimal + "ui:\n  banner: old\n"
	p, l, st, buf, log, c := watchSetup(t, good)
	rewrite(t, p, minimal+"ui:\n  banner: old\n  feedback_url: \"http://x\"\n")
	l.poll(p, c.OtherDigest, st, log)
	rewrite(t, p, good)
	l.poll(p, c.OtherDigest, st, log)
	if l.Get().Banner != "old" {
		t.Fatalf("banner %q", l.Get().Banner)
	}
	if strings.Contains(buf.String(), "event=ui_reloaded") {
		t.Fatalf("reload logged for revert: %s", buf.String())
	}
	rewrite(t, p, minimal+"ui:\n  banner: new\n")
	l.poll(p, c.OtherDigest, st, log)
	if l.Get().Banner != "new" || strings.Count(buf.String(), "event=ui_reloaded") != 1 {
		t.Fatalf("banner %q logs %s", l.Get().Banner, buf.String())
	}
}

func TestWatch_MissingLogoKeepsOld(t *testing.T) {
	logo := filepath.Join(t.TempDir(), "logo.png")
	if err := os.WriteFile(logo, pngBytes(t), 0o600); err != nil {
		t.Fatal(err)
	}
	p, l, st, buf, log, c := watchSetup(t, minimal+"ui:\n  logo_file: "+logo+"\n")
	old := l.Get().Logo
	if len(old) == 0 {
		t.Fatal("no logo loaded")
	}
	os.Remove(logo)
	l.poll(p, c.OtherDigest, st, log)
	if !bytes.Equal(l.Get().Logo, old) {
		t.Fatal("logo changed")
	}
	if !strings.Contains(buf.String(), "event=ui_reload_failed") {
		t.Fatalf("logs: %s", buf.String())
	}
}

func TestWatch_ImageOnlyChange(t *testing.T) {
	logo := filepath.Join(t.TempDir(), "logo.png")
	if err := os.WriteFile(logo, pngBytes(t), 0o600); err != nil {
		t.Fatal(err)
	}
	p, l, st, buf, log, c := watchSetup(t, minimal+"ui:\n  logo_file: "+logo+"\n")
	oldSum := l.Get().LogoSum
	img := image.NewRGBA(image.Rect(0, 0, 2, 1))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logo, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	l.poll(p, c.OtherDigest, st, log)
	if l.Get().LogoSum == oldSum {
		t.Fatal("logo sum unchanged")
	}
	if !strings.Contains(buf.String(), "logo_file") {
		t.Fatalf("logs: %s", buf.String())
	}
}

func TestWatch_RestartNeeded(t *testing.T) {
	p, l, st, buf, log, c := watchSetup(t, minimal+"ui:\n  banner: old\n")
	rewrite(t, p, minimal+"api:\n  timeout: 5s\nui:\n  banner: new\n")
	l.poll(p, c.OtherDigest, st, log)
	l.poll(p, c.OtherDigest, st, log)
	if l.Get().Banner != "new" {
		t.Fatalf("banner %q", l.Get().Banner)
	}
	if n := strings.Count(buf.String(), "event=config_restart_needed"); n != 1 {
		t.Fatalf("%d restart warnings: %s", n, buf.String())
	}
}

func TestWatch_RestartNeededRearms(t *testing.T) {
	p, l, st, buf, log, c := watchSetup(t, minimal+"ui:\n  banner: a\n")
	step := func(body string, want int) {
		t.Helper()
		rewrite(t, p, body)
		l.poll(p, c.OtherDigest, st, log)
		if n := strings.Count(buf.String(), "event=config_restart_needed"); n != want {
			t.Fatalf("%d restart warnings, want %d: %s", n, want, buf.String())
		}
	}
	step(minimal+"api:\n  timeout: 5s\nui:\n  banner: a\n", 1)
	step(minimal+"api:\n  timeout: 5s\nui:\n  banner: b\n", 1)
	step(minimal+"ui:\n  banner: b\n", 1)
	step(minimal+"api:\n  timeout: 5s\nui:\n  banner: b\n", 2)
}

func TestWatch_StopsOnCancel(t *testing.T) {
	p, l, _, _, log, c := watchSetup(t, minimal)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Watch(ctx, p, c.OtherDigest, 5*time.Millisecond, log); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Watch did not stop")
	}
}

func TestLiveUI_ConcurrentGetSet(t *testing.T) {
	l := NewLiveUI(UIConfig{Banner: "a"})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				l.Set(UIConfig{Banner: "b"})
				_ = l.Get()
			}
		}()
	}
	wg.Wait()
}

func TestChangedUIKeys(t *testing.T) {
	a := UIConfig{Banner: "a"}
	b := UIConfig{Banner: "b", LogoSum: "x"}
	if got := strings.Join(ChangedUIKeys(a, b), ","); got != "banner,logo_file" {
		t.Fatalf("got %q", got)
	}
	if len(ChangedUIKeys(a, a)) != 0 {
		t.Fatal("keys for identical")
	}
}
