package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"testing"
	"time"
)

func TestRecoveryNoticeLifecycle(t *testing.T) {
	tr := recoveryTracker(t)
	now := tr.now()
	restart := func() {
		tr = newTracker(tr.histPath, tr.livePath, 7)
		tr.now = func() time.Time { return now }
		if err := tr.load(); err != nil {
			t.Fatal(err)
		}
	}
	damage := func() {
		if err := os.WriteFile(tr.histPath, []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
		restart()
		if tr.recoveryID == "" {
			t.Fatal("missing recovery id")
		}
		if err := tr.save(); err != nil {
			t.Fatal(err)
		}
	}
	page := func(path string) []byte {
		a := app{tracker: tr, choice: &choice{}, posters: newPosterCache(4), log: log.New(io.Discard, "", 0), cfg: config{refresh: time.Minute}}
		b, _ := json.Marshal(map[string]string{"path": path})
		f := a.serveFile(context.Background(), job{Op: "file", Payload: b})
		if f.Status != 200 {
			t.Fatalf("status %d", f.Status)
		}
		return f.Body
	}
	damage()
	id := tr.recoveryID
	restart()
	if !bytes.Contains(page("activity.html"), []byte(`"recovery_id":"`+id+`"`)) {
		t.Fatal("notice missing after restart")
	}
	path := "dismiss-history-" + id + ".html"
	if err := os.Mkdir(tr.histPath+".ack", 0700); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(page(path), []byte("Could not save dismissal")) || tr.recoveryID != id {
		t.Fatal("failed dismissal hid warning")
	}
	if err := os.Remove(tr.histPath + ".ack"); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(page(path), []byte(`"recovery_id":`)) {
		t.Fatal("warning still visible")
	}
	restart()
	if tr.historyWarning != "" {
		t.Fatal("dismissal did not persist")
	}
	if b, err := os.ReadFile(tr.histPath + "." + id + ".bak"); err != nil || string(b) != "broken" {
		t.Fatal("backup lost")
	}
	now = now.Add(time.Minute)
	damage()
	newer := tr.recoveryID
	page(path)
	restart()
	if tr.recoveryID != newer || newer == id {
		t.Fatal("stale dismissal hid a new recovery")
	}
}

func TestSaveWarningUntilBothWritesSucceed(t *testing.T) {
	tr := recoveryTracker(t)
	if err := os.WriteFile(tr.histPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := tr.load(); err != nil {
		t.Fatal(err)
	}
	history, live := tr.histPath, tr.livePath
	check := func(failed bool) {
		t.Helper()
		if err := tr.save(); (err != nil) != failed {
			t.Fatal(err)
		}
		d := tr.snapshot(10, time.Minute, nil, time.UTC)
		if d.SaveFailed != failed || d.RecoveryID == "" || d.HistoryWarning == "" {
			t.Fatal("incorrect simultaneous warnings")
		}
		b, _ := json.Marshal(d)
		if bytes.Contains(b, []byte(`"save_failed":true`)) != failed {
			t.Fatal("wrong page data")
		}
	}
	tr.histPath = t.TempDir()
	check(true)
	tr.histPath = history
	tr.livePath = t.TempDir()
	check(true)
	tr.livePath = live
	check(false)
}
