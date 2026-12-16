package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func recoveryTracker(t *testing.T) *tracker {
	t.Helper()
	dir := t.TempDir()
	tr := newTracker(filepath.Join(dir, "history.json"), filepath.Join(dir, "live.json"), 7)
	tr.now = func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) }
	return tr
}

func TestHistoryRecovery(t *testing.T) {
	for _, kind := range []string{"corrupt", "unreadable", "backup blocked", "missing"} {
		t.Run(kind, func(t *testing.T) {
			tr := recoveryTracker(t)
			backup := tr.histPath + ".20261216T120000.000000000Z.bak"
			bad := []byte(`[{"id":1},`)
			if kind == "unreadable" {
				if err := os.Mkdir(tr.histPath, 0700); err != nil {
					t.Fatal(err)
				}
			} else if kind != "missing" {
				if err := os.WriteFile(tr.histPath, bad, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "backup blocked" {
				if err := os.WriteFile(backup, []byte("existing"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := tr.load()
			warning := tr.snapshot(10, time.Second, nil, time.UTC).HistoryWarning
			if kind == "missing" {
				if err != nil || warning != "" {
					t.Fatal(err, warning)
				}
				return
			}
			if warning == "" || !bytes.Contains(activityHTML, []byte("d.history_warning")) {
				t.Fatal("missing page warning")
			}
			if kind == "corrupt" {
				if err != nil || !strings.Contains(warning, filepath.Base(backup)) || len(tr.history) != 0 {
					t.Fatal(err, warning)
				}
				if _, err := os.Stat(tr.histPath); !os.IsNotExist(err) {
					t.Fatal("original not moved")
				}
				b, err := os.ReadFile(backup)
				if err != nil || !bytes.Equal(b, bad) {
					t.Fatal("backup mismatch", err)
				}
				tr.history = []play{{ID: 1, Server: "Plex", Stopped: tr.now()}}
				if err := tr.save(); err != nil {
					t.Fatal(err)
				}
				next := newTracker(tr.histPath, tr.livePath, 7)
				next.now = tr.now
				if err := next.load(); err != nil || len(next.history) != 1 || next.historyWarning != warning {
					t.Fatal("fresh history did not survive restart", err)
				}
				return
			}
			if err == nil || tr.save() == nil || !strings.Contains(warning, "disabled") {
				t.Fatal("unsafe save", warning)
			}
			if kind == "backup blocked" {
				b, _ := os.ReadFile(tr.histPath)
				old, _ := os.ReadFile(backup)
				if !bytes.Equal(b, bad) || string(old) != "existing" {
					t.Fatal("overwrote source or backup")
				}
			}
		})
	}
}

func TestGapThreshold(t *testing.T) {
	for _, tc := range []struct {
		name            string
		refresh, gap    int
		restart, bridge bool
	}{
		{"short", 10, 30, false, true}, {"two minutes", 10, 120, false, true}, {"over two minutes", 10, 121, false, false},
		{"three polls", 60, 180, false, true}, {"over three polls", 60, 181, false, false}, {"restart", 60, 10, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := recoveryTracker(t)
			now := tr.now()
			clock := func() time.Time { return now }
			tr.now = clock
			tr.refresh = time.Duration(tc.refresh) * time.Second
			ss := []session{{Key: "p-1", RatingKey: "p-a", Server: "Plex", State: "playing"}}
			tr.update("Plex", ss)
			now = now.Add(time.Minute)
			tr.update("Plex", ss)
			if tc.restart {
				if err := tr.save(); err != nil {
					t.Fatal(err)
				}
				tr = newTracker(tr.histPath, tr.livePath, 7)
				tr.now = clock
				tr.refresh = time.Duration(tc.refresh) * time.Second
				if err := tr.load(); err != nil {
					t.Fatal(err)
				}
			} else {
				tr.pollFailed("Plex", errors.New("offline"))
			}
			now = now.Add(time.Duration(tc.gap) * time.Second)
			tr.update("Plex", ss)
			tr.update("Plex", nil)
			want := int64(60)
			if tc.bridge {
				want += int64(tc.gap)
			}
			if len(tr.history) != 1 || tr.history[0].WatchedSec != want {
				t.Fatalf("want %d seconds, got %+v", want, tr.history)
			}
		})
	}
}

func TestSaveLogInterval(t *testing.T) {
	tr := recoveryTracker(t)
	path := tr.histPath
	var buf bytes.Buffer
	a := app{tracker: tr, log: log.New(&buf, "", 0)}
	check := func(sec, want int) {
		t.Helper()
		if a.saveHistory(tr.now().Add(time.Duration(sec) * time.Second)) {
			t.Fatal("unexpected success")
		}
		if got := strings.Count(buf.String(), "could not save history"); got != want {
			t.Fatalf("at %d seconds got %d messages, want %d", sec, got, want)
		}
	}
	tr.histPath = filepath.Join(path, "missing", "history.json")
	check(0, 1)
	check(1, 1)
	check(299, 1)
	check(300, 2)
	check(301, 2)
	tr.histPath = path
	if !a.saveHistory(tr.now().Add(302 * time.Second)) {
		t.Fatal("retry failed")
	}
	tr.histPath = filepath.Join(path, "missing", "history.json")
	check(303, 3)
}
