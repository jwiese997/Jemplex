package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"
)

// allServers are the kinds of server the plugin knows, in display order.
var allServers = []struct{ name, prefix string }{{"Plex", "p"}, {"Jellyfin", "j"}, {"Emby", "e"}}

// choice is which servers the owner said they use, picked on the setup
// screen and kept in the data folder. Until the owner has chosen, every
// server with settings is used and the setup screen asks.
type choice struct {
	mu    sync.Mutex
	path  string
	Asked bool     `json:"asked"`
	Use   []string `json:"use"`
}

func loadChoice(path string) (*choice, error) {
	c := &choice{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return &choice{path: path}, err
	}
	c.Use = cleanChoice(c.Use)
	c.Asked = c.Asked && len(c.Use) > 0
	return c, nil
}

func cleanChoice(names []string) []string {
	out := []string{}
	for _, s := range allServers {
		if slices.Contains(names, s.name) {
			out = append(out, s.name)
		}
	}
	return out
}

// set saves a new choice. names are server names; unknown ones are dropped.
func (c *choice) set(names []string) error {
	names = cleanChoice(names)
	if len(names) == 0 {
		return errors.New("choose at least one server")
	}
	c.mu.Lock()
	c.Asked, c.Use = true, names
	b, err := json.Marshal(struct {
		Asked bool     `json:"asked"`
		Use   []string `json:"use"`
	}{c.Asked, c.Use})
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return writeAtomic(c.path, b)
}

// state returns whether the owner has chosen, and what.
func (c *choice) state() (bool, []string) {
	if c == nil {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Asked, slices.Clone(c.Use)
}

// uses says whether a server is in use: chosen, or, before any choice, set up.
func (c *choice) uses(name string) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.Asked || slices.Contains(c.Use, name)
}

// namesFromFlags turns "pj" into ["Plex", "Jellyfin"].
func namesFromFlags(flags string) []string {
	var out []string
	for _, s := range allServers {
		for _, f := range flags {
			if string(f) == s.prefix {
				out = append(out, s.name)
				break
			}
		}
	}
	return out
}
