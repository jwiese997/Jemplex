package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const sampleSessions = `{"MediaContainer":{"size":3,"Metadata":[
 {"sessionKey":"12","ratingKey":"501","type":"episode","title":"Pilot","grandparentTitle":"Show <One>","parentIndex":1,"index":3,
  "duration":3000000,"viewOffset":1500000,"grandparentThumb":"/library/metadata/400/thumb/1",
  "User":{"id":1,"title":"alice"},"Player":{"title":"Living Room","product":"Plex for Roku","platform":"Roku","state":"playing","local":true},
  "Session":{"id":"abc","bandwidth":12000,"location":"lan"},"grandparentArt":"/library/metadata/400/art/9",
  "Media":[{"videoResolution":"1080","bitrate":8000}]},
 {"sessionKey":"13","ratingKey":"777","type":"movie","title":"A Movie","year":"2021","duration":"6000000","viewOffset":60000,
  "thumb":"/library/metadata/777/thumb/2",
  "User":{"id":"2","title":"bob"},"Player":{"title":"iPhone","platform":"iOS","state":"paused","local":"0"},
  "Session":{"id":"def","bandwidth":4000,"location":"wan"},
  "TranscodeSession":{"videoDecision":"transcode","audioDecision":"copy"},
  "Media":[{"videoResolution":"4k"}]},
 {"sessionKey":"14","ratingKey":"900","type":"track","title":"Song","parentTitle":"Album","grandparentTitle":"Band",
  "duration":200000,"viewOffset":1000,"parentThumb":"/library/metadata/899/thumb/3",
  "User":{"id":"3","title":"carol"},"Player":{"title":"Plexamp","state":"playing"},
  "TranscodeSession":{"videoDecision":"","audioDecision":"copy"},
  "Media":[{"audioCodec":"flac","bitrate":900}]}
]}}`

func TestParseSessions(t *testing.T) {
	ss, err := parseSessions([]byte(sampleSessions))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 3 {
		t.Fatalf("got %d sessions", len(ss))
	}
	ep, mv, tr := ss[0], ss[1], ss[2]
	if ep.Art != "/library/metadata/400/art/9" {
		t.Errorf("art %q", ep.Art)
	}
	if ep.Key != "abc" || ep.Title != "Show <One>" || ep.Sub != "S1 · E3 — Pilot" || ep.Thumb != "/library/metadata/400/thumb/1" ||
		ep.User != "alice" || ep.Decision != "Direct Play" || ep.Quality != "1080p" || !ep.Local || ep.Bandwidth != 12000 {
		t.Errorf("episode: %+v", ep)
	}
	if mv.Year != 2021 || mv.Duration != 6000000 || mv.State != "paused" || mv.Decision != "Transcode" || mv.Quality != "4K" || mv.Local {
		t.Errorf("movie: %+v", mv)
	}
	if tr.Title != "Band" || tr.Sub != "Song — Album" || tr.Decision != "Direct Stream" || tr.Quality != "FLAC 900 kbps" || tr.Key != "sk-14" {
		t.Errorf("track: %+v", tr)
	}
	if _, err := parseSessions([]byte(`<MediaContainer/>`)); err == nil {
		t.Error("XML should be refused")
	}
	empty, err := parseSessions([]byte(`{"MediaContainer":{"size":0}}`))
	if err != nil || len(empty) != 0 {
		t.Errorf("empty: %v %v", empty, err)
	}
}

func TestCleanPlexURL(t *testing.T) {
	good := map[string]string{
		"https://plex.example.com":    "https://plex.example.com",
		" https://plex.example.com/ ": "https://plex.example.com",
		"http://plex.home.arpa:32400": "http://plex.home.arpa:32400",
	}
	for in, want := range good {
		if got, err := cleanPlexURL(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "plex.example.com", "ftp://x", "https://x/web", "https://x?X-Plex-Token=1", "https://u:p@x"} {
		if _, err := cleanPlexURL(in); err == nil {
			t.Errorf("%q should be refused", in)
		}
	}
}

// plexSessions parses the sample as plexClient.sessions would return it.
func plexSessions(t *testing.T) []session {
	t.Helper()
	ss, err := parseSessions([]byte(sampleSessions))
	if err != nil {
		t.Fatal(err)
	}
	for i := range ss {
		ss[i].Server, ss[i].Key, ss[i].RatingKey = "Plex", "p-"+ss[i].Key, "p-"+ss[i].RatingKey
	}
	return ss
}

func newTestTracker(t *testing.T, at *time.Time) *tracker {
	dir := t.TempDir()
	tr := newTracker(filepath.Join(dir, "history.json"), filepath.Join(dir, "live.json"), 365)
	tr.now = func() time.Time { return *at }
	return tr
}

func TestTrackerHistory(t *testing.T) {
	at := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	tr := newTestTracker(t, &at)
	ss := plexSessions(t)

	if !tr.update("Plex", ss) {
		t.Fatal("first poll should be a change")
	}
	at = at.Add(10 * time.Minute)
	if tr.update("Plex", ss) {
		t.Fatal("same streams should not be a change")
	}
	// bob's movie stays paused 10 more minutes; alice and carol stop.
	at = at.Add(10 * time.Minute)
	if !tr.update("Plex", ss[1:2]) {
		t.Fatal("ended streams should be a change")
	}
	if len(tr.history) != 2 {
		t.Fatalf("history has %d plays, want 2", len(tr.history))
	}
	if h := tr.history[0]; h.User != "alice" || h.WatchedSec != 600 || h.Percent != 50 {
		t.Errorf("alice's play: %+v", h)
	}
	// bob ends now: 20 min seen, 20 min paused (both polls after the first saw it paused).
	at = at.Add(5 * time.Second)
	tr.update("Plex", nil)
	if len(tr.history) != 2 {
		t.Fatalf("a stream that was paused the whole time should not be kept; history %d", len(tr.history))
	}

	// A play shorter than 30 seconds is dropped.
	tr.update("Plex", ss[:1])
	at = at.Add(20 * time.Second)
	tr.update("Plex", nil)
	if len(tr.history) != 2 {
		t.Fatalf("short play kept: %d", len(tr.history))
	}

	// Save and load back.
	if err := tr.save(); err != nil {
		t.Fatal(err)
	}
	tr2 := newTracker(tr.histPath, tr.livePath, 365)
	tr2.now = tr.now
	if err := tr2.load(); err != nil || len(tr2.history) != 2 || tr2.nextID != 3 {
		t.Fatalf("load: %v, %d plays, next %d", err, len(tr2.history), tr2.nextID)
	}
	if tr2.thumbFor("p-501") != "/library/metadata/400/thumb/1" || tr2.thumbFor("p-123") != "" {
		t.Error("thumbFor")
	}

	d := tr2.snapshot(10, 10*time.Second, []string{"Plex"}, time.UTC)
	if d.Totals.Plays != 2 || len(d.Users) != 2 || len(d.Days) != 30 || d.Days[29].Plays != 2 || len(d.TopShows) != 1 || d.TopShows[0].Thumb != "p-501" ||
		len(d.ByServer) != 1 || d.ByServer[0].Name != "Plex" || len(d.Servers) != 1 || d.Servers[0].OK {
		t.Errorf("snapshot: %+v", d)
	}
}

func TestTrackerKeepsStreamsWhenPlexIsDown(t *testing.T) {
	at := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	tr := newTestTracker(t, &at)
	ss := plexSessions(t)
	tr.update("Plex", ss)
	tr.pollFailed("Plex", context.DeadlineExceeded)
	if len(tr.liveNow()) != 3 || tr.errFor("Plex") == "" {
		t.Fatal("streams should stay while Plex is unreachable")
	}
}

func TestTrackerNextEpisodeSameSession(t *testing.T) {
	at := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	tr := newTestTracker(t, &at)
	ss := plexSessions(t)
	tr.update("Plex", ss[:1])
	at = at.Add(20 * time.Minute)
	tr.update("Plex", ss[:1])
	next := ss[0]
	next.RatingKey, next.Sub = "p-502", "S1 · E4 — Next"
	at = at.Add(10 * time.Second)
	tr.update("Plex", []session{next})
	if len(tr.history) != 1 || tr.history[0].RatingKey != "p-501" || tr.history[0].Server != "Plex" {
		t.Fatalf("autoplay should close the old episode: %+v", tr.history)
	}
	if l := tr.liveNow(); len(l) != 1 || l[0].RatingKey != "p-502" {
		t.Fatalf("live: %+v", l)
	}
}

func TestTrackerPrune(t *testing.T) {
	at := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	tr := newTestTracker(t, &at)
	tr.keep = 24 * time.Hour
	tr.history = []play{{ID: 1, Stopped: at.Add(-48 * time.Hour)}, {ID: 2, Stopped: at.Add(-time.Hour)}}
	tr.prune()
	if len(tr.history) != 1 || tr.history[0].ID != 2 {
		t.Fatalf("prune: %+v", tr.history)
	}
}

// checkCard mirrors HolyArrs' own CheckCard rules.
func checkCard(t *testing.T, c card) {
	t.Helper()
	if c.Title == "" || utf8.RuneCountInString(c.Title) > 200 || strings.ContainsAny(c.Title, "<>") {
		t.Errorf("bad title %q", c.Title)
	}
	if len(c.Rows) > 20 {
		t.Errorf("%d rows", len(c.Rows))
	}
	for _, r := range c.Rows {
		if r.Text == "" || utf8.RuneCountInString(r.Text) > 200 || utf8.RuneCountInString(r.Sub) > 200 || strings.ContainsAny(r.Text+r.Sub, "<>") {
			t.Errorf("bad row %+v", r)
		}
		if r.Link != "" && r.Link != activityLink {
			t.Errorf("bad link %q", r.Link)
		}
	}
	b, _ := json.Marshal(c)
	var back map[string]any
	if json.Unmarshal(b, &back) != nil || back["rows"] == nil {
		t.Errorf("rows must be a list: %s", b)
	}
}

func TestBuildCard(t *testing.T) {
	ss, _ := parseSessions([]byte(sampleSessions))
	var lives []live
	for _, s := range ss {
		lives = append(lives, live{session: s})
	}
	full := buildCard(cardDetail, lives, "", true)
	checkCard(t, full)
	if len(full.Rows) != 3 || !strings.Contains(full.Rows[0].Text, "Show ‹One›") || !strings.Contains(full.Rows[1].Sub, "Paused") {
		t.Errorf("full: %+v", full)
	}
	count := buildCard(cardCount, lives, "", true)
	checkCard(t, count)
	if len(count.Rows) != 1 || strings.Contains(count.Rows[0].Text+count.Rows[0].Sub, "alice") {
		t.Errorf("count only must not name anyone: %+v", count)
	}
	checkCard(t, buildCard(cardDetail, nil, "", false))
	checkCard(t, buildCard(cardDetail, nil, strings.Repeat("x<", 300), false))

	many := make([]live, 30)
	for i := range many {
		many[i] = live{session: session{Key: string(rune('a' + i)), Title: strings.Repeat("T", 300), User: "u", Player: "p", Decision: "Direct Play"}}
	}
	big := buildCard(cardDetail, many, "", false)
	checkCard(t, big)
	if len(big.Rows) != 20 || !strings.HasPrefix(big.Rows[19].Text, "and 11 more") {
		t.Errorf("rows: %d, last %q", len(big.Rows), big.Rows[len(big.Rows)-1].Text)
	}
}

func TestServeFile(t *testing.T) {
	at := time.Now()
	tr := newTestTracker(t, &at)
	ss := plexSessions(t)
	tr.update("Plex", ss)

	var posterCalls int
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "tok" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/photo/:/transcode" && r.URL.Query().Get("url") == "/library/metadata/777/thumb/2" {
			posterCalls++
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("JPEGDATA"))
			return
		}
		w.WriteHeader(404)
	}))
	defer plex.Close()

	a := &app{cfg: config{refresh: 10 * time.Second, servers: []serverCfg{{kind: "plex", name: "Plex", url: plex.URL, token: "tok"}}},
		tracker: tr, servers: []mediaServer{newPlexClient(plex.URL, "tok")}, posters: newPosterCache(10)}
	file := func(p string) feedAnswer {
		b, _ := json.Marshal(map[string]string{"path": p})
		return a.serveFile(context.Background(), job{ID: "1", Op: "file", Payload: b})
	}
	html := file("activity.html")
	if html.Status != 200 || !strings.Contains(string(html.Body), `window.__PNP = {"setup":`) ||
		!strings.Contains(string(html.Body), `"p-777":"data:image/jpeg;base64,`) || strings.Contains(string(html.Body), "<One>") ||
		strings.Contains(string(html.Body), "/*PNP_DATA*/") {
		t.Errorf("html must carry escaped data and posters: %d", html.Status)
	}
	posterCalls = 0
	js := file("live.js")
	if js.Status != 200 || !strings.HasPrefix(string(js.Body), "window.pnpReceive({") || strings.Contains(string(js.Body), "<One>") {
		t.Errorf("live.js must be escaped JS: %.120s", js.Body)
	}
	if f := file("img/p-777.jpg"); f.Status != 200 || string(f.Body) != "JPEGDATA" || f.Type != "image/jpeg" {
		t.Errorf("poster: %+v", f)
	}
	file("img/p-777.jpg")
	if posterCalls != 0 {
		t.Errorf("poster should be cached, Plex asked %d times", posterCalls)
	}
	for _, p := range []string{"img/p-123.jpg", "img/777.jpg", "img/x-777.jpg", "img/j-777.jpg", "img/../x.jpg", "../etc/passwd", "history.json", "img/p-777.png"} {
		if f := file(p); f.Status != 404 {
			t.Errorf("%s: %d", p, f.Status)
		}
	}
	// the answer HolyArrs reads: body as base64
	b, _ := json.Marshal(feedAnswer{Status: 200, Body: []byte("hi")})
	if string(b) != `{"status":200,"body":"aGk="}` {
		t.Errorf("answer json %s", b)
	}
}

func TestClipText(t *testing.T) {
	if got := clipText("a<b>c\nd", 200); got != "a‹b›c d" {
		t.Errorf("%q", got)
	}
	if got := clipText(strings.Repeat("é", 250), 200); utf8.RuneCountInString(got) != 200 || !strings.HasSuffix(got, "…") {
		t.Errorf("len %d", utf8.RuneCountInString(got))
	}
}

func TestOwnerHost(t *testing.T) {
	cases := map[string]struct {
		host string
		ok   bool
	}{
		"http://plex:32400":            {"plex:32400", true},
		"https://plex.example.com":     {"plex.example.com", true},
		"https://Plex.Example.com:443": {"plex.example.com", true},
		"http://mediaserver.lan:80":    {"mediaserver.lan", true},
		"http://192.168.1.5:32400":     {"192.168.1.5", false},
	}
	for in, want := range cases {
		h, ok := ownerHost(in)
		if h != want.host || ok != want.ok {
			t.Errorf("%s: got %q %v", in, h, ok)
		}
	}
}

func TestBlockedByHolyArrsProxy(t *testing.T) {
	// HolyArrs' proxy answers a refused plain-HTTP request with an empty 403.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	c := newPlexClient(proxy.URL, "tok")
	if _, err := c.sessions(context.Background()); err != errBlocked {
		t.Fatalf("want errBlocked, got %v", err)
	}
	// A 403 from Plex itself is not a block.
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Plex-Protocol", "1.0")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer plex.Close()
	if _, err := newPlexClient(plex.URL, "tok").sessions(context.Background()); err == errBlocked || err == nil {
		t.Fatalf("Plex's own 403 is not a block: %v", err)
	}
}

func TestSetupInfo(t *testing.T) {
	at := time.Now()
	tr := newTestTracker(t, &at)
	ch, _ := loadChoice(filepath.Join(t.TempDir(), "servers.json"))
	a := &app{tracker: tr, choice: ch, posters: newPosterCache(1), cfg: config{accent: "Ocean", look: "Light"}}
	if s := a.snapshot().Setup; !s.Needed || !s.Blocking || s.Asked || len(s.Chosen) != 0 {
		t.Errorf("first run: %+v", s)
	}
	a.cfg.servers = []serverCfg{
		{kind: "plex", name: "Plex", url: "http://plex:32400", token: "x"},
		{kind: "jellyfin", name: "Jellyfin", url: "http://jellyfin:8096"},
	}
	if s := a.snapshot().Setup; s.Asked || strings.Join(s.Chosen, ",") != "Plex,Jellyfin" {
		t.Errorf("suggests the servers with settings: %+v", s)
	}
	// The owner picks Plex and Emby; Jellyfin is left out even though it has settings.
	if err := ch.set(namesFromFlags("pe")); err != nil {
		t.Fatal(err)
	}
	tr.pollFailed("Plex", errBlocked)
	d := a.snapshot()
	s := d.Setup
	if !s.Asked || !s.Needed || !s.Blocking || len(s.Servers) != 2 || s.Servers[0].Problem != "blocked" || s.Servers[1].Name != "Emby" ||
		s.Servers[1].Problem != "missing" || strings.Join(s.Hosts, ",") != "plex:32400" || d.Accent != "Ocean" || len(d.Servers) != 1 {
		t.Errorf("Plex blocked, Emby missing: %+v %+v", s, d.Servers)
	}
	a.cfg.servers = append(a.cfg.servers, serverCfg{kind: "emby", name: "Emby", url: "https://emby.example.com", token: "y"})
	tr.update("Plex", nil)
	tr.pollFailed("Emby", errors.New("Emby said the API key is wrong (401)"))
	if s := a.snapshot().Setup; !s.Blocking || s.Servers[0].Problem != "" || s.Servers[1].Problem != "key" {
		t.Errorf("wrong key blocks: %+v", s)
	}
	tr.pollFailed("Emby", errors.New("dial tcp: connection refused"))
	if s := a.snapshot().Setup; s.Needed || s.Blocking || s.Servers[1].Problem != "down" {
		t.Errorf("a server that is down does not hide the page: %+v", s)
	}
	tr.update("Emby", nil)
	if s := a.snapshot().Setup; s.Needed || s.Blocking {
		t.Errorf("all good: %+v", s)
	}
	a.cfg.servers[0].url = "http://10.0.0.2:32400"
	tr.pollFailed("Plex", errBlocked)
	if s := a.snapshot().Setup; s.Servers[0].Problem != "ip" || slices.Contains(s.Hosts, "10.0.0.2") {
		t.Errorf("ip: %+v", s)
	}
	// The choice survives a restart.
	ch2, err := loadChoice(ch.path)
	if asked, use := ch2.state(); err != nil || !asked || strings.Join(use, ",") != "Plex,Emby" || ch2.uses("Jellyfin") {
		t.Errorf("reload: %v %v %v", err, asked, use)
	}
	if err := ch.set(nil); err == nil {
		t.Error("an empty choice must be refused")
	}
}

func TestUsePageSavesChoice(t *testing.T) {
	at := time.Now()
	tr := newTestTracker(t, &at)
	ch, _ := loadChoice(filepath.Join(t.TempDir(), "servers.json"))
	a := &app{tracker: tr, choice: ch, posters: newPosterCache(1), log: log.New(io.Discard, "", 0),
		cfg: config{refresh: 10 * time.Second, servers: []serverCfg{{kind: "plex", name: "Plex", url: "http://plex:32400", token: "x"}}}}
	tr.update("Jellyfin", []session{{Server: "Jellyfin", Key: "j-1", RatingKey: "j-2", Title: "T"}})
	file := func(p string) feedAnswer {
		b, _ := json.Marshal(map[string]string{"path": p})
		return a.serveFile(context.Background(), job{ID: "1", Op: "file", Payload: b})
	}
	if f := file("use-pe.html"); f.Status != 200 || !strings.Contains(string(f.Body), `"asked":true`) {
		t.Fatalf("use page: %d", f.Status)
	}
	if asked, use := ch.state(); !asked || strings.Join(use, ",") != "Plex,Emby" {
		t.Errorf("choice %v %v", asked, use)
	}
	if len(tr.liveNow()) != 0 {
		t.Error("Jellyfin's streams should go when it is no longer used")
	}
	if f := file("setup.html"); f.Status != 200 || !strings.Contains(string(f.Body), `"force":true`) {
		t.Errorf("setup page: %d", f.Status)
	}
	for _, p := range []string{"use-.html", "use-x.html", "use-pjex.html", "use-p.htm"} {
		if f := file(p); f.Status != 404 {
			t.Errorf("%s: %d", p, f.Status)
		}
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	t.Setenv(envURL, "")
	t.Setenv(envPlexTok, "")
	t.Setenv(envJfURL, "http://jellyfin:8096/")
	t.Setenv(envJfKey, "k")
	t.Setenv(envEmbyURL, "")
	t.Setenv(envEmbyKey, "")
	t.Setenv(envAccent, "")
	t.Setenv(envLook, "Purple")
	c, warn := loadConfig()
	if len(c.servers) != 1 || c.servers[0].name != "Jellyfin" || c.servers[0].url != "http://jellyfin:8096" || c.accent != "Plex gold" || c.look != "Dark" || len(warn) != 1 {
		t.Errorf("%+v %v", c, warn)
	}
	if cl := clientsFor(c.servers); len(cl) != 1 || cl[0].Name() != "Jellyfin" || cl[0].Prefix() != "j" {
		t.Errorf("clients %v", cl)
	}
	t.Setenv(envJfURL, "")
	t.Setenv(envJfKey, "")
	if c, warn := loadConfig(); len(c.servers) != 0 || len(warn) != 2 {
		t.Errorf("none: %+v %v", c, warn)
	}
}

func TestIsBlockedAndQuality(t *testing.T) {
	for _, m := range []string{
		`Get "https://x/status/sessions": Forbidden`,
		"dial tcp: lookup plex.example.com on 127.0.0.11:53: dial udp 127.0.0.11:53: socket: permission denied",
	} {
		if !isBlocked(errors.New(m)) {
			t.Errorf("should be blocked: %s", m)
		}
	}
	if isBlocked(errors.New("dial tcp 10.0.0.2:32400: connect: connection refused")) {
		t.Error("connection refused is not a block")
	}
	for in, want := range map[string]string{"480": "480p", "480p": "480p", "1080i": "1080i", "4k": "4K", "8K": "8K", "sd": "SD"} {
		m := plexMeta{}
		m.Media = append(m.Media, struct {
			VideoResolution flexStr `json:"videoResolution"`
			Bitrate         flexInt `json:"bitrate"`
			AudioCodec      string  `json:"audioCodec"`
			VideoCodec      string  `json:"videoCodec"`
		}{VideoResolution: flexStr(in)})
		if got := toSession(m).Quality; got != want {
			t.Errorf("%s: got %s", in, got)
		}
	}
}

const sampleJellyfin = `[
 {"Id":"s1","UserId":"u1","UserName":"riley","Client":"Jellyfin Web","DeviceName":"Firefox","RemoteEndPoint":"192.168.1.20",
  "PlayState":{"PositionTicks":12000000000,"IsPaused":false,"PlayMethod":"Transcode"},
  "TranscodingInfo":{"Bitrate":4000000,"Height":720,"IsVideoDirect":false,"IsAudioDirect":true},
  "NowPlayingItem":{"Id":"ab12","Name":"Rain","Type":"Episode","SeriesName":"Bluey","SeriesId":"ser9","SeriesPrimaryImageTag":"t",
   "ParentIndexNumber":3,"IndexNumber":12,"RunTimeTicks":4200000000,"Height":1080,"ImageTags":{"Primary":"x"},"ParentBackdropItemId":"ser9"}},
 {"Id":"s2","UserName":"sam","Client":"Android TV","DeviceName":"Shield","RemoteEndPoint":"8.8.8.8:5555",
  "PlayState":{"PositionTicks":0,"IsPaused":true,"PlayMethod":"DirectPlay"},
  "NowPlayingItem":{"Id":"m7","Name":"Dune","Type":"Movie","ProductionYear":2021,"RunTimeTicks":93600000000,"Height":2160,
   "ImageTags":{"Primary":"y"},"BackdropImageTags":["z"]}},
 {"Id":"s3","UserName":"morgan","Client":"Finamp","DeviceName":"iPhone",
  "PlayState":{"PositionTicks":100,"PlayMethod":"DirectStream"},
  "NowPlayingItem":{"Id":"tr1","Name":"Song","Type":"Audio","Album":"Album","AlbumId":"al1","AlbumPrimaryImageTag":"q","Artists":["Band"]}},
 {"Id":"idle","UserName":"nobody","Client":"Web"}
]`

func TestParseEmbySessions(t *testing.T) {
	ss, err := parseEmbySessions([]byte(sampleJellyfin), "Jellyfin", "j")
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 3 {
		t.Fatalf("idle sessions must be skipped: %d", len(ss))
	}
	ep, mv, tr := ss[0], ss[1], ss[2]
	if ep.Server != "Jellyfin" || ep.Key != "j-s1" || ep.RatingKey != "j-ab12" || ep.Title != "Bluey" || ep.Sub != "S3 · E12 — Rain" ||
		ep.Thumb != "/Items/ser9/Images/Primary" || ep.Art != "/Items/ser9/Images/Backdrop" || ep.Decision != "Transcode" ||
		ep.Quality != "720p" || ep.Bandwidth != 4000 || !ep.Local || ep.ViewOffset != 1200000 || ep.Duration != 420000 || ep.State != "playing" {
		t.Errorf("episode %+v", ep)
	}
	if mv.Type != "movie" || mv.Year != 2021 || mv.State != "paused" || mv.Decision != "Direct Play" || mv.Quality != "4K" || mv.Local ||
		mv.Thumb != "/Items/m7/Images/Primary" || mv.Art != "/Items/m7/Images/Backdrop" || mv.Player != "Shield" {
		t.Errorf("movie %+v", mv)
	}
	if tr.Type != "track" || tr.Title != "Band" || tr.Sub != "Song — Album" || tr.Thumb != "/Items/al1/Images/Primary" || tr.Decision != "Direct Stream" {
		t.Errorf("track %+v", tr)
	}
	if _, err := parseEmbySessions([]byte(`{"x":1}`), "Emby", "e"); err == nil {
		t.Error("not a list")
	}
}

func TestEmbyClients(t *testing.T) {
	var gotAuth, gotToken, gotImg string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Sessions":
			gotAuth, gotToken = r.Header.Get("Authorization"), r.Header.Get("X-Emby-Token")
			w.Header().Set("Server", "Kestrel")
			if !strings.Contains(gotAuth, `Token="jk"`) && gotToken != "ek" {
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, sampleJellyfin)
		case "/Items/ser9/Images/Primary":
			gotImg = r.URL.RawQuery
			w.Header().Set("Content-Type", "image/webp")
			w.Write([]byte("IMG"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	jf := newEmbyClient("jellyfin", srv.URL, "jk")
	if ss, err := jf.sessions(context.Background()); err != nil || len(ss) != 3 || !strings.HasPrefix(gotAuth, "MediaBrowser ") {
		t.Fatalf("jellyfin: %v %d %q", err, len(ss), gotAuth)
	}
	em := newEmbyClient("emby", srv.URL, "ek")
	if ss, err := em.sessions(context.Background()); err != nil || ss[0].Server != "Emby" || ss[0].Key != "e-s1" || gotToken != "ek" {
		t.Fatalf("emby: %v %+v %q", err, ss, gotToken)
	}
	if _, err := newEmbyClient("emby", srv.URL, "bad").sessions(context.Background()); err == nil || !strings.Contains(err.Error(), "API key") {
		t.Errorf("bad key: %v", err)
	}
	if b, typ, err := jf.image(context.Background(), "/Items/ser9/Images/Primary", 160, 240); err != nil || string(b) != "IMG" || typ != "image/webp" || !strings.Contains(gotImg, "maxHeight=240") {
		t.Errorf("image: %v %q %q", err, b, gotImg)
	}
	for _, bad := range []string{"/Users/1/Images/Primary", "/Items/../x/Images/Primary", "/Items/1/Images/Primary?x=1", "/library/metadata/1/thumb"} {
		if _, _, err := jf.image(context.Background(), bad, 1, 1); err == nil {
			t.Errorf("%s should be refused", bad)
		}
	}
	// HolyArrs' proxy refusing: empty 403 without a Server header.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer proxy.Close()
	if _, err := newEmbyClient("jellyfin", proxy.URL, "k").sessions(context.Background()); err != errBlocked {
		t.Errorf("want errBlocked, got %v", err)
	}
}

func TestMigrateFromPlexOnly(t *testing.T) {
	dir := t.TempDir()
	hp, lp := filepath.Join(dir, "history.json"), filepath.Join(dir, "live.json")
	now := time.Now()
	old := []map[string]any{{"id": 1, "user": "sam", "type": "movie", "title": "A", "rating_key": "84426", "stopped": now, "started": now.Add(-time.Hour)}}
	b, _ := json.Marshal(old)
	os.WriteFile(hp, b, 0o600)
	lb, _ := json.Marshal(map[string]any{"abc": map[string]any{"key": "abc", "rating_key": "9", "title": "B", "started": now}})
	os.WriteFile(lp, lb, 0o600)
	tr := newTracker(hp, lp, 365)
	if err := tr.load(); err != nil {
		t.Fatal(err)
	}
	if tr.history[0].Server != "Plex" || tr.history[0].RatingKey != "p-84426" {
		t.Errorf("history %+v", tr.history[0])
	}
	if l, ok := tr.live["p-abc"]; !ok || l.Server != "Plex" || l.RatingKey != "p-9" {
		t.Errorf("live %+v", tr.live)
	}
	// One server's poll never ends another server's streams.
	tr.update("Jellyfin", nil)
	if len(tr.live) != 1 {
		t.Errorf("Jellyfin's poll ended a Plex stream")
	}
}

func TestStreamControls(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	rec := func(s string) { mu.Lock(); calls = append(calls, s); mu.Unlock() }
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			io.WriteString(w, sampleSessions)
		case "/status/sessions/terminate":
			rec("plex stop " + r.URL.Query().Get("sessionId") + " reason=" + r.URL.Query().Get("reason"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer plex.Close()
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Kestrel")
		if r.URL.Path == "/Sessions" && r.Method == http.MethodGet {
			io.WriteString(w, sampleJellyfin)
			return
		}
		if r.Method != http.MethodPost { // posters and artwork
			w.WriteHeader(404)
			return
		}
		b, _ := io.ReadAll(r.Body)
		rec(r.Method + " " + r.URL.Path + " " + string(b))
		w.WriteHeader(204)
	}))
	defer jf.Close()

	at := time.Now()
	tr := newTestTracker(t, &at)
	ch, _ := loadChoice(filepath.Join(t.TempDir(), "servers.json"))
	a := &app{tracker: tr, choice: ch, posters: newPosterCache(4), log: log.New(io.Discard, "", 0),
		servers: []mediaServer{newPlexClient(plex.URL, "x"), newEmbyClient("jellyfin", jf.URL, "k")},
		cfg: config{refresh: 10 * time.Second, controls: true, servers: []serverCfg{
			{kind: "plex", name: "Plex", url: plex.URL, token: "x"}, {kind: "jellyfin", name: "Jellyfin", url: jf.URL, token: "k"}}}}
	for _, s := range a.servers {
		ss, err := s.sessions(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		tr.update(s.Name(), ss)
	}
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	file := func(p string) string {
		b, _ := json.Marshal(map[string]string{"path": p})
		f := a.serveFile(context.Background(), job{ID: "1", Op: "file", Payload: b})
		if f.Status != 200 {
			t.Fatalf("%s: %d", p, f.Status)
		}
		return string(f.Body)
	}
	notice := func(body string) notice {
		m := regexp.MustCompile(`window\.__PNP_NOTICE = (.*?);\r?\n`).FindStringSubmatch(body)
		var n notice
		if m == nil || json.Unmarshal([]byte(m[1]), &n) != nil {
			t.Fatalf("no notice in page")
		}
		return n
	}

	if n := notice(file("do~stop~p-abc~" + b64("Back soon ☕\nbye") + ".html")); !n.OK || !strings.Contains(n.Text, "Stopped alice's Show <One>, with your message") {
		t.Errorf("plex stop: %+v", n)
	}
	if n := notice(file("do~pause~p-abc~.html")); n.OK || !strings.Contains(n.Text, "Plex can't pause") {
		t.Errorf("plex pause must be refused: %+v", n)
	}
	if n := notice(file("do~pause~j-s1~.html")); !n.OK {
		t.Errorf("jellyfin pause: %+v", n)
	}
	start := time.Now()
	if n := notice(file("do~stop~j-s2~" + b64("Server maintenance") + ".html")); !n.OK {
		t.Errorf("jellyfin stop: %+v", n)
	}
	if time.Since(start) < 2*time.Second {
		t.Error("stop with a message should give the player a moment to show it")
	}
	if n := notice(file("do~message~j-s3~.html")); n.OK {
		t.Errorf("an empty message must be refused: %+v", n)
	}
	if n := notice(file("do~stop~j-nothere~.html")); n.OK || !strings.Contains(n.Text, "already ended") {
		t.Errorf("only live streams: %+v", n)
	}
	mu.Lock()
	got := strings.Join(calls, "\n")
	mu.Unlock()
	want := []string{
		"plex stop abc reason=Back soon ☕ bye",
		"POST /Sessions/s1/Playing/Pause {}",
		`POST /Sessions/s2/Message {"Header":"Message from the server","Text":"Server maintenance","TimeoutMs":15000}`,
		"POST /Sessions/s2/Playing/Stop {}",
	}
	if got != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	a.cfg.controls = false
	if n := notice(file("do~pause~j-s1~.html")); n.OK || !strings.Contains(n.Text, "turned off") {
		t.Errorf("controls off: %+v", n)
	}
	if d := a.snapshot(); len(d.Controls) != 0 {
		t.Errorf("no buttons when off: %v", d.Controls)
	}
	a.cfg.controls = true
	if d := a.snapshot(); strings.Join(d.Controls["Plex"], ",") != "stop" || len(d.Controls["Jellyfin"]) != 4 {
		t.Errorf("buttons: %v", d.Controls)
	}
	for _, p := range []string{"do~kill~j-s1~.html", "do~stop~x-s1~.html", "do~stop~j-s1~a+b.html", "do~stop~j-../x~.html"} {
		b, _ := json.Marshal(map[string]string{"path": p})
		if f := a.serveFile(context.Background(), job{ID: "1", Op: "file", Payload: b}); f.Status != 404 {
			t.Errorf("%s: %d", p, f.Status)
		}
	}
}

// A redirect must not carry the server's token to another address.
func TestRedirectKeepsTokenHome(t *testing.T) {
	var leaked sync.Map
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"X-Plex-Token", "X-Emby-Token", "Authorization"} {
			if r.Header.Get(h) != "" {
				leaked.Store(h, true)
			}
		}
		w.Write([]byte(`{}`))
	}))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/elsewhere?x=1", http.StatusFound)
	}))
	defer first.Close()

	ctx := context.Background()
	servers := []mediaServer{
		newPlexClient(first.URL, "secret-plex"),
		newEmbyClient("jellyfin", first.URL, "secret-jf"),
		newEmbyClient("emby", first.URL, "secret-emby"),
	}
	for _, s := range servers {
		_, err := s.sessions(ctx)
		if err == nil {
			t.Fatalf("%s: followed the redirect", s.Name())
		}
		if !strings.Contains(err.Error(), other.URL) || strings.Contains(err.Error(), "elsewhere") {
			t.Errorf("%s: unclear redirect error %q", s.Name(), err)
		}
	}
	leaked.Range(func(k, _ any) bool {
		t.Errorf("token header %v reached the redirect target", k)
		return true
	})
}
