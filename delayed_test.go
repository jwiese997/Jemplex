package main

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"
)

type delayedServer struct {
	mediaServer
	started, release chan struct{}
	old              session
}

func (s *delayedServer) sessions(ctx context.Context) ([]session, error) {
	select {
	case <-s.started:
		return nil, nil
	default:
		close(s.started)
	}
	select {
	case <-s.release:
		return []session{s.old}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (s *delayedServer) control(context.Context, string, string, string) error { return nil }
func TestReviewDelayed(t *testing.T) {
	d := t.TempDir()
	tr := newTracker(filepath.Join(d, "h"), filepath.Join(d, "l"), 7)
	s := &delayedServer{newPlexClient("http://localhost", "x"), make(chan struct{}), make(chan struct{}), session{Key: "p-abc", Server: "Plex", RatingKey: "p-a"}}
	tr.update("Plex", []session{s.old})
	a := &app{tracker: tr, choice: &choice{}, servers: []mediaServer{s}, log: log.New(io.Discard, "", 0), cfg: config{controls: true, refresh: time.Hour}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); a.pollLoop(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-s.started:
	case <-ctx.Done():
		t.Fatal("no poll")
	}
	if n := a.doControl(ctx, "stop", "p", "abc", ""); !n.OK || len(tr.liveNow()) != 0 {
		t.Fatal(n)
	}
	close(s.release)
	for ctx.Err() == nil {
		if len(tr.liveNow()) > 0 {
			t.Fatal("stale poll restored stopped stream")
		}
		time.Sleep(time.Millisecond)
	}
}
