// Command jemplex is Jemplex, a HolyArrs plugin that shows what is
// playing on Jellyfin, Emby and Plex servers, Tautulli style. It polls each server's
// sessions, keeps a watch history in its data folder, serves an owner-only
// Jemplex page through the pages hook, and can put a "now playing" card on
// Home.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	envData    = "HOLYARRS_PLUGIN_DATA"
	envTarget  = "HOLYARRS_PLUGIN_TARGET"
	envToken   = "HOLYARRS_PLUGIN_TOKEN"
	envURL     = "HOLYARRS_PLUGIN_SETTING_PLEX_URL"
	envPlexTok = "HOLYARRS_PLUGIN_SETTING_PLEX_TOKEN"
	envJfURL   = "HOLYARRS_PLUGIN_SETTING_JELLYFIN_URL"
	envJfKey   = "HOLYARRS_PLUGIN_SETTING_JELLYFIN_KEY"
	envEmbyURL = "HOLYARRS_PLUGIN_SETTING_EMBY_URL"
	envEmbyKey = "HOLYARRS_PLUGIN_SETTING_EMBY_KEY"
	envRefresh = "HOLYARRS_PLUGIN_SETTING_REFRESH"
	envCard    = "HOLYARRS_PLUGIN_SETTING_HOME_CARD"
	envKeep    = "HOLYARRS_PLUGIN_SETTING_KEEP_DAYS"
	envAccent  = "HOLYARRS_PLUGIN_SETTING_ACCENT"
	envLook    = "HOLYARRS_PLUGIN_SETTING_LOOK"
	envControl = "HOLYARRS_PLUGIN_SETTING_STREAM_CONTROLS"
	envMap     = "HOLYARRS_PLUGIN_SETTING_VIEWER_MAP"
)

// pluginID is this plugin's id in HolyArrs.
const pluginID = "jemplex"

// Accent colours and looks, as the settings offer them.
var (
	accents = []string{"Plex gold", "Ocean", "Violet", "Rose", "Emerald"}
	looks   = []string{"Dark", "Light", "Match system"}
)

// Home card modes, as the "home_card" select offers them.
const (
	cardOff    = "Off"
	cardCount  = "Count only"
	cardDetail = "Full details"
)

type config struct {
	dataDir   string
	target    string
	token     string
	servers   []serverCfg // Plex, Jellyfin, Emby: only those with an address or key set
	refresh   time.Duration
	cardMode  string
	keepDays  int
	accent    string
	look      string
	controls  bool // Stop, Pause and Message buttons on the page
	viewerMap bool // look up where viewers are, with Plex, for the Map tab
}

func oneOf(v string, opts []string) (string, bool) {
	v = strings.TrimSpace(v)
	for _, o := range opts {
		if v == o {
			return v, true
		}
	}
	return opts[0], v == ""
}

// loadServer reads one server's address and key. A server with neither is
// left out: the owner doesn't use it.
func loadServer(kind, name, urlEnv, keyEnv, keyWord string) (serverCfg, []string, bool) {
	raw := strings.TrimSpace(os.Getenv(urlEnv))
	s := serverCfg{kind: kind, name: name, token: strings.TrimSpace(os.Getenv(keyEnv))}
	if raw == "" && s.token == "" {
		return s, nil, false
	}
	var warn []string
	if u, err := cleanPlexURL(raw); err != nil {
		s.urlErr = err.Error()
		warn = append(warn, name+" address: "+err.Error())
	} else {
		s.url = u
	}
	if s.token == "" {
		warn = append(warn, name+" "+keyWord+" is not set; add it in the plugin's settings")
	}
	return s, warn, true
}

func loadConfig() (config, []string) {
	var warn []string
	c := config{
		dataDir:  os.Getenv(envData),
		target:   strings.TrimRight(os.Getenv(envTarget), "/"),
		token:    os.Getenv(envToken),
		refresh:  10 * time.Second,
		cardMode: cardOff,
		keepDays: 365,
	}
	c.controls = strings.TrimSpace(os.Getenv(envControl)) != "false"
	c.viewerMap = strings.TrimSpace(os.Getenv(envMap)) == "true"
	var ok bool
	if c.accent, ok = oneOf(os.Getenv(envAccent), accents); !ok {
		warn = append(warn, "unknown accent colour; using "+accents[0])
	}
	if c.look, ok = oneOf(os.Getenv(envLook), looks); !ok {
		warn = append(warn, "unknown look; using "+looks[0])
	}
	if c.dataDir == "" {
		c.dataDir = "."
	}
	for _, sv := range []struct{ kind, name, url, key, word string }{
		{"plex", "Plex", envURL, envPlexTok, "token"},
		{"jellyfin", "Jellyfin", envJfURL, envJfKey, "API key"},
		{"emby", "Emby", envEmbyURL, envEmbyKey, "API key"},
	} {
		if s, w, used := loadServer(sv.kind, sv.name, sv.url, sv.key, sv.word); used {
			c.servers = append(c.servers, s)
			warn = append(warn, w...)
		}
	}
	if len(c.servers) == 0 {
		warn = append(warn, "no server is set up yet; add a Plex, Jellyfin or Emby address in the plugin's settings")
	}
	if v := strings.TrimSpace(os.Getenv(envRefresh)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.refresh = time.Duration(min(max(n, 5), 300)) * time.Second
		} else {
			warn = append(warn, "refresh is not a whole number; using 10 seconds")
		}
	}
	switch m := strings.TrimSpace(os.Getenv(envCard)); m {
	case cardOff, cardCount, cardDetail:
		c.cardMode = m
	case "":
	default:
		warn = append(warn, "unknown Home card choice; leaving it off")
	}
	if v := strings.TrimSpace(os.Getenv(envKeep)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			c.keepDays = min(n, 3650)
		} else {
			warn = append(warn, "history days is not a whole number of at least 1; keeping 365")
		}
	}
	return c, warn
}

// clientsFor makes a client for each server that has both an address and a key.
func clientsFor(cfg []serverCfg) []mediaServer {
	var out []mediaServer
	for _, s := range cfg {
		if s.url == "" || s.token == "" {
			continue
		}
		switch s.kind {
		case "plex":
			out = append(out, newPlexClient(s.url, s.token))
		default:
			out = append(out, newEmbyClient(s.kind, s.url, s.token))
		}
	}
	return out
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	lg := log.New(os.Stdout, "", 0)

	cfg, warns := loadConfig()
	for _, k := range []string{envToken, envPlexTok, envJfKey, envEmbyKey} {
		os.Unsetenv(k)
	}
	for _, w := range warns {
		lg.Print(w)
	}

	tr := newTracker(filepath.Join(cfg.dataDir, "history.json"), filepath.Join(cfg.dataDir, "live.json"), cfg.keepDays)
	tr.refresh = cfg.refresh
	if err := tr.load(); err != nil {
		lg.Printf("history saving disabled until the file is repaired and Jemplex restarted: %v", err)
	} else if tr.historyWarning != "" {
		lg.Print(tr.historyWarning)
	}

	ch, err := loadChoice(filepath.Join(cfg.dataDir, "servers.json"))
	if err != nil {
		lg.Printf("could not read the saved server choice; the setup screen will ask again: %v", err)
	}
	app := &app{cfg: cfg, log: lg, tracker: tr, servers: clientsFor(cfg.servers), choice: ch, posters: newPosterCache(300)}
	if t := cfg.plexToken(); cfg.viewerMap && t != "" {
		app.geo = newGeoCache(t)
	}
	if cfg.target == "" || cfg.token == "" {
		lg.Printf("%s or %s is not set; running without HolyArrs (local test mode)", envTarget, envToken)
	} else {
		app.ha = newHolyArrs(cfg.target, cfg.token)
	}

	names := make([]string, 0, len(app.servers))
	for _, s := range app.servers {
		names = append(names, s.Name())
	}
	lg.Printf("started: watching %s every %s, Home card %q", strings.Join(names, ", "), cfg.refresh, cfg.cardMode)
	app.run(ctx)
	app.saveHistory(time.Now())
	lg.Print("stopped")
}

// plexToken is the Plex token, if Plex is set up: the viewer map's lookups use it.
func (c config) plexToken() string {
	for _, s := range c.servers {
		if s.kind == "plex" {
			return s.token
		}
	}
	return ""
}
