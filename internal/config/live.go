package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// LiveUI holds the current UIConfig and lets it be swapped while the portal
// runs. It is safe for concurrent use.
type LiveUI struct {
	p atomic.Pointer[UIConfig]
}

// NewLiveUI returns a LiveUI holding a copy of u.
func NewLiveUI(u UIConfig) *LiveUI {
	l := &LiveUI{}
	l.Set(u)
	return l
}

// Get returns the current UIConfig.
func (l *LiveUI) Get() UIConfig { return *l.p.Load() }

// Set replaces the current UIConfig with a copy of u.
func (l *LiveUI) Set(u UIConfig) { l.p.Store(&u) }

// watchState remembers what the watcher has already seen, so an unchanged or
// still-broken file is not reported again on every tick.
type watchState struct {
	lastFP      string
	warnedOther string
}

// fingerprintLoad reads the config at path and returns a fingerprint of the
// file and the images it references, plus the LoadUI results. The fingerprint
// also covers a failure, so the same error is not reported twice.
func fingerprintLoad(path string) (fp string, ui UIConfig, other string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "readerr:" + err.Error(), UIConfig{}, "", err
	}
	ui, other, err = LoadUI(path)
	sum := sha256.Sum256(raw)
	fp = hex.EncodeToString(sum[:])
	if err != nil {
		return fp + "err:" + err.Error(), UIConfig{}, "", err
	}
	return fp + ui.LogoSum + ui.FaviconSum, ui, other, nil
}

// Watch re-reads the ui: section of the config at path every interval until
// ctx is done. otherDigest is the startup Config.OtherDigest.
func (l *LiveUI) Watch(ctx context.Context, path string, otherDigest string, every time.Duration, log *slog.Logger) {
	fp, _, _, _ := fingerprintLoad(path)
	st := &watchState{lastFP: fp}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.poll(path, otherDigest, st, log)
		}
	}
}

// poll is one watcher tick.
func (l *LiveUI) poll(path, otherDigest string, st *watchState, log *slog.Logger) {
	fp, ui, other, err := fingerprintLoad(path)
	if fp == st.lastFP {
		return
	}
	st.lastFP = fp
	if err != nil {
		log.Error("ui reload failed; keeping previous values", "event", "ui_reload_failed", "err", err)
		return
	}
	if keys := ChangedUIKeys(l.Get(), ui); len(keys) > 0 {
		l.Set(ui)
		log.Info("ui reloaded", "event", "ui_reloaded", "keys", keys)
	}
	if other == otherDigest {
		st.warnedOther = ""
	} else if other != st.warnedOther {
		st.warnedOther = other
		log.Warn("config changed outside ui; restart to apply", "event", "config_restart_needed")
	}
}

// ChangedUIKeys returns the yaml names of the UIConfig fields that differ
// between a and b, in field order. A changed Logo or Favicon is reported as
// logo_file or favicon_file.
func ChangedUIKeys(a, b UIConfig) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	t := va.Type()
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if tag == "" || tag == "-" {
			continue
		}
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			keys = append(keys, tag)
		}
	}
	// Images are yaml:"-"; their sums stand in for the *_file keys.
	if a.LogoSum != b.LogoSum && !slices.Contains(keys, "logo_file") {
		keys = append(keys, "logo_file")
	}
	if a.FaviconSum != b.FaviconSum && !slices.Contains(keys, "favicon_file") {
		keys = append(keys, "favicon_file")
	}
	return keys
}
