package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// geoBase is Plex's location lookup, the same one Tautulli uses. It takes a
// Plex token, so the viewer map needs Plex set up even for Jellyfin and Emby
// streams.
const geoBase = "https://plex.tv/api/v2/geoip"

// geoHost is the one website the plugin lists in access.hosts.
const geoHost = "plex.tv"

// place is where an address is, as near as Plex can tell.
type place struct {
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	City    string  `json:"city,omitempty"`
	Region  string  `json:"region,omitempty"`
	Country string  `json:"country,omitempty"`
}

// Label is "City, Region" or the best that is known.
func (p place) Label() string {
	var parts []string
	for _, s := range []string{p.City, p.Region} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 && p.Country != "" {
		parts = append(parts, p.Country)
	}
	if len(parts) == 1 && p.Country != "" && p.Country != parts[0] && p.Country != "United States" {
		parts = append(parts, p.Country)
	}
	return strings.Join(parts, ", ")
}

type geoEntry struct {
	p   place
	ok  bool
	at  time.Time
	err string
}

// geoCache looks addresses up with Plex and keeps the answers in memory only:
// viewers' addresses are never written to the data folder or put on the page.
type geoCache struct {
	mu      sync.Mutex
	token   string
	base    string
	client  *http.Client
	now     func() time.Time
	entries map[string]geoEntry
	busy    map[string]bool
	lastErr string
}

func newGeoCache(plexToken string) *geoCache {
	return &geoCache{token: plexToken, base: geoBase, client: mediaHTTPClient(), now: time.Now,
		entries: map[string]geoEntry{}, busy: map[string]bool{}}
}

const (
	geoKeep     = 24 * time.Hour
	geoRetry    = 30 * time.Minute
	geoPerRound = 8
)

// publicIP says whether an address is worth looking up: not a LAN, loopback
// or otherwise private address.
func publicIP(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!ip.IsUnspecified() && !ip.IsMulticast() && !(ip.To4() != nil && ip.To4()[0] == 100 && ip.To4()[1]&0xc0 == 64)
}

// get returns what is known about an address right now.
func (g *geoCache) get(ip string) (place, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[ip]
	return e.p, ok && e.ok
}

// problem is the last lookup error, for the page.
func (g *geoCache) problem() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastErr
}

// refresh looks up the addresses that have no fresh answer, a few at a time.
func (g *geoCache) refresh(ctx context.Context, ips []string) {
	if g.token == "" {
		return
	}
	g.mu.Lock()
	var todo []string
	now := g.now()
	for _, ip := range ips {
		if !publicIP(ip) || g.busy[ip] || len(todo) >= geoPerRound {
			continue
		}
		e, ok := g.entries[ip]
		if ok && ((e.ok && now.Sub(e.at) < geoKeep) || (!e.ok && now.Sub(e.at) < geoRetry)) {
			continue
		}
		g.busy[ip] = true
		todo = append(todo, ip)
	}
	g.mu.Unlock()
	for _, ip := range todo {
		p, err := g.lookup(ctx, ip)
		g.mu.Lock()
		delete(g.busy, ip)
		e := geoEntry{p: p, ok: err == nil, at: g.now()}
		if err != nil {
			e.err = err.Error()
			g.lastErr = e.err
		} else {
			g.lastErr = ""
		}
		g.entries[ip] = e
		g.mu.Unlock()
	}
	// Forget addresses no one has streamed from in a while.
	g.mu.Lock()
	for ip, e := range g.entries {
		if g.now().Sub(e.at) > 2*geoKeep {
			delete(g.entries, ip)
		}
	}
	g.mu.Unlock()
}

// geoXML is Plex's answer: <location city=".." subdivisions=".." country=".." coordinates="lat, lon"/>.
type geoXML struct {
	City         string `xml:"city,attr"`
	Subdivisions string `xml:"subdivisions,attr"`
	Country      string `xml:"country,attr"`
	Coordinates  string `xml:"coordinates,attr"`
}

func (g *geoCache) lookup(ctx context.Context, ip string) (place, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"?ip_address="+url.QueryEscape(ip), nil)
	if err != nil {
		return place{}, err
	}
	req.Header.Set("X-Plex-Token", g.token)
	req.Header.Set("X-Plex-Product", "Jemplex for HolyArrs")
	req.Header.Set("X-Plex-Client-Identifier", "jemplex")
	req.Header.Set("Accept", "application/xml")
	resp, err := g.client.Do(req)
	if err != nil {
		if isBlocked(err) {
			return place{}, errGeoBlocked
		}
		return place{}, quiet(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-Plex-Protocol") == "" && resp.ContentLength == 0:
		return place{}, errGeoBlocked
	case resp.StatusCode == http.StatusUnauthorized:
		return place{}, errors.New("Plex said the token is wrong (401)")
	case resp.StatusCode != http.StatusOK:
		return place{}, fmt.Errorf("Plex's location lookup answered %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return place{}, quiet(err)
	}
	return parseGeo(b)
}

var errGeoBlocked = errors.New("HolyArrs has not allowed Jemplex to reach plex.tv yet")

func parseGeo(b []byte) (place, error) {
	var x geoXML
	if err := xml.Unmarshal(b, &x); err != nil {
		return place{}, errors.New("Plex's location lookup sent something unexpected")
	}
	lat, lon, ok := parseCoords(x.Coordinates)
	if !ok {
		return place{}, errors.New("Plex doesn't know where this address is")
	}
	return place{Lat: lat, Lon: lon, City: x.City, Region: x.Subdivisions, Country: x.Country}, nil
}

func parseCoords(s string) (lat, lon float64, ok bool) {
	a, b, found := strings.Cut(s, ",")
	if !found {
		return 0, 0, false
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
	lon, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
	if err1 != nil || err2 != nil || math.IsNaN(lat) || math.IsNaN(lon) || lat < -90 || lat > 90 || lon < -180 || lon > 180 || (lat == 0 && lon == 0) {
		return 0, 0, false
	}
	return lat, lon, true
}
