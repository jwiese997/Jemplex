package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const geoSample = `<?xml version="1.0" encoding="UTF-8"?>
<location code="US" continent_code="NA" country="United States" city="Springfield" european_union_member="0" time_zone="America/Chicago" postal_code="62701" in_privacy_restricted_country="0" subdivisions="Illinois" coordinates="39.80, -89.64"/>`

func TestParseGeo(t *testing.T) {
	p, err := parseGeo([]byte(geoSample))
	if err != nil || p.Lat != 39.80 || p.Lon != -89.64 || p.Label() != "Springfield, Illinois" {
		t.Fatalf("got %+v %v", p, err)
	}
	if p := (place{City: "Lyon", Region: "Auvergne-Rhône-Alpes", Country: "France"}); p.Label() != "Lyon, Auvergne-Rhône-Alpes" {
		t.Errorf("label %q", p.Label())
	}
	if p := (place{Country: "France"}); p.Label() != "France" {
		t.Errorf("label %q", p.Label())
	}
	for _, bad := range []string{`<location coordinates=""/>`, `<location coordinates="0, 0"/>`, `<location coordinates="91, 10"/>`, `nope`,
		`<location coordinates="NaN, 5"/>`, `<location coordinates="5, nan"/>`, `<location coordinates="Inf, 5"/>`, `<location coordinates="5, -Infinity"/>`} {
		if _, err := parseGeo([]byte(bad)); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

// A NaN place must never reach the page: json.Marshal would fail and the
// whole page would render empty.
func TestNaNPlaceKeepsPageWorking(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<location city="Nowhere" coordinates="NaN, 5"/>`))
	}))
	defer srv.Close()
	g := newGeoCache("tok")
	g.base = srv.URL
	g.refresh(context.Background(), []string{"203.0.113.7"})
	if _, ok := g.get("203.0.113.7"); ok {
		t.Fatal("a NaN place was cached")
	}
	at := time.Now()
	tr := newTestTracker(t, &at)
	tr.update("Plex", []session{{Server: "Plex", Key: "p-1", RatingKey: "p-1", Type: "movie", Title: "Film", User: "riley", State: "playing", IP: "203.0.113.7"}})
	a := &app{tracker: tr, posters: newPosterCache(1), geo: g, cfg: config{viewerMap: true, refresh: 10 * time.Second}}
	if _, err := json.Marshal(a.snapshot()); err != nil {
		t.Fatalf("page data no longer encodes: %v", err)
	}
}

func TestPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"203.0.113.7": true, "8.8.8.8": true, "2001:4860::8888": true,
		"192.168.1.44": false, "10.0.0.2": false, "172.18.0.5": false, "127.0.0.1": false,
		"100.101.2.3": false, "fe80::1": false, "": false, "plex": false,
	} {
		if publicIP(ip) != want {
			t.Errorf("%s: want %v", ip, want)
		}
	}
}

func TestGeoCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Plex-Token") != "tok" || r.URL.Query().Get("ip_address") == "" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Query().Get("ip_address") == "198.51.100.9" {
			w.Write([]byte(`<location coordinates=""/>`))
			return
		}
		w.Write([]byte(geoSample))
	}))
	defer srv.Close()
	now := time.Now()
	g := newGeoCache("tok")
	g.base, g.now = srv.URL, func() time.Time { return now }
	ctx := context.Background()

	g.refresh(ctx, []string{"203.0.113.7", "192.168.1.5", "198.51.100.9", ""})
	if calls.Load() != 2 {
		t.Fatalf("private and empty addresses must not be looked up: %d calls", calls.Load())
	}
	if p, ok := g.get("203.0.113.7"); !ok || p.City != "Springfield" {
		t.Errorf("not cached: %+v", p)
	}
	if _, ok := g.get("198.51.100.9"); ok || g.problem() == "" {
		t.Errorf("unknown place must be a miss with a problem")
	}
	g.refresh(ctx, []string{"203.0.113.7", "198.51.100.9"})
	if calls.Load() != 2 {
		t.Errorf("fresh answers and recent misses must not be asked again: %d", calls.Load())
	}
	now = now.Add(geoRetry + time.Minute)
	g.refresh(ctx, []string{"203.0.113.7", "198.51.100.9"})
	if calls.Load() != 3 {
		t.Errorf("only the miss is retried after a while: %d", calls.Load())
	}
	now = now.Add(3 * geoKeep)
	g.refresh(ctx, nil)
	if _, ok := g.get("203.0.113.7"); ok {
		t.Errorf("old addresses must be forgotten")
	}
	none := newGeoCache("")
	none.base = srv.URL
	none.refresh(ctx, []string{"203.0.113.7"})
	if calls.Load() != 3 {
		t.Errorf("no token, no lookups")
	}
}

func TestViewerAddress(t *testing.T) {
	ss, err := parseSessions([]byte(`{"MediaContainer":{"Metadata":[
	 {"sessionKey":"1","ratingKey":"5","type":"movie","title":"M","User":{"title":"riley"},
	  "Player":{"title":"TV","address":"172.18.0.3","remotePublicAddress":"203.0.113.7","local":false},"Session":{"id":"a","location":"wan"}},
	 {"sessionKey":"2","ratingKey":"6","type":"movie","title":"N","User":{"title":"sam"},
	  "Player":{"title":"Phone","address":"198.51.100.9","local":false},"Session":{"id":"b","location":"wan"}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ss[0].IP != "203.0.113.7" || ss[1].IP != "198.51.100.9" {
		t.Errorf("addresses: %q %q", ss[0].IP, ss[1].IP)
	}
	b, _ := json.Marshal(ss[0])
	if strings.Contains(string(b), "203.0.113") {
		t.Errorf("the address must never be serialized: %s", b)
	}
	es, err := parseEmbySessions([]byte(`[{"Id":"x","UserName":"morgan","Client":"Web","DeviceName":"Firefox","RemoteEndPoint":"[2001:db8::5]:51234",
	  "NowPlayingItem":{"Id":"9","Name":"Film","Type":"Movie","RunTimeTicks":100},"PlayState":{"PositionTicks":10}}]`), "Jellyfin", "j")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 || es[0].IP != "2001:db8::5" {
		t.Errorf("emby address: %+v", es)
	}
}

func TestMapInfoAndPage(t *testing.T) {
	at := time.Now()
	tr := newTestTracker(t, &at)
	mk := func(key, user, ip string, local bool) session {
		return session{Server: "Plex", Key: key, RatingKey: "p-" + key, Type: "movie", Title: "Film " + key, User: user, Player: "TV", State: "playing", IP: ip, Local: local}
	}
	tr.update("Plex", []session{mk("p-1", "riley", "203.0.113.7", false), mk("p-2", "sam", "192.168.1.20", true), mk("p-3", "morgan", "198.51.100.9", false)})

	g := newGeoCache("tok")
	g.entries["203.0.113.7"] = geoEntry{p: place{Lat: 39.8, Lon: -89.6, City: "Springfield", Region: "Illinois"}, ok: true, at: at}
	a := &app{tracker: tr, posters: newPosterCache(1), geo: g, cfg: config{viewerMap: true, refresh: 10 * time.Second}}

	m := a.snapshot().Map
	if m.State != "on" || len(m.Points) != 1 || m.Points[0].User != "riley" || m.Points[0].Place != "Springfield, Illinois" ||
		len(m.Local) != 1 || m.Local[0].User != "sam" || len(m.Unknown) != 1 || m.Unknown[0].User != "morgan" {
		t.Fatalf("map: %+v", m)
	}

	file := func(p string) string {
		b, _ := json.Marshal(map[string]string{"path": p})
		return string(a.serveFile(context.Background(), job{ID: "1", Op: "file", Payload: b}).Body)
	}
	act, mp := file("activity.html"), file("map.html")
	for _, page := range []string{act, mp} {
		for _, ip := range []string{"203.0.113", "192.168.1.20", "198.51.100"} {
			if strings.Contains(page, ip) {
				t.Errorf("a viewer's address reached the page: %s", ip)
			}
		}
	}
	if !strings.Contains(act, "/*PNP_WORLD*/null") || strings.Contains(mp, "/*PNP_WORLD*/") || !strings.Contains(mp, `"states"`) {
		t.Errorf("only map.html carries the world outline")
	}

	a.cfg.viewerMap = false
	if s := a.snapshot().Map.State; s != "off" {
		t.Errorf("state %q", s)
	}
	a.cfg.viewerMap, a.geo = true, nil
	if s := a.snapshot().Map.State; s != "noplex" {
		t.Errorf("state %q", s)
	}

	// The saved live streams never hold an address either.
	if err := tr.save(); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(tr.liveNow()); strings.Contains(string(b), "203.0.113") {
		t.Errorf("address in saved data")
	}
}

func TestWorldOutline(t *testing.T) {
	var w struct {
		VB     []int  `json:"vb"`
		Land   string `json:"land"`
		States string `json:"states"`
	}
	if err := json.Unmarshal(worldJSON, &w); err != nil || len(w.VB) != 2 || w.VB[0] != 1440 || len(w.Land) < 10000 || len(w.States) < 1000 {
		t.Fatalf("world.json: %v", err)
	}
	if strings.ContainsAny(string(worldJSON), "<>&") {
		t.Errorf("world.json must be safe inside a script")
	}
}
