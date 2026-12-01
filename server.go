package main

import (
	"context"
	"errors"
	"strings"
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
