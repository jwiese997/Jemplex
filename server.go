package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// mediaServer is one Plex, Jellyfin or Emby server the plugin watches.
type mediaServer interface {
	Name() string   // "Plex", "Jellyfin" or "Emby"
	Prefix() string // "p", "j" or "e": marks keys so servers never clash
	Base() string   // the address from the settings
	sessions(ctx context.Context) ([]session, error)
	image(ctx context.Context, path string, w, h int) ([]byte, string, error)
	// control acts on one stream: "stop" (with an optional message shown to
	// the viewer), "pause", "resume" or "message". sessionID is the server's
	// own id, without the prefix.
	control(ctx context.Context, action, sessionID, msg string) error
}

// errUnsupported is a control the server has no way to do.
var errUnsupported = errors.New("this server can't do that")

// controlsFor lists the controls each server offers.
func controlsFor(server string) []string {
	if server == "Plex" {
		return []string{"stop"}
	}
	return []string{"stop", "pause", "resume", "message"}
}

// serverCfg is one server's settings.
type serverCfg struct {
	kind   string // plex, jellyfin, emby
	name   string
	url    string
	token  string
	urlErr string
}

// prefixOf returns the server prefix of a marked key such as "j-abc".
func prefixOf(key string) string {
	if p, _, ok := strings.Cut(key, "-"); ok {
		return p
	}
	return ""
}

// mediaHTTPClient is the client for Plex, Jellyfin and Emby. It never follows
// a redirect: Go would send X-Plex-Token or X-Emby-Token on to wherever the
// redirect points, so Jemplex stops and asks the owner for the right address.
func mediaHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// redirectErr explains a redirect from a media server. Only the host it
// pointed to is shown, never the rest of the address.
func redirectErr(name string, resp *http.Response) error {
	where := ""
	if loc, err := resp.Location(); err == nil && loc.Host != "" {
		where = (&url.URL{Scheme: loc.Scheme, Host: loc.Host}).String()
	}
	if where == "" {
		return fmt.Errorf("%s sent Jemplex to another address (%d). Check the address in Jemplex's settings", name, resp.StatusCode)
	}
	return fmt.Errorf("%s sent Jemplex to %s. Put that address in Jemplex's settings", name, where)
}

func isRedirect(code int) bool { return code >= 300 && code < 400 && code != http.StatusNotModified }
