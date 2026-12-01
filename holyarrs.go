package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// HolyArrs hook routes this plugin uses (HolyArrs-Plugins docs, "Provider hooks").
const (
	pagesHook  = "/api/v1/plugin-hooks/pages"       // pages.add
	widgetHook = "/api/v1/plugin-hooks/home-widget" // pages.home-widget
)

var errRefused = errors.New("refused")

type holyArrs struct {
	target string
	token  string
	client *http.Client // HolyArrs is on loopback: never through the proxy
}

func newHolyArrs(target, token string) *holyArrs {
	return &holyArrs{target: target, token: token, client: &http.Client{Transport: &http.Transport{Proxy: nil}}}
}

func (h *holyArrs) do(ctx context.Context, method, path string, body any, timeout time.Duration) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(cctx, method, h.target+path, rd)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		cancel()
		return nil, quiet(err)
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelBody) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

// send makes a one-shot call and checks the answer.
func (h *holyArrs) send(ctx context.Context, method, path string, body any) error {
	resp, err := h.do(ctx, method, path, body, 15*time.Second)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %s", errRefused, bytes.TrimSpace(msg))
	case resp.StatusCode >= 300:
		return fmt.Errorf("HolyArrs answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	return nil
}

type job struct {
	ID      string          `json:"id"`
	Op      string          `json:"op"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// next long-polls a hook; nil when no job came.
func (h *holyArrs) next(ctx context.Context, path string) (*job, error) {
	resp, err := h.do(ctx, http.MethodGet, path, nil, 40*time.Second)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, errRefused
	default:
		return nil, fmt.Errorf("HolyArrs answered %d", resp.StatusCode)
	}
	var j job
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&j); err != nil || j.ID == "" {
		return nil, errors.New("a job could not be read")
	}
	return &j, nil
}

// reply answers one job with data, or with an error when msg is set.
func (h *holyArrs) reply(ctx context.Context, path, id string, data any, msg string) error {
	body := map[string]any{"job": id}
	if msg != "" {
		body["error"] = msg
	} else {
		body["data"] = data
	}
	return h.send(ctx, http.MethodPost, path, body)
}

// ---- Home card ----

// card and cardRow match HolyArrs' plain-data widget: up to 20 rows, text up
// to 200 characters, no < or >, and links only to HolyArrs' own pages.
type card struct {
	Title string    `json:"title"`
	Rows  []cardRow `json:"rows"`
}

type cardRow struct {
	Text string `json:"text"`
	Sub  string `json:"sub,omitempty"`
	Link string `json:"link,omitempty"`
}

const activityLink = "/plugins/jemplex/activity"

func buildCard(mode string, lives []live, plexErr string, multi bool) card {
	c := card{Title: "Jemplex", Rows: []cardRow{}}
	if plexErr != "" && len(lives) == 0 {
		c.Rows = append(c.Rows, cardRow{Text: "Can't reach your media server", Sub: clipText(plexErr, 150), Link: activityLink})
		return c
	}
	if len(lives) == 0 {
		c.Rows = append(c.Rows, cardRow{Text: "Nothing playing", Link: activityLink})
		return c
	}
	transcodes, kbps := 0, 0
	for _, l := range lives {
		if l.Decision == "Transcode" {
			transcodes++
		}
		kbps += l.Bandwidth
	}
	summary := plural(len(lives), "stream", "streams")
	if transcodes > 0 {
		summary += fmt.Sprintf(" · %d converting", transcodes)
	}
	if kbps > 0 {
		summary += fmt.Sprintf(" · %.1f Mbps", float64(kbps)/1000)
	}
	if mode != cardDetail {
		c.Title = "Jemplex: " + plural(len(lives), "stream", "streams")
		c.Rows = append(c.Rows, cardRow{Text: plural(len(lives), "stream", "streams") + " playing", Sub: summary, Link: activityLink})
		return c
	}
	c.Title = "Jemplex · " + summary
	for i, l := range lives {
		if i == 19 && len(lives) > 20 {
			c.Rows = append(c.Rows, cardRow{Text: fmt.Sprintf("and %d more", len(lives)-19), Link: activityLink})
			break
		}
		text := l.Title
		if l.Sub != "" {
			text += " — " + l.Sub
		}
		state := ""
		if l.State == "paused" {
			state = "Paused · "
		} else if l.State == "buffering" {
			state = "Buffering · "
		}
		pct := ""
		if l.Duration > 0 {
			pct = fmt.Sprintf(" · %d%%", min(100, l.ViewOffset*100/l.Duration))
		}
		sub := state + l.User + " on " + l.Player + pct + " · " + l.Decision
		if multi && l.Server != "" {
			sub += " · " + l.Server
		}
		c.Rows = append(c.Rows, cardRow{Text: clipText(text, 200), Sub: clipText(sub, 200), Link: activityLink})
	}
	c.Title = clipText(c.Title, 200)
	return c
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// clipText makes text safe for a HolyArrs card: no < or >, at most n runes.
func clipText(s string, n int) string {
	r := []rune(s)
	out := make([]rune, 0, min(len(r), n))
	for _, c := range r {
		switch c {
		case '<':
			c = '‹'
		case '>':
			c = '›'
		case '\n', '\r', '\t':
			c = ' '
		}
		out = append(out, c)
	}
	if len(out) > n {
		out = append(out[:n-1], '…')
	}
	return string(out)
}
