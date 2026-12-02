package main

import (
	_ "embed"
	"sort"
)

// worldJSON is the map's outline: Natural Earth's 1:110m countries plus US
// and Canadian states (public domain), drawn in advance so the page needs
// nothing from the internet.
//
//go:embed page/world.json
var worldJSON []byte

// mapInfo is what the Map tab shows. Viewers' addresses never reach the page:
// only the place Plex puts them in.
type mapInfo struct {
	State   string     `json:"state"` // "on", "off" (setting), "noplex" (needs a Plex token)
	Problem string     `json:"problem,omitempty"`
	Points  []mapPoint `json:"points"`
	Local   []mapOther `json:"local"`   // on the owner's own network
	Unknown []mapOther `json:"unknown"` // remote, place not known (yet)
}

type mapPoint struct {
	mapOther
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Place string  `json:"place"`
}

type mapOther struct {
	Key    string `json:"key"`
	User   string `json:"user"`
	Title  string `json:"title"`
	Sub    string `json:"sub,omitempty"`
	Server string `json:"server"`
	Player string `json:"player"`
	State  string `json:"state"`
}

func (a *app) mapInfo(lives []pageLive) mapInfo {
	m := mapInfo{Points: []mapPoint{}, Local: []mapOther{}, Unknown: []mapOther{}}
	switch {
	case !a.cfg.viewerMap:
		m.State = "off"
	case a.geo == nil:
		m.State = "noplex"
	default:
		m.State = "on"
		m.Problem = a.geo.problem()
	}
	for _, l := range lives {
		o := mapOther{Key: l.Key, User: l.User, Title: l.Title, Sub: l.Sub, Server: l.Server, Player: l.Player, State: l.State}
		if l.Local || (l.IP != "" && !publicIP(l.IP)) {
			m.Local = append(m.Local, o)
			continue
		}
		if a.geo != nil {
			if p, ok := a.geo.get(l.IP); ok {
				m.Points = append(m.Points, mapPoint{mapOther: o, Lat: p.Lat, Lon: p.Lon, Place: p.Label()})
				continue
			}
		}
		m.Unknown = append(m.Unknown, o)
	}
	sort.SliceStable(m.Points, func(i, j int) bool { return m.Points[i].Place < m.Points[j].Place })
	return m
}
