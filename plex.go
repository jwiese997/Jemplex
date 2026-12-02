package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// cleanPlexURL checks the plex_url setting: http or https, a host, no path
// beyond "/", no query.
func cleanPlexURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("not set; add it in the plugin's settings")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("must start with http:// or https:// and name a host")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("must be just the server address, with no ?, # or user name")
	}
	if p := strings.TrimRight(u.Path, "/"); p != "" {
		return "", errors.New("must be just the server address, with no path")
	}
	return u.Scheme + "://" + u.Host, nil
}

type plexClient struct {
	base   string
	token  string
	client *http.Client
}

func newPlexClient(base, token string) *plexClient {
	// http.DefaultTransport honours HTTPS_PROXY/HTTP_PROXY, which HolyArrs
	// sets to the plugin's own proxy.
	return &plexClient{base: base, token: token, client: mediaHTTPClient()}
}

func (p *plexClient) get(ctx context.Context, path string, accept string, max int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+path, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Plex-Token", p.token)
	req.Header.Set("X-Plex-Product", "Jemplex for HolyArrs")
	req.Header.Set("X-Plex-Client-Identifier", "jemplex")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if isBlocked(err) {
			return nil, "", errBlocked
		}
		return nil, "", quiet(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-Plex-Protocol") == "":
		// A 403 that did not come from Plex is HolyArrs' proxy saying no.
		return nil, "", errBlocked
	case isRedirect(resp.StatusCode):
		return nil, "", redirectErr("Plex", resp)
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, "", errors.New("Plex said the token is wrong (401)")
	case resp.StatusCode != http.StatusOK:
		return nil, "", fmt.Errorf("Plex answered %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, "", quiet(err)
	}
	if int64(len(b)) > max {
		return nil, "", errors.New("Plex sent more than expected")
	}
	return b, resp.Header.Get("Content-Type"), nil
}

// errBlocked means HolyArrs has not allowed this plugin to reach a server's
// address yet; the owner adds it as one of the plugin's own servers.
var errBlocked = errors.New("HolyArrs has not allowed this plugin to reach this address yet")

// isBlocked says whether a connection error is HolyArrs' sandbox saying no:
// its proxy refusing the CONNECT ("Forbidden"), or, when no server is allowed
// at all, the sandbox giving the plugin no network sockets.
func isBlocked(err error) bool {
	m := err.Error()
	return strings.Contains(m, "Forbidden") || strings.Contains(m, "socket: permission denied") ||
		strings.Contains(m, "socket: operation not permitted")
}

// ownerHost is what the owner adds in HolyArrs for a server address: the host,
// with the port when it is not 80 or 443. ok is false for raw IP addresses,
// which HolyArrs never allows.
func ownerHost(plexURL string) (host string, ok bool) {
	u, err := url.Parse(plexURL)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	h := strings.ToLower(u.Hostname())
	if net.ParseIP(h) != nil {
		return h, false
	}
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		return h + ":" + p, true
	}
	return h, true
}

// quiet drops the URL from a transport error so nothing about the request
// lands in the HolyArrs log beyond the reason.
func quiet(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (p *plexClient) Name() string   { return "Plex" }
func (p *plexClient) Prefix() string { return "p" }
func (p *plexClient) Base() string   { return p.base }

// sessions fetches what is playing now, with keys marked as Plex's.
func (p *plexClient) sessions(ctx context.Context) ([]session, error) {
	b, _, err := p.get(ctx, "/status/sessions", "application/json", 8<<20)
	if err != nil {
		return nil, err
	}
	ss, err := parseSessions(b)
	for i := range ss {
		ss[i].Server = "Plex"
		ss[i].Key = "p-" + ss[i].Key
		if ss[i].RatingKey != "" {
			ss[i].RatingKey = "p-" + ss[i].RatingKey
		}
	}
	return ss, err
}

// control stops a stream; Plex shows msg to the viewer as the reason. Plex
// has no way for the server to pause a player or message it without
// stopping, and stopping needs Plex Pass.
func (p *plexClient) control(ctx context.Context, action, sessionID, msg string) error {
	if action != "stop" {
		return errUnsupported
	}
	q := url.Values{}
	q.Set("sessionId", sessionID)
	q.Set("reason", firstNonEmpty(msg, "The server owner stopped this stream."))
	_, _, err := p.get(ctx, "/status/sessions/terminate?"+q.Encode(), "", 1<<16)
	if err != nil && strings.Contains(err.Error(), "answered 4") {
		return fmt.Errorf("Plex refused to stop it (%v); stopping streams needs Plex Pass", err)
	}
	return err
}

// image fetches a resized Plex library image (a poster or a backdrop) for a
// path such as /library/metadata/123/thumb/456.
func (p *plexClient) image(ctx context.Context, path string, w, h int) ([]byte, string, error) {
	if !strings.HasPrefix(path, "/library/") {
		return nil, "", errors.New("not a library image")
	}
	q := url.Values{}
	q.Set("width", strconv.Itoa(w))
	q.Set("height", strconv.Itoa(h))
	q.Set("minSize", "1")
	q.Set("upscale", "1")
	q.Set("url", path)
	return p.get(ctx, "/photo/:/transcode?"+q.Encode(), "image/*", 4<<20)
}

// flexStr reads a JSON string or number as text; Plex is not consistent.
type flexStr string

func (f *flexStr) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexStr(s)
		return nil
	}
	if string(b) == "null" {
		*f = ""
		return nil
	}
	*f = flexStr(strings.TrimSpace(string(b)))
	return nil
}

// flexInt reads a JSON number or a string holding one.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt(v)
		return nil
	}
	*f = 0
	return nil
}

// flexBool reads true/false, 1/0 or "1"/"0".
type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	*f = flexBool(s == "true" || s == "1")
	return nil
}

type plexMeta struct {
	SessionKey       flexStr `json:"sessionKey"`
	RatingKey        flexStr `json:"ratingKey"`
	Type             string  `json:"type"`
	Title            string  `json:"title"`
	ParentTitle      string  `json:"parentTitle"`
	GrandparentTitle string  `json:"grandparentTitle"`
	ParentIndex      flexInt `json:"parentIndex"`
	Index            flexInt `json:"index"`
	Year             flexInt `json:"year"`
	Duration         flexInt `json:"duration"`
	ViewOffset       flexInt `json:"viewOffset"`
	Thumb            string  `json:"thumb"`
	ParentThumb      string  `json:"parentThumb"`
	GrandparentThumb string  `json:"grandparentThumb"`
	Art              string  `json:"art"`
	GrandparentArt   string  `json:"grandparentArt"`
	GrandparentKey   string  `json:"grandparentRatingKey"`
	LibrarySection   string  `json:"librarySectionTitle"`
	User             *struct {
		ID    flexStr `json:"id"`
		Title string  `json:"title"`
	} `json:"User"`
	Player *struct {
		Title    string   `json:"title"`
		Product  string   `json:"product"`
		Platform string   `json:"platform"`
		State    string   `json:"state"`
		Local    flexBool `json:"local"`
		Address  string   `json:"address"`
		Public   string   `json:"remotePublicAddress"`
	} `json:"Player"`
	Session *struct {
		ID        flexStr `json:"id"`
		Bandwidth flexInt `json:"bandwidth"`
		Location  string  `json:"location"`
	} `json:"Session"`
	TranscodeSession *struct {
		VideoDecision string   `json:"videoDecision"`
		AudioDecision string   `json:"audioDecision"`
		Throttled     flexBool `json:"throttled"`
	} `json:"TranscodeSession"`
	Media []struct {
		VideoResolution flexStr `json:"videoResolution"`
		Bitrate         flexInt `json:"bitrate"`
		AudioCodec      string  `json:"audioCodec"`
		VideoCodec      string  `json:"videoCodec"`
	} `json:"Media"`
}

// session is one stream as the plugin keeps it.
type session struct {
	Server     string `json:"server"` // Plex, Jellyfin or Emby
	Key        string `json:"key"`
	RatingKey  string `json:"rating_key"`
	Type       string `json:"type"`
	Title      string `json:"title"` // what to show first: movie, show or artist
	Sub        string `json:"sub"`   // episode or track line
	Year       int    `json:"year,omitempty"`
	Library    string `json:"library,omitempty"`
	Thumb      string `json:"thumb,omitempty"`
	Art        string `json:"art,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	User       string `json:"user"`
	Player     string `json:"player"`
	Product    string `json:"product,omitempty"`
	Platform   string `json:"platform,omitempty"`
	State      string `json:"state"`
	Local      bool   `json:"local"`
	IP         string `json:"-"` // the viewer's address: for the map only, never shown or saved
	Decision   string `json:"decision"`
	Quality    string `json:"quality,omitempty"`
	Bandwidth  int    `json:"bandwidth_kbps,omitempty"`
	ViewOffset int64  `json:"view_offset_ms"`
	Duration   int64  `json:"duration_ms"`
}

func parseSessions(b []byte) ([]session, error) {
	var doc struct {
		MediaContainer struct {
			Metadata []plexMeta `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, errors.New("Plex sent something that is not a sessions list")
	}
	out := make([]session, 0, len(doc.MediaContainer.Metadata))
	for _, m := range doc.MediaContainer.Metadata {
		out = append(out, toSession(m))
	}
	return out, nil
}

func toSession(m plexMeta) session {
	s := session{
		RatingKey:  string(m.RatingKey),
		Type:       m.Type,
		Year:       int(m.Year),
		Library:    m.LibrarySection,
		ViewOffset: int64(m.ViewOffset),
		Duration:   int64(m.Duration),
		Decision:   "Direct Play",
		State:      "playing",
	}
	switch m.Type {
	case "episode":
		s.Title = m.GrandparentTitle
		ep := ""
		if m.ParentIndex > 0 || m.Index > 0 {
			ep = fmt.Sprintf("S%d · E%d", m.ParentIndex, m.Index)
		}
		s.Sub = joinNonEmpty(" — ", ep, m.Title)
		s.Thumb = firstNonEmpty(m.GrandparentThumb, m.ParentThumb, m.Thumb)
	case "track":
		s.Title = firstNonEmpty(m.GrandparentTitle, m.ParentTitle)
		s.Sub = joinNonEmpty(" — ", m.Title, m.ParentTitle)
		s.Thumb = firstNonEmpty(m.ParentThumb, m.Thumb, m.GrandparentThumb)
	default:
		s.Title = m.Title
		s.Thumb = firstNonEmpty(m.Thumb, m.ParentThumb, m.GrandparentThumb)
	}
	s.Art = firstNonEmpty(m.Art, m.GrandparentArt)
	if s.Title == "" {
		s.Title = firstNonEmpty(m.Title, "Unknown title")
	}
	if m.User != nil {
		s.UserID, s.User = string(m.User.ID), m.User.Title
	}
	if s.User == "" {
		s.User = "Unknown user"
	}
	if m.Player != nil {
		s.Player = firstNonEmpty(m.Player.Title, m.Player.Product, "Unknown player")
		s.Product, s.Platform = m.Player.Product, m.Player.Platform
		s.Local = bool(m.Player.Local)
		s.IP = m.Player.Address
		if publicIP(m.Player.Public) {
			s.IP = m.Player.Public
		}
		if m.Player.State != "" {
			s.State = m.Player.State
		}
	}
	if m.Session != nil {
		s.Key = string(m.Session.ID)
		s.Bandwidth = int(m.Session.Bandwidth)
		if m.Session.Location != "" {
			s.Local = m.Session.Location == "lan"
		}
	}
	if s.Key == "" {
		s.Key = "sk-" + string(m.SessionKey)
	}
	if t := m.TranscodeSession; t != nil {
		if t.VideoDecision == "transcode" || t.AudioDecision == "transcode" {
			s.Decision = "Transcode"
		} else {
			s.Decision = "Direct Stream"
		}
	}
	if len(m.Media) > 0 {
		md := m.Media[0]
		switch r := strings.ToLower(string(md.VideoResolution)); r {
		case "":
			if md.AudioCodec != "" {
				s.Quality = strings.ToUpper(md.AudioCodec)
				if md.Bitrate > 0 {
					s.Quality += fmt.Sprintf(" %d kbps", md.Bitrate)
				}
			}
		case "4k":
			s.Quality = "4K"
		case "sd":
			s.Quality = "SD"
		default:
			if strings.HasSuffix(r, "p") || strings.HasSuffix(r, "k") || strings.HasSuffix(r, "i") {
				s.Quality = strings.ToUpper(r)
				if strings.HasSuffix(r, "p") || strings.HasSuffix(r, "i") {
					s.Quality = r
				}
			} else {
				s.Quality = r + "p"
			}
		}
	}
	return s
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func joinNonEmpty(sep string, v ...string) string {
	var parts []string
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, sep)
}
