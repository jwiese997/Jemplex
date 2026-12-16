package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReview(t *testing.T) {
	makeTracker := func() *tracker {
		d := t.TempDir()
		return newTracker(filepath.Join(d, "history.json"), filepath.Join(d, "live.json"), 7)
	}
	t.Run("preserve", func(t *testing.T) {
		tr := makeTracker()
		if err := os.WriteFile(tr.histPath, []byte(`[{"id":1},`), 0600); err != nil {
			t.Fatal(err)
		}
		if tr.load() == nil {
			t.Fatal("expected malformed input")
		}
		if err := tr.save(); err == nil {
			t.Fatal("expected save to be blocked")
		}
		b, err := os.ReadFile(tr.histPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != `[{"id":1},` {
			t.Errorf("damaged history replaced with %s", b)
		}
	})
	t.Run("retry", func(t *testing.T) {
		tr := makeTracker()
		tr.dirty = true
		tr.histPath = filepath.Join(t.TempDir(), "missing", "history.json")
		if tr.save() == nil {
			t.Fatal("expected failure")
		}
		if !tr.isDirty() {
			t.Error("dirty flag lost after failed write")
		}
		tr.histPath = filepath.Join(t.TempDir(), "history.json")
		if err := tr.save(); err != nil || tr.isDirty() {
			t.Fatalf("retry failed: %v", err)
		}
	})
	t.Run("gap", func(t *testing.T) {
		tr := makeTracker()
		now := time.Now()
		tr.now = func() time.Time { return now }
		s := []session{{Server: "Plex", Key: "p-1", RatingKey: "p-a", State: "playing"}}
		tr.update("Plex", s)
		now = now.Add(time.Minute)
		tr.update("Plex", s)
		tr.pollFailed("Plex", errors.New("offline"))
		now = now.Add(time.Hour)
		tr.update("Plex", s)
		now = now.Add(time.Minute)
		tr.update("Plex", s)
		tr.update("Plex", nil)
		if got := tr.history[0].WatchedSec; got != 120 {
			t.Errorf("counted %d seconds including unverified gap, observed intervals total 120", got)
		}
	})
	t.Run("retention", func(t *testing.T) {
		tr := makeTracker()
		now := time.Now()
		tr.history = []play{{ID: 1, Stopped: now}, {ID: 2, Stopped: now.Add(-8 * 24 * time.Hour)}}
		tr.prune()
		if len(tr.history) != 1 || tr.history[0].ID != 1 {
			t.Errorf("expected only recent play, retained %d", len(tr.history))
		}
	})
	t.Run("names", func(t *testing.T) {
		tr := makeTracker()
		tr.history = []play{{Server: "Plex", User: "Sam", UserID: "1"}, {Server: "Emby", User: "Sam", UserID: "2"}}
		d := tr.snapshot(250, time.Second, []string{"Plex", "Emby"}, time.UTC)
		if len(d.Users) != 2 || d.History[0].User == d.History[1].User {
			t.Errorf("two accounts produced %d user rows", len(d.Users))
		}
	})
}
