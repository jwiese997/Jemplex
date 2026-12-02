package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// embyClient talks to Jellyfin or Emby. Both come from the same code base
// and share the /Sessions API; they differ only in how the key is sent.
type embyClient struct {
	kind   string // "jellyfin" or "emby"
	name   string // "Jellyfin" or "Emby"
	prefix string // "j" or "e"
	base   string
	token  string
	client *http.Client
}

func newEmbyClient(kind, base, token string) *embyClient {
	c := &embyClient{kind: kind, base: base, token: token, client: mediaHTTPClient()}
	if kind == "jellyfin" {
		c.name, c.prefix = "Jellyfin", "j"
	} else {
		c.name, c.prefix = "Emby", "e"
	}
	return c
}

func (c *embyClient) Name() string   { return c.name }
func (c *embyClient) Prefix() string { return c.prefix }
func (c *embyClient) Base() string   { return c.base }

func (c *embyClient) get(ctx context.Context, path string, max int64) ([]byte, string, error) {
	return c.do(ctx, http.MethodGet, path, nil, max)
}

func (c *embyClient) do(ctx context.Context, method, path string, body []byte, max int64) ([]byte, string, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.kind == "jellyfin" {
		// Jellyfin 10.11 may turn the old X-Emby-Token header off; this form always works.
		req.Header.Set("Authorization", `MediaBrowser Client="Jemplex for HolyArrs", Device="HolyArrs", DeviceId="jemplex", Version="1.6.0", Token="`+c.token+`"`)
	} else {
		req.Header.Set("X-Emby-Token", c.token)
	}
	req.Header.Set("Accept", "application/json, image/*")
	resp, err := c.client.Do(req)
	if err != nil {
		if isBlocked(err) {
			return nil, "", errBlocked
		}
		return nil, "", quiet(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("Server") == "" && resp.ContentLength == 0:
		return nil, "", errBlocked // HolyArrs' proxy, not the media server
	case isRedirect(resp.StatusCode):
		return nil, "", redirectErr(c.name, resp)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, "", fmt.Errorf("%s said the API key is wrong (%d)", c.name, resp.StatusCode)
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent:
		return nil, "", fmt.Errorf("%s answered %d", c.name, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, "", quiet(err)
	}
	if int64(len(b)) > max {
		return nil, "", fmt.Errorf("%s sent more than expected", c.name)
	}
	return b, resp.Header.Get("Content-Type"), nil
}

func (c *embyClient) sessions(ctx context.Context) ([]session, error) {
	b, _, err := c.get(ctx, "/Sessions", 8<<20)
	if err != nil {
		return nil, err
	}
	return parseEmbySessions(b, c.name, c.prefix)
}

var embySessionID = regexp.MustCompile(`^[0-9A-Za-z-]{1,80}$`)

// control pauses, resumes or stops a stream, or shows the viewer a message.
// For stop with a message, the message goes first, so the player shows it
// before it closes.
func (c *embyClient) control(ctx context.Context, action, sessionID, msg string) error {
	if !embySessionID.MatchString(sessionID) {
		return errors.New("not a session")
	}
	base := "/Sessions/" + sessionID
	play := func(cmd string) error {
		_, _, err := c.do(ctx, http.MethodPost, base+"/Playing/"+cmd, []byte("{}"), 1<<16)
		return err
	}
	switch action {
	case "pause":
		return play("Pause")
	case "resume":
		return play("Unpause")
	case "message", "stop":
		if msg != "" {
			b, _ := json.Marshal(map[string]any{"Header": "Message from the server", "Text": msg, "TimeoutMs": 15000})
			if _, _, err := c.do(ctx, http.MethodPost, base+"/Message", b, 1<<16); err != nil {
				return err
			}
		}
		if action == "message" {
			if msg == "" {
				return errors.New("type a message first")
			}
			return nil
		}
		if msg != "" {
			sleep(ctx, 2*time.Second) // let the player show it before it closes
		}
		return play("Stop")
	}
	return errUnsupported
}

var embyImagePath = regexp.MustCompile(`^/Items/[0-9A-Za-z-]{1,64}/Images/(Primary|Backdrop)$`)

func (c *embyClient) image(ctx context.Context, path string, w, h int) ([]byte, string, error) {
	if !embyImagePath.MatchString(path) {
		return nil, "", errors.New("not an item image")
	}
	q := url.Values{}
	q.Set("maxWidth", strconv.Itoa(w))
	q.Set("maxHeight", strconv.Itoa(h))
	q.Set("quality", "85")
	return c.get(ctx, path+"?"+q.Encode(), 4<<20)
}

type embySession struct {
	ID             string `json:"Id"`
	UserName       string `json:"UserName"`
	UserID         string `json:"UserId"`
	Client         string `json:"Client"`
	DeviceName     string `json:"DeviceName"`
	RemoteEndPoint string `json:"RemoteEndPoint"`
	PlayState      *struct {
		PositionTicks flexInt  `json:"PositionTicks"`
		IsPaused      flexBool `json:"IsPaused"`
		PlayMethod    string   `json:"PlayMethod"`
	} `json:"PlayState"`
	TranscodingInfo *struct {
		Bitrate       flexInt  `json:"Bitrate"`
		Height        flexInt  `json:"Height"`
		IsVideoDirect flexBool `json:"IsVideoDirect"`
		IsAudioDirect flexBool `json:"IsAudioDirect"`
	} `json:"TranscodingInfo"`
	Item *struct {
		ID                    string            `json:"Id"`
		Name                  string            `json:"Name"`
		Type                  string            `json:"Type"`
		SeriesName            string            `json:"SeriesName"`
		SeriesID              string            `json:"SeriesId"`
		SeriesPrimaryImageTag string            `json:"SeriesPrimaryImageTag"`
		ParentIndexNumber     flexInt           `json:"ParentIndexNumber"`
		IndexNumber           flexInt           `json:"IndexNumber"`
		ProductionYear        flexInt           `json:"ProductionYear"`
		RunTimeTicks          flexInt           `json:"RunTimeTicks"`
		Height                flexInt           `json:"Height"`
		ImageTags             map[string]string `json:"ImageTags"`
		BackdropImageTags     []string          `json:"BackdropImageTags"`
		ParentBackdropItemID  string            `json:"ParentBackdropItemId"`
		Album                 string            `json:"Album"`
		AlbumID               string            `json:"AlbumId"`
		AlbumPrimaryImageTag  string            `json:"AlbumPrimaryImageTag"`
		AlbumArtist           string            `json:"AlbumArtist"`
		Artists               []string          `json:"Artists"`
	} `json:"NowPlayingItem"`
}

func parseEmbySessions(b []byte, name, prefix string) ([]session, error) {
	var in []embySession
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("%s sent something that is not a sessions list", name)
	}
	out := []session{}
	for _, e := range in {
		if e.Item == nil || e.Item.ID == "" {
			continue // a connected app that is not playing anything
		}
		out = append(out, embyToSession(e, name, prefix))
	}
	return out, nil
}

func embyToSession(e embySession, name, prefix string) session {
	it := e.Item
	s := session{
		Server:    name,
		Key:       prefix + "-" + e.ID,
		RatingKey: prefix + "-" + it.ID,
		Year:      int(it.ProductionYear),
		Duration:  int64(it.RunTimeTicks) / 10000,
		UserID:    e.UserID,
		User:      firstNonEmpty(e.UserName, "Unknown user"),
		Player:    firstNonEmpty(e.DeviceName, e.Client, "Unknown player"),
		Product:   e.Client,
		Platform:  e.Client,
		State:     "playing",
		Decision:  "Direct Play",
	}
	switch it.Type {
	case "Episode":
		s.Type = "episode"
		s.Title = firstNonEmpty(it.SeriesName, it.Name)
		ep := ""
		if it.ParentIndexNumber > 0 || it.IndexNumber > 0 {
			ep = fmt.Sprintf("S%d · E%d", it.ParentIndexNumber, it.IndexNumber)
		}
		s.Sub = joinNonEmpty(" — ", ep, it.Name)
		if it.SeriesID != "" && it.SeriesPrimaryImageTag != "" {
			s.Thumb = "/Items/" + it.SeriesID + "/Images/Primary"
		}
	case "Audio":
		s.Type = "track"
		artist := it.AlbumArtist
		if artist == "" && len(it.Artists) > 0 {
			artist = it.Artists[0]
		}
		s.Title = firstNonEmpty(artist, it.Album, it.Name)
		s.Sub = joinNonEmpty(" — ", it.Name, it.Album)
		if it.AlbumID != "" && it.AlbumPrimaryImageTag != "" {
			s.Thumb = "/Items/" + it.AlbumID + "/Images/Primary"
		}
	case "Movie":
		s.Type = "movie"
		s.Title = it.Name
	default:
		s.Type = strings.ToLower(it.Type)
		s.Title = it.Name
	}
	if s.Title == "" {
		s.Title = "Unknown title"
	}
	if s.Thumb == "" && it.ImageTags["Primary"] != "" {
		s.Thumb = "/Items/" + it.ID + "/Images/Primary"
	}
	switch {
	case len(it.BackdropImageTags) > 0:
		s.Art = "/Items/" + it.ID + "/Images/Backdrop"
	case it.ParentBackdropItemID != "":
		s.Art = "/Items/" + it.ParentBackdropItemID + "/Images/Backdrop"
	}
	if ps := e.PlayState; ps != nil {
		s.ViewOffset = int64(ps.PositionTicks) / 10000
		if ps.IsPaused {
			s.State = "paused"
		}
		switch ps.PlayMethod {
		case "Transcode":
			s.Decision = "Transcode"
		case "DirectStream":
			s.Decision = "Direct Stream"
		}
	}
	height := int(it.Height)
	if t := e.TranscodingInfo; t != nil {
		s.Bandwidth = int(t.Bitrate) / 1000
		if t.Height > 0 && !t.IsVideoDirect {
			height = int(t.Height)
		}
	}
	s.Quality = heightLabel(height)
	s.IP = hostOnly(e.RemoteEndPoint)
	if ip := net.ParseIP(s.IP); ip != nil {
		s.Local = ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	return s
}

// hostOnly drops a port from an address, if it has one.
func hostOnly(a string) string {
	if h, _, err := net.SplitHostPort(a); err == nil {
		return h
	}
	return a
}

func heightLabel(h int) string {
	switch {
	case h <= 0:
		return ""
	case h >= 2000:
		return "4K"
	case h >= 1000:
		return "1080p"
	case h >= 700:
		return "720p"
	case h >= 560:
		return "576p"
	case h >= 470:
		return "480p"
	}
	return "SD"
}
