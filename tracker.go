package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// minWatch is the least watching time a stream needs to be kept in history,
// like Tautulli's default of ignoring very short plays.
const minWatch = 30 * time.Second

// historyMax caps the history file whatever the keep-days setting says.
const historyMax = 20000

// live is a stream being watched, with the times the plugin saw.
type live struct {
	session
	Started  time.Time `json:"started"`
	LastSeen time.Time `json:"last_seen"`
	GapMs    int64     `json:"gap_ms,omitempty"`
	PausedMs int64     `json:"paused_ms"`
}

// play is one finished stream in the history.
type play struct {
	ID         int64     `json:"id"`
	Server     string    `json:"server"`
	User       string    `json:"user"`
	UserID     string    `json:"user_id,omitempty"`
	Type       string    `json:"type"`
	Title      string    `json:"title"`
	Sub        string    `json:"sub,omitempty"`
	Year       int       `json:"year,omitempty"`
	Library    string    `json:"library,omitempty"`
	RatingKey  string    `json:"rating_key,omitempty"`
	Thumb      string    `json:"thumb,omitempty"`
	Player     string    `json:"player"`
	Platform   string    `json:"platform,omitempty"`
	Product    string    `json:"product,omitempty"`
	Local      bool      `json:"local"`
	Decision   string    `json:"decision"`
	Quality    string    `json:"quality,omitempty"`
	Started    time.Time `json:"started"`
	Stopped    time.Time `json:"stopped"`
	WatchedSec int64     `json:"watched_sec"`
	PausedSec  int64     `json:"paused_sec"`
	Percent    int       `json:"percent"`
}

type tracker struct {
	mu       sync.Mutex
	histPath string
	livePath string
	keep     time.Duration
	now      func() time.Time

	live           map[string]*live
	history        []play // oldest first
	nextID         int64
	dirty          bool
	loadErr        error
	historyWarning string
	recoveryID     string
	saveFailed     bool
	refresh        time.Duration

	errs     map[string]string    // server name -> last error, gone when its last poll worked
	lastPoll map[string]time.Time // server name -> last successful poll
}

func newTracker(histPath, livePath string, keepDays int) *tracker {
	return &tracker{
		histPath: histPath,
		livePath: livePath,
		keep:     time.Duration(keepDays) * 24 * time.Hour,
		now:      time.Now,
		live:     map[string]*live{},
		nextID:   1,
		errs:     map[string]string{},
		lastPoll: map[string]time.Time{},
	}
}

func (t *tracker) load() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loadErr = nil
	t.historyWarning = ""
	t.recoveryID = ""
	if b, err := os.ReadFile(t.histPath); err == nil {
		var h []play
		if err := json.Unmarshal(b, &h); err != nil {
			// Keep the original bytes until the move has succeeded.
			stamp := t.now().UTC().Format(recoveryLayout)
			backup := t.histPath + "." + stamp + ".bak"
			if moveErr := backupHistory(t.histPath, backup); moveErr != nil {
				t.loadErr = moveErr
				t.historyWarning = "Jemplex couldn't back up damaged history.json. Saving is disabled. Check the data folder and restart Jemplex."
			} else {
				t.history = []play{}
				t.nextID = 1
				t.dirty = true
				t.showRecovery(stamp)
			}
		} else {
			t.history = h
			for _, p := range h {
				t.nextID = max(t.nextID, p.ID+1)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.loadErr = err
		t.historyWarning = "Jemplex couldn't read history.json. Saving is disabled. Check file permissions and restart Jemplex."
	}
	if t.loadErr == nil && t.recoveryID == "" {
		t.restoreRecovery()
	}
	if b, err := os.ReadFile(t.livePath); err == nil {
		var l map[string]*live
		if err := json.Unmarshal(b, &l); err == nil && l != nil {
			t.live = l
		}
	}
	t.migrate()
	t.prune()

	return t.loadErr
}

const recoveryLayout = "20060102T150405.000000000Z"

func (t *tracker) showRecovery(stamp string) {
	t.recoveryID = stamp
	t.historyWarning = "Jemplex moved damaged history.json to " + filepath.Base(t.histPath) + "." + stamp + ".bak and started fresh. Dismissing this notice keeps the backup."
}

// The backup itself is the recovery record, even if the disk filled before
// another file could be written. Only dismissals need a separate write.
func (t *tracker) restoreRecovery() {
	entries, err := os.ReadDir(filepath.Dir(t.histPath))
	if err != nil {
		return
	}
	prefix := filepath.Base(t.histPath) + "."
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		stamp, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || e.IsDir() {
			continue
		}
		stamp, ok = strings.CutSuffix(stamp, ".bak")
		if !ok {
			continue
		}
		if _, err := time.Parse(recoveryLayout, stamp); err != nil {
			continue
		}
		ack, _ := os.ReadFile(t.histPath + ".ack")
		if string(ack) != stamp {
			t.showRecovery(stamp)
		}
		return
	}
}

func (t *tracker) dismissRecovery(stamp string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A stale page cannot dismiss a newer recovery or a disabled-save warning.
	if stamp == "" || stamp != t.recoveryID {
		return nil
	}
	if err := writeAtomic(t.histPath+".ack", []byte(stamp)); err != nil {
		return err
	}
	t.recoveryID, t.historyWarning = "", ""
	return nil
}

// Reserve the destination so even a repeated timestamp cannot replace a backup.
func backupHistory(path, backup string) error {
	f, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err == nil {
		err = os.Rename(path, backup)
	}
	if err != nil {
		os.Remove(backup)
	}
	return err
}

// migrate brings data from 1.1 and older, which only knew Plex, up to date:
// it marks plays and streams as Plex's and their keys with Plex's prefix.
func (t *tracker) migrate() {
	for i := range t.history {
		p := &t.history[i]
		if p.Server == "" {
			p.Server = "Plex"
			if p.RatingKey != "" && prefixOf(p.RatingKey) != "p" {
				p.RatingKey = "p-" + p.RatingKey
			}
			t.dirty = true
		}
	}
	for k, l := range t.live {
		if l.Server == "" {
			delete(t.live, k)
			l.Server = "Plex"
			l.Key = "p-" + l.Key
			if l.RatingKey != "" {
				l.RatingKey = "p-" + l.RatingKey
			}
			t.live[l.Key] = l
			t.dirty = true
		}
	}
}

// save writes history and live streams, each through a temp file.
func (t *tracker) save() (err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A failed load leaves the original file available for manual recovery.
	if t.loadErr != nil {
		return t.loadErr
	}
	defer func() { t.saveFailed = err != nil }()
	t.dirty = true
	hb, err1 := json.Marshal(t.history)
	lb, err2 := json.Marshal(t.live)

	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if err := writeAtomic(t.histPath, hb); err != nil {
		return err
	}
	if err := writeAtomic(t.livePath, lb); err != nil {
		return err
	}
	t.dirty = false
	return nil
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}

	defer os.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// pollFailed records that a server could not be asked. Its live streams are
// kept as they are, so a short outage does not end anyone's play.
func (t *tracker) pollFailed(server string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.errs[server] = err.Error()
}

// working says whether a server's last poll worked.
func (t *tracker) working(server string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, polled := t.lastPoll[server]
	return polled && t.errs[server] == ""
}

// dropServer forgets a server's live streams and state, when the owner stops
// using it. Its history stays.
func (t *tracker) dropServer(server string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, l := range t.live {
		if l.Server == server {
			delete(t.live, k)
			t.dirty = true
		}
	}
	delete(t.errs, server)
	delete(t.lastPoll, server)
}

// errFor is a server's last error, "" when its last poll worked.
func (t *tracker) errFor(server string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.errs[server]
}

// update takes one successful poll of one server. It reports whether
// anything a viewer would see changed (a stream started or ended).
func (t *tracker) update(server string, now []session) (changed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	at := t.now()
	_, polledBefore := t.lastPoll[server]
	seen := map[string]bool{}
	for _, s := range now {
		seen[s.Key] = true
		l, ok := t.live[s.Key]
		if !ok || l.RatingKey != s.RatingKey {
			if ok { // same session, new item (autoplay next episode)
				t.finish(l, l.LastSeen)
			}
			t.live[s.Key] = &live{session: s, Started: at, LastSeen: at}
			changed = true
			continue
		}
		// Bridge brief poll failures only when both samples show playback.
		// A restored session never counts time while Jemplex was stopped.
		gap := at.Sub(l.LastSeen)
		bridge := gap <= max(2*time.Minute, 3*t.refresh) && l.State == "playing" && s.State == "playing"
		if !polledBefore || (t.errs[server] != "" && !bridge) {
			l.GapMs += max(int64(0), gap.Milliseconds())
			t.dirty = true
		} else if l.State == "paused" {
			l.PausedMs += at.Sub(l.LastSeen).Milliseconds()
		}
		l.session = s
		l.LastSeen = at
	}
	var ended []string
	for k, l := range t.live {
		if l.Server == server && !seen[k] {
			ended = append(ended, k)
		}
	}
	sort.Strings(ended) // history order does not depend on map order
	for _, k := range ended {
		t.finish(t.live[k], t.live[k].LastSeen)
		delete(t.live, k)
		changed = true
	}
	delete(t.errs, server)
	t.lastPoll[server] = at
	t.dirty = t.dirty || changed
	t.prune()
	return changed
}

// finish moves one stream into the history when it was watched long enough.
func (t *tracker) finish(l *live, stopped time.Time) {
	total := stopped.Sub(l.Started)
	watched := total - time.Duration(l.PausedMs+l.GapMs)*time.Millisecond
	if watched < minWatch {
		return
	}
	pct := 0
	if l.Duration > 0 {
		pct = int(min(100, l.ViewOffset*100/l.Duration))
	}
	t.history = append(t.history, play{
		ID: t.nextID, Server: l.Server, User: l.User, UserID: l.UserID, Type: l.Type, Title: l.Title, Sub: l.Sub,
		Year: l.Year, Library: l.Library, RatingKey: l.RatingKey, Thumb: l.Thumb,
		Player: l.Player, Platform: l.Platform, Product: l.Product, Local: l.Local,
		Decision: l.Decision, Quality: l.Quality, Started: l.Started, Stopped: stopped,
		WatchedSec: int64(watched / time.Second), PausedSec: l.PausedMs / 1000, Percent: pct,
	})
	t.nextID++
	t.dirty = true
}

// prune drops history older than keep, and anything past historyMax.
func (t *tracker) prune() {
	cut := t.now().Add(-t.keep)
	// A server returning after an outage can report an older stop last.
	before := len(t.history)
	t.history = slices.DeleteFunc(t.history, func(p play) bool { return !p.Stopped.After(cut) })
	if before != len(t.history) {
		t.dirty = true
	}
	if n := len(t.history) - historyMax; n > 0 {
		sort.SliceStable(t.history, func(i, j int) bool { return t.history[i].Stopped.Before(t.history[j].Stopped) })
		t.history = append([]play(nil), t.history[n:]...)
		t.dirty = true
	}
}

func (t *tracker) isDirty() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dirty
}

// liveNow lists current streams, oldest first.
func (t *tracker) liveNow() []live {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]live, 0, len(t.live))
	for _, l := range t.live {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Started.Equal(out[j].Started) {
			return out[i].Key < out[j].Key
		}
		return out[i].Started.Before(out[j].Started)
	})
	return out
}

// artFor finds the backdrop of a title playing now.
func (t *tracker) artFor(ratingKey string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.live {
		if l.RatingKey == ratingKey && l.Art != "" {
			return l.Art
		}
	}
	return ""
}

// thumbFor finds the Plex image path for a rating key the plugin has seen,
// so posters are only ever fetched for titles it knows about.
func (t *tracker) thumbFor(ratingKey string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.live {
		if l.RatingKey == ratingKey && l.Thumb != "" {
			return l.Thumb
		}
	}
	for i := len(t.history) - 1; i >= 0; i-- {
		if t.history[i].RatingKey == ratingKey && t.history[i].Thumb != "" {
			return t.history[i].Thumb
		}
	}
	return ""
}

// ---- what the Activity page shows ----

type userStat struct {
	User       string `json:"user"`
	Plays      int    `json:"plays"`
	WatchedSec int64  `json:"watched_sec"`
	Last       string `json:"last"`
	LastAt     int64  `json:"last_at"`
}

type countStat struct {
	Name  string `json:"name"`
	Plays int    `json:"plays"`
	Thumb string `json:"thumb,omitempty"` // rating key to ask for a poster
}

type dayStat struct {
	Day   string  `json:"day"` // 2026-12-01
	Plays int     `json:"plays"`
	Hours float64 `json:"hours"`
}

type pageLive struct {
	live
	StartedAt int64 `json:"started_at"`
}

type pagePlay struct {
	play
	StartedAt int64 `json:"started_at"`
	StoppedAt int64 `json:"stopped_at"`
}

// serverSetup is one server's open setup step.
type serverSetup struct {
	Name    string `json:"name"`
	Problem string `json:"problem"` // "", "missing", "address", "token", "ip", "blocked", "key", "down", "waiting"
	Detail  string `json:"detail,omitempty"`
	Host    string `json:"host,omitempty"`
}

type setupInfo struct {
	Needed   bool          `json:"needed"`
	Blocking bool          `json:"blocking"` // show only the setup
	Asked    bool          `json:"asked"`    // the owner has chosen their servers
	Force    bool          `json:"force"`    // "Change servers": start at the choice
	Chosen   []string      `json:"chosen"`   // servers in use (or suggested)
	Servers  []serverSetup `json:"servers"`  // every chosen server; problem "" when it works
	Hosts    []string      `json:"hosts"`    // every configured host, for the allow command
}

// serverStat is one server's state for the page header.
type serverStat struct {
	Name       string `json:"name"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	LastPollAt int64  `json:"last_poll_at,omitempty"`
	Streams    int    `json:"streams"`
}

type pageData struct {
	RecoveryID     string              `json:"recovery_id,omitempty"`
	SaveFailed     bool                `json:"save_failed,omitempty"`
	HistoryWarning string              `json:"history_warning,omitempty"`
	Setup          setupInfo           `json:"setup"`
	Accent         string              `json:"accent"`
	Look           string              `json:"look"`
	GeneratedAt    int64               `json:"generated_at"`
	RefreshSec     int                 `json:"refresh_sec"`
	Error          string              `json:"error,omitempty"`
	LastPollAt     int64               `json:"last_poll_at,omitempty"`
	Configured     bool                `json:"configured"`
	Servers        []serverStat        `json:"servers"`
	Controls       map[string][]string `json:"controls"` // server -> buttons it offers
	Live           []pageLive          `json:"live"`
	Bandwidth      int                 `json:"bandwidth_kbps"`
	Users          []userStat          `json:"users"`
	TopShows       []countStat         `json:"top_shows"`
	TopMovies      []countStat         `json:"top_movies"`
	TopMusic       []countStat         `json:"top_music"`
	Platforms      []countStat         `json:"platforms"`
	ByServer       []countStat         `json:"by_server"`
	Days           []dayStat           `json:"days"`
	Totals         struct {
		Plays      int   `json:"plays"`
		WatchedSec int64 `json:"watched_sec"`
		Plays30    int   `json:"plays_30"`
		Watched30  int64 `json:"watched_30_sec"`
		Since      int64 `json:"since,omitempty"`
	} `json:"totals"`
	History []pagePlay `json:"history"` // newest first
	Map     mapInfo    `json:"map"`
}

// ServerNames lists the servers on the page, in order.
func (d pageData) ServerNames() []string {
	out := make([]string, 0, len(d.Servers))
	for _, s := range d.Servers {
		out = append(out, s.Name)
	}
	return out
}

// snapshot builds everything the page shows. servers names the servers in
// use, in order; historyN caps the history list.
func (t *tracker) snapshot(historyN int, refresh time.Duration, servers []string, loc *time.Location) pageData {
	lives := t.liveNow()
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	d := pageData{RecoveryID: t.recoveryID, SaveFailed: t.saveFailed, HistoryWarning: t.historyWarning, GeneratedAt: now.Unix(), RefreshSec: int(refresh / time.Second), Configured: len(servers) > 0}
	streams := map[string]int{}
	d.Live = make([]pageLive, 0, len(lives))
	for _, l := range lives {
		d.Live = append(d.Live, pageLive{live: l, StartedAt: l.Started.Unix()})
		d.Bandwidth += l.Bandwidth
		streams[l.Server]++
	}
	var errs []string
	d.Servers = []serverStat{}
	for _, name := range servers {
		st := serverStat{Name: name, Error: t.errs[name], Streams: streams[name]}
		if at, ok := t.lastPoll[name]; ok {
			st.LastPollAt = at.Unix()
			d.LastPollAt = max(d.LastPollAt, st.LastPollAt)
		}
		st.OK = st.Error == "" && st.LastPollAt > 0
		if st.Error != "" && st.Error != errBlocked.Error() {
			errs = append(errs, name+": "+st.Error)
		}
		d.Servers = append(d.Servers, st)
	}
	d.Error = strings.Join(errs, " · ")

	cut30 := now.Add(-30 * 24 * time.Hour)
	type account struct{ server, id, name string }
	keyFor := func(p play) account {
		k := account{server: p.Server, id: p.UserID}
		if k.id == "" {
			k.name = p.User
		}
		return k
	}
	users := map[account]*userStat{}
	counts := map[string]int{}
	sameServer := map[[2]string]int{}
	shows, movies, music, plats, bySrv := map[string]*countStat{}, map[string]*countStat{}, map[string]*countStat{}, map[string]*countStat{}, map[string]*countStat{}
	days := map[string]*dayStat{}
	bump := func(m map[string]*countStat, name, rk string) {
		if name == "" {
			return
		}
		c := m[name]
		if c == nil {
			c = &countStat{Name: name}
			m[name] = c
		}
		c.Plays++
		if rk != "" {
			c.Thumb = rk
		}
	}
	for _, p := range t.history {
		d.Totals.Plays++
		d.Totals.WatchedSec += p.WatchedSec
		key := keyFor(p)
		u := users[key]
		if u == nil {
			u = &userStat{User: p.User}
			users[key] = u

		}
		u.Plays++
		u.WatchedSec += p.WatchedSec
		if p.Stopped.Unix() >= u.LastAt {
			u.User = p.User
			u.LastAt = p.Stopped.Unix()
			u.Last = joinNonEmpty(" — ", p.Title, p.Sub)
		}
		if p.Stopped.After(cut30) {
			d.Totals.Plays30++
			d.Totals.Watched30 += p.WatchedSec
			switch p.Type {
			case "episode":
				bump(shows, p.Title, p.RatingKey)
			case "movie":
				bump(movies, p.Title, p.RatingKey)
			case "track":
				bump(music, p.Title, p.RatingKey)
			}
			bump(plats, firstNonEmpty(p.Platform, p.Product, "Other"), "")
			bump(bySrv, firstNonEmpty(p.Server, "Plex"), "")
			key := p.Stopped.In(loc).Format("2006-01-02")
			ds := days[key]
			if ds == nil {
				ds = &dayStat{Day: key}
				days[key] = ds
			}
			ds.Plays++
			ds.Hours += float64(p.WatchedSec) / 3600
		}
	}
	if len(t.history) > 0 {
		d.Totals.Since = t.history[0].Started.Unix()
	}
	for key, u := range users {
		counts[u.User]++
		sameServer[[2]string{key.server, u.User}]++
	}
	for key, u := range users {
		if counts[u.User] > 1 {
			label := key.server
			if sameServer[[2]string{key.server, u.User}] > 1 && key.id != "" {
				label += " / " + key.id
			}
			u.User += " (" + label + ")"
		}
		d.Users = append(d.Users, *u)
	}
	sort.Slice(d.Users, func(i, j int) bool {
		if d.Users[i].WatchedSec != d.Users[j].WatchedSec {
			return d.Users[i].WatchedSec > d.Users[j].WatchedSec
		}
		return strings.ToLower(d.Users[i].User) < strings.ToLower(d.Users[j].User)
	})
	d.TopShows, d.TopMovies, d.TopMusic, d.Platforms = top(shows, 5), top(movies, 5), top(music, 5), top(plats, 6)
	d.ByServer = top(bySrv, 3)
	for i := 29; i >= 0; i-- {
		key := now.In(loc).AddDate(0, 0, -i).Format("2006-01-02")
		if ds := days[key]; ds != nil {
			ds.Hours = float64(int(ds.Hours*10+0.5)) / 10
			d.Days = append(d.Days, *ds)
		} else {
			d.Days = append(d.Days, dayStat{Day: key})
		}
	}
	d.History = make([]pagePlay, 0, min(historyN, len(t.history)))
	for i := len(t.history) - 1; i >= 0 && len(d.History) < historyN; i-- {
		p := t.history[i]
		p.User = users[keyFor(p)].User
		d.History = append(d.History, pagePlay{play: p, StartedAt: p.Started.Unix(), StoppedAt: p.Stopped.Unix()})
	}
	if d.Users == nil {
		d.Users = []userStat{}
	}
	return d
}

func top(m map[string]*countStat, n int) []countStat {
	out := make([]countStat, 0, len(m))
	for _, c := range m {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plays != out[j].Plays {
			return out[i].Plays > out[j].Plays
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}
