package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type app struct {
	cfg     config
	log     *log.Logger
	tracker *tracker
	servers []mediaServer // the servers with an address and a key
	choice  *choice       // which servers the owner uses
	ha      *holyArrs     // nil in local test mode
	posters *posterCache
	geo     *geoCache // nil unless the viewer map is on and Plex is set up

	saveErr    string
	saveLogged time.Time
	lastCard   *card
	pollMu     sync.Mutex
	generation map[string]uint64
}

// Record request order without holding the lock during network I/O.
func (a *app) beginPoll(name string) uint64 {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	if a.generation == nil {
		a.generation = make(map[string]uint64)
	}
	a.generation[name]++
	return a.generation[name]
}

// run starts the server poller and the pages worker and waits for the stop.
func (a *app) run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); a.pollLoop(ctx) }()
	if a.ha != nil {
		wg.Add(1)
		go func() { defer wg.Done(); a.pagesLoop(ctx) }()
	}
	wg.Wait()
}

// Called by the poller, then once after all workers have stopped.
func (a *app) saveHistory(now time.Time) bool {
	if a.tracker.loadErr != nil {
		return false
	}
	if err := a.tracker.save(); err != nil {
		if msg := err.Error(); msg != a.saveErr || now.Sub(a.saveLogged) >= 5*time.Minute {
			a.log.Printf("could not save history: %v", err)
			a.saveErr, a.saveLogged = msg, now
		}
		return false
	}
	a.saveErr = ""
	return true
}

// pollLoop asks every server each refresh, keeps history and updates the
// Home card.
func (a *app) pollLoop(ctx context.Context) {
	if a.ha != nil {
		a.declarePages(ctx)
	}
	lastSave := time.Now()
	lastErr := map[string]string{}

	tick := time.NewTicker(a.cfg.refresh)
	defer tick.Stop()
	for {
		var wg sync.WaitGroup
		for _, srv := range a.servers {
			if !a.choice.uses(srv.Name()) {
				continue
			}
			wg.Add(1)
			go func(srv mediaServer) {
				defer wg.Done()
				gen := a.beginPoll(srv.Name())
				pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				ss, err := srv.sessions(pctx)
				cancel()
				if ctx.Err() != nil {
					return
				}
				name := srv.Name()
				a.pollMu.Lock()
				defer a.pollMu.Unlock()
				if gen != a.generation[name] || !a.choice.uses(name) {
					return
				}

				if err != nil {
					a.tracker.pollFailed(name, err)
					if err.Error() != lastErr[name] { // log each new problem once
						a.log.Printf("could not reach %s: %v", name, err)
						lastErr[name] = err.Error()
					}
					return
				}
				if lastErr[name] != "" {
					a.log.Printf("%s answers again", name)
					delete(lastErr, name)
				}
				if a.tracker.update(name, ss) {
					a.log.Printf("%s: %d stream(s) playing", name, len(ss))
				}
			}(srv)
		}
		wg.Wait()
		if ctx.Err() != nil {
			return
		}
		if (a.tracker.isDirty() || time.Since(lastSave) > 5*time.Minute) && a.saveHistory(time.Now()) {
			lastSave = time.Now()
		}
		a.pushCard(ctx)
		if a.geo != nil {
			var ips []string
			for _, l := range a.tracker.liveNow() {
				ips = append(ips, l.IP)
			}
			go a.geo.refresh(ctx, ips)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// declarePages tells HolyArrs about the Activity page, retrying until it
// works or the plugin stops.
func (a *app) declarePages(ctx context.Context) {
	pages := []map[string]string{{"id": "activity", "title": "Jemplex", "file": "activity.html"}}
	wait := time.Second
	for {
		err := a.ha.send(ctx, http.MethodPut, pagesHook, pages)
		if err == nil {
			a.log.Print("Activity page is ready under Plugins")
			return
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRefused) {
			a.log.Printf("HolyArrs refused the page (%v); approve the pages.add permission on the Plugins page", err)
			return
		}
		a.log.Printf("could not add the Activity page yet: %v", err)
		if !sleep(ctx, wait) {
			return
		}
		wait = min(wait*2, time.Minute)
	}
}

// pushCard sends the Home card when it changed. With the card off nothing
// is sent, and HolyArrs shows no widget for this plugin.
func (a *app) pushCard(ctx context.Context) {
	if a.ha == nil || a.cfg.cardMode == cardOff {
		return
	}
	perr := ""
	if st := a.setup(); st.Blocking {
		perr = "Finish setting up: open Plugins, then Jemplex, for the steps"
	} else {
		perr = a.snapshot().Error
	}
	c := buildCard(a.cfg.cardMode, a.tracker.liveNow(), perr, len(a.servers) > 1)
	if a.lastCard != nil && reflect.DeepEqual(*a.lastCard, c) {
		return
	}
	if err := a.ha.send(ctx, http.MethodPut, widgetHook, c); err != nil {
		if ctx.Err() == nil {
			a.log.Printf("could not update the Home card: %v", err)
		}
		return
	}
	a.lastCard = &c
}

// ---- pages hook: serves the Activity page's files ----

// feedAnswer is what HolyArrs expects back for a page file; Body is sent as
// base64, which is how Go writes a []byte in JSON.
type feedAnswer struct {
	Status int    `json:"status"`
	Type   string `json:"type,omitempty"`
	Body   []byte `json:"body,omitempty"`
}

const pageWorkers = 6

func (a *app) pagesLoop(ctx context.Context) {
	slots := make(chan struct{}, pageWorkers)
	var wait time.Duration
	for ctx.Err() == nil {
		began := time.Now()
		j, err := a.ha.next(ctx, pagesHook)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errRefused) {
				wait = time.Minute
				a.log.Printf("HolyArrs refused the page hook; approve pages.add on the Plugins page. Asking again in %s", wait)
			} else {
				wait = min(max(2*wait, time.Second), time.Minute)
				a.log.Printf("HolyArrs did not answer the page hook (%v); asking again in %s", err, wait)
			}
			if !sleep(ctx, wait) {
				return
			}
			continue
		}
		wait = 0
		if j == nil {
			if time.Since(began) < time.Second && !sleep(ctx, time.Second) {
				return
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func(j job) {
			defer func() { <-slots }()
			ans := a.serveFile(ctx, j)
			if err := a.ha.reply(ctx, pagesHook, j.ID, ans, ""); err != nil && ctx.Err() == nil {
				a.log.Printf("could not answer a page request: %v", err)
			}
		}(*j)
	}
}

// Image keys are a server prefix and that server's item id, like p-123 or
// j-4f2a...; the page only ever asks for keys the plugin handed it.
var (
	// do~<action>~<stream key>~<message, base64url>.html: a button on the page.
	doPath     = regexp.MustCompile(`^do~(stop|pause|resume|message)~([pje])-([0-9A-Za-z_-]{1,80})~([A-Za-z0-9_-]*)\.html$`)
	usePath    = regexp.MustCompile(`^use-([pje]{1,3})\.html$`)
	posterPath = regexp.MustCompile(`^img/([pje]-[0-9A-Za-z]{1,64})\.jpg$`)
	artPath    = regexp.MustCompile(`^art/([pje]-[0-9A-Za-z]{1,64})\.jpg$`)
)

func (a *app) serveFile(ctx context.Context, j job) feedAnswer {
	if j.Op != "file" {
		return feedAnswer{Status: http.StatusNotFound}
	}
	var in struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(j.Payload, &in) != nil {
		return feedAnswer{Status: http.StatusBadRequest}
	}
	switch in.Path {
	case "activity.html":
		return feedAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: a.pageHTML(ctx, false)}
	case "map.html": // the same page, opened on the Map tab, with the world outline in it
		page := bytes.Replace(a.pageHTML(ctx, false), []byte("/*PNP_WORLD*/null"), worldJSON, 1)
		return feedAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: page}
	case "setup.html": // "Change servers": the setup screen, from the start
		return feedAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: a.pageHTML(ctx, true)}
	case "live.js":
		return feedAnswer{Status: http.StatusOK, Type: "text/javascript; charset=utf-8", Body: a.liveJS()}
	}
	if stamp, ok := strings.CutPrefix(in.Path, "dismiss-history-"); ok && strings.HasSuffix(stamp, ".html") {
		stamp = strings.TrimSuffix(stamp, ".html")
		if _, err := time.Parse(recoveryLayout, stamp); err != nil {
			return feedAnswer{Status: http.StatusNotFound}
		}
		err := a.tracker.dismissRecovery(stamp)
		page := a.pageHTML(ctx, false)
		if err != nil {
			a.log.Printf("could not dismiss recovery warning: %v", err)
			nb, _ := json.Marshal(notice{Text: "Could not save dismissal. Check disk space and folder permissions."})
			page = bytes.Replace(page, []byte("/*PNP_NOTICE*/null"), nb, 1)
		}
		return feedAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: page}
	}
	if m := doPath.FindStringSubmatch(in.Path); m != nil {
		n := a.doControl(ctx, m[1], m[2], m[3], m[4])
		page := a.pageHTML(ctx, false)
		nb, _ := json.Marshal(n)
		page = bytes.Replace(page, []byte("/*PNP_NOTICE*/null"), nb, 1)
		return feedAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: page}
	}
	if m := usePath.FindStringSubmatch(in.Path); m != nil {
		// The setup screen saves which servers the owner uses by opening
		// use-<letters>.html, such as use-pj.html for Plex and Jellyfin. Only
		// this choice travels this way: never an address or a key.
		names := namesFromFlags(m[1])
		if err := a.choice.set(names); err != nil {
			a.log.Printf("could not save the server choice: %v", err)
		} else {
			a.log.Printf("using %s", strings.Join(names, ", "))
			for _, s := range allServers {
				if !slices.Contains(names, s.name) {
					a.tracker.dropServer(s.name)
				}
			}
		}
		return feedAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: a.pageHTML(ctx, false)}
	}
	if m := posterPath.FindStringSubmatch(in.Path); m != nil {
		return a.servePoster(ctx, m[1])
	}
	if m := artPath.FindStringSubmatch(in.Path); m != nil {
		return a.serveArt(ctx, m[1])
	}
	return feedAnswer{Status: http.StatusNotFound}
}

// notice is the result of a button, shown once on the page.
type notice struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// doControl runs one stream control from the page. It acts only on a stream
// that is playing now, on a server in use, with controls turned on.
func (a *app) doControl(ctx context.Context, action, prefix, id, msg64 string) notice {
	if !a.cfg.controls {
		return notice{Text: "Stream controls are turned off in the plugin's settings."}
	}
	key := prefix + "-" + id
	var target *live
	for _, l := range a.tracker.liveNow() {
		if l.Key == key {
			l := l
			target = &l
		}
	}
	if target == nil {
		return notice{Text: "That stream has already ended."}
	}
	srv := a.serverFor(key)
	if srv == nil || !a.choice.uses(srv.Name()) {
		return notice{Text: "That server isn't in use."}
	}
	if !slices.Contains(controlsFor(srv.Name()), action) {
		return notice{Text: srv.Name() + " can't " + action + " a stream from the server."}
	}
	if prefix == "p" && strings.HasPrefix(id, "sk-") {
		return notice{Text: "Plex didn't give this stream an id it can stop."}
	}
	msg := ""
	if len(msg64) > 1100 { // 200 characters, even in a wide alphabet, fit well under this
		return notice{Text: "That message is too long."}
	}
	if msg64 != "" {
		b, err := base64.RawURLEncoding.DecodeString(msg64)
		if err != nil || !utf8.Valid(b) {
			return notice{Text: "The message could not be read."}
		}
		msg = cleanMessage(string(b))
	}
	cctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	err := srv.control(cctx, action, id, msg)
	cancel()
	what := map[string]string{"stop": "Stopped", "pause": "Paused", "resume": "Resumed", "message": "Sent a message to"}[action]
	who := target.User + "'s " + target.Title
	if err != nil {
		a.log.Printf("%s: could not %s a stream: %v", srv.Name(), action, err)
		return notice{Text: "Couldn't " + action + " " + who + ": " + err.Error()}
	}
	a.log.Printf("%s: %s a stream from the Jemplex page", srv.Name(), strings.ToLower(what))
	// Ask the server again so the page shows the change right away.
	gen := a.beginPoll(srv.Name())
	pctx, cancel2 := context.WithTimeout(ctx, 2*time.Second)
	if ss, err := srv.sessions(pctx); err == nil {
		a.pollMu.Lock()
		if gen == a.generation[srv.Name()] && a.choice.uses(srv.Name()) {
			a.tracker.update(srv.Name(), ss)
		}
		a.pollMu.Unlock()
	}
	cancel2()
	text := what + " " + who
	if msg != "" && action == "stop" {
		text += ", with your message"
	}
	return notice{OK: true, Text: text + "."}
}

// cleanMessage keeps a message to one tidy line of at most 200 characters.
func cleanMessage(m string) string {
	m = strings.Join(strings.FieldsFunc(m, func(r rune) bool { return r < ' ' || r == 0x7f }), " ")
	m = strings.TrimSpace(m)
	if r := []rune(m); len(r) > 200 {
		m = string(r[:200])
	}
	return m
}

// serverNames lists the servers in use that have settings, in order.
func (a *app) serverNames() []string {
	names := []string{}
	for _, s := range a.cfg.servers {
		if a.choice.uses(s.name) {
			names = append(names, s.name)
		}
	}
	return names
}

func (a *app) snapshot() pageData {
	d := a.tracker.snapshot(250, a.cfg.refresh, a.serverNames(), time.Local)
	d.Accent, d.Look = a.cfg.accent, a.cfg.look
	d.Controls = map[string][]string{}
	if a.cfg.controls {
		for _, n := range d.ServerNames() {
			d.Controls[n] = controlsFor(n)
		}
	}
	d.Setup = a.setup()
	d.Map = a.mapInfo(d.Live)
	return d
}

// isAuthErr says whether a server refused the token or key: something the
// owner fixes in the settings, unlike a server that is down for a moment.
func isAuthErr(msg string) bool {
	return strings.Contains(msg, "token is wrong") || strings.Contains(msg, "API key is wrong")
}

// setup says what the owner still has to do, server by server. Until the
// owner has chosen their servers, or while a chosen server is not set up,
// the page shows only the setup.
func (a *app) setup() setupInfo {
	asked, chosen := a.choice.state()
	s := setupInfo{Asked: asked, Chosen: chosen, Servers: []serverSetup{}, Hosts: []string{}}
	if !asked {
		// Suggest the servers that already have settings.
		for _, c := range a.cfg.servers {
			s.Chosen = append(s.Chosen, c.name)
		}
		s.Needed, s.Blocking = true, true
		return s
	}
	for _, name := range chosen {
		st := serverSetup{Name: name}
		var c *serverCfg
		for i := range a.cfg.servers {
			if a.cfg.servers[i].name == name {
				c = &a.cfg.servers[i]
			}
		}
		hostOK := false
		if c != nil && c.url != "" {
			st.Host, hostOK = ownerHost(c.url)
			if hostOK && !slices.Contains(s.Hosts, st.Host) {
				s.Hosts = append(s.Hosts, st.Host)
			}
		}
		err := a.tracker.errFor(name)
		switch {
		case c == nil:
			st.Problem = "missing"
		case c.url == "":
			st.Problem, st.Detail = "address", firstNonEmpty(c.urlErr, "not set")
		case c.token == "":
			st.Problem = "token"
		case a.tracker.working(name):
			st.Problem = ""
		case !hostOK: // a number like 192.168.1.5: HolyArrs never allows it
			st.Problem = "ip"
		case err == errBlocked.Error():
			st.Problem = "blocked"
		case isAuthErr(err):
			st.Problem, st.Detail = "key", err
		case err != "":
			st.Problem, st.Detail = "down", err
		default:
			st.Problem = "waiting"
		}
		switch st.Problem {
		case "", "down", "waiting":
		default:
			s.Needed = true
		}
		s.Servers = append(s.Servers, st)
	}
	s.Blocking = s.Needed
	return s
}

// pageHTML is the Activity page with its data and posters baked in. HolyArrs
// runs plugin pages in a sandbox that may run inline script but can't load
// other files, so everything the page shows travels inside it, and the page
// reloads itself to refresh.
func (a *app) pageHTML(ctx context.Context, force bool) []byte {
	d := a.snapshot()
	if force {
		d.Setup.Force, d.Setup.Needed, d.Setup.Blocking = true, true, true
	}
	data, err := json.Marshal(d) // escapes <, > and &, so safe inside a script
	if err != nil {
		data = []byte("null")
	}
	imgs, _ := json.Marshal(a.posterURIs(ctx, d))
	out := bytes.Replace(activityHTML, []byte("/*PNP_DATA*/null"), data, 1)
	return bytes.Replace(out, []byte("/*PNP_IMG*/{}"), imgs, 1)
}

// posterURIs returns data: URIs for the posters the page shows (live streams
// and the top lists), fetching any missing ones within a short time.
func (a *app) posterURIs(ctx context.Context, d pageData) map[string]string {
	want := []string{}
	seen := map[string]bool{}
	add := func(rk string) {
		if rk != "" && !seen[rk] && len(want) < 40 {
			seen[rk] = true
			want = append(want, rk)
		}
	}
	for _, l := range d.Live {
		add(l.RatingKey)
	}
	for _, list := range [][]countStat{d.TopShows, d.TopMovies, d.TopMusic} {
		for _, c := range list {
			add(c.Thumb)
		}
	}
	type pic struct{ key, rk string }
	pics := make([]pic, 0, len(want)+len(d.Live))
	for _, rk := range want {
		pics = append(pics, pic{rk, rk})
	}
	for _, l := range d.Live {
		if l.Art != "" {
			pics = append(pics, pic{"a" + l.RatingKey, l.RatingKey})
		}
	}
	out := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	fctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	slots := make(chan struct{}, 6)
	for _, pc := range pics {
		wg.Add(1)
		go func(pc pic) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			var f feedAnswer
			if pc.key == pc.rk {
				f = a.servePoster(fctx, pc.rk)
			} else {
				f = a.serveArt(fctx, pc.rk)
			}
			if f.Status != http.StatusOK {
				return
			}
			uri := "data:" + f.Type + ";base64," + base64.StdEncoding.EncodeToString(f.Body)
			mu.Lock()
			out[pc.key] = uri
			mu.Unlock()
		}(pc)
	}
	wg.Wait()
	return out
}

// liveJS is the page's data as a script (kept for testing and other hosts).
func (a *app) liveJS() []byte {
	b, err := json.Marshal(a.snapshot())
	if err != nil {
		b = []byte("null")
	}
	out := make([]byte, 0, len(b)+64)
	out = append(out, "window.pnpReceive("...)
	out = append(out, b...)
	out = append(out, ");\n"...)
	return out
}

// serverFor finds the server a marked key belongs to.
func (a *app) serverFor(key string) mediaServer {
	p := prefixOf(key)
	for _, s := range a.servers {
		if s.Prefix() == p {
			return s
		}
	}
	return nil
}

func (a *app) servePoster(ctx context.Context, key string) feedAnswer {
	if b, typ, ok := a.posters.get(key); ok {
		return feedAnswer{Status: http.StatusOK, Type: typ, Body: b}
	}
	thumb := a.tracker.thumbFor(key)
	if thumb == "" {
		return feedAnswer{Status: http.StatusNotFound}
	}
	return a.fetchImage(ctx, key, key, thumb, 160, 240)
}

// serveArt sends a small backdrop for a title playing now.
func (a *app) serveArt(ctx context.Context, key string) feedAnswer {
	ck := "a" + key
	if b, typ, ok := a.posters.get(ck); ok {
		return feedAnswer{Status: http.StatusOK, Type: typ, Body: b}
	}
	art := a.tracker.artFor(key)
	if art == "" {
		return feedAnswer{Status: http.StatusNotFound}
	}
	return a.fetchImage(ctx, ck, key, art, 480, 270)
}

func (a *app) fetchImage(ctx context.Context, cacheKey, itemKey, path string, w, h int) feedAnswer {
	srv := a.serverFor(itemKey)
	if srv == nil {
		return feedAnswer{Status: http.StatusNotFound}
	}
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	b, typ, err := srv.image(pctx, path, w, h)
	if err != nil {
		return feedAnswer{Status: http.StatusNotFound}
	}
	if typ != "image/png" && typ != "image/webp" {
		typ = "image/jpeg"
	}
	a.posters.put(cacheKey, b, typ)
	return feedAnswer{Status: http.StatusOK, Type: typ, Body: b}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ---- small poster cache in memory ----

type posterCache struct {
	mu    sync.Mutex
	max   int
	order []string
	m     map[string]poster
}

type poster struct {
	b   []byte
	typ string
	at  time.Time
}

func newPosterCache(n int) *posterCache { return &posterCache{max: n, m: map[string]poster{}} }

func (c *posterCache) get(k string) ([]byte, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.m[k]
	if !ok || time.Since(p.at) > 24*time.Hour {
		return nil, "", false
	}
	return p.b, p.typ, true
}

func (c *posterCache) put(k string, b []byte, typ string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[k]; !ok {
		c.order = append(c.order, k)
	}
	c.m[k] = poster{b: b, typ: typ, at: time.Now()}
	for len(c.order) > c.max {
		delete(c.m, c.order[0])
		c.order = c.order[1:]
	}
}
