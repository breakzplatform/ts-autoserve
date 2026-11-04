// Package notify delivers "port is up" messages.
//
// The point of the daemon is developing from a phone, so the URL has to arrive
// where the phone is. Telegram is built in; anything else goes through the
// webhook and its JSON body.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"text/template"
	"time"

	"github.com/breakzplatform/ts-autoserve/internal/config"
)

// Event is one change worth telling the user about.
type Event struct {
	Kind   string `json:"kind"` // "up", "down", "start" or "warning"
	Port   int    `json:"port"`
	URL    string `json:"url,omitempty"`
	Proc   string `json:"proc,omitempty"`
	Source string `json:"source,omitempty"`
	Ports  []int  `json:"ports,omitempty"`  // "start": everything already served
	Public bool   `json:"public,omitempty"` // open to the internet through Funnel
	// ServiceURL is the port's own name, when it is also a Tailscale Service.
	ServiceURL string `json:"service_url,omitempty"`
	Text       string `json:"text"`
}

// Label names the process behind an event, for message templates.
func (e Event) Label() string {
	if e.Proc == "" {
		return "a local server"
	}
	return e.Proc
}

// Notifier delivers events. A failure to notify never stops the daemon.
type Notifier interface {
	Notify(ctx context.Context, ev Event) error
}

// FromConfig builds the notifiers named in the config.
func FromConfig(cfg config.Notify) ([]Notifier, error) {
	var out []Notifier
	if cfg.Telegram.Enabled {
		if token := cfg.Telegram.Resolve(); token != "" && cfg.Telegram.ChatID != "" {
			out = append(out, &telegram{token: token, chatID: cfg.Telegram.ChatID})
		} else {
			slog.Warn("telegram notifier enabled but token or chat_id is missing")
		}
	}
	if cfg.Webhook.Enabled && cfg.Webhook.URL != "" {
		w := &webhook{url: cfg.Webhook.URL, contentType: cfg.Webhook.ContentType}
		if cfg.Webhook.Body != "" {
			t, err := template.New("body").Funcs(funcs).Parse(cfg.Webhook.Body)
			if err != nil {
				return nil, fmt.Errorf("notify.webhook.body: %w", err)
			}
			w.body = t
		}
		out = append(out, w)
	}
	return out, nil
}

// All fans an event out, logging rather than propagating failures.
func All(ctx context.Context, ns []Notifier, ev Event) {
	for _, n := range ns {
		if err := n.Notify(ctx, ev); err != nil {
			slog.Warn("notify failed", "err", err)
		}
	}
}

var client = &http.Client{Timeout: 10 * time.Second}

type telegram struct {
	token    string
	chatID   string
	endpoint string // overridden in tests; empty means the Bot API
}

func (t *telegram) Notify(ctx context.Context, ev Event) error {
	form := url.Values{
		"chat_id": {t.chatID},
		"text":    {ev.Text},
	}
	// Withdrawals are housekeeping: deliver them without buzzing the phone.
	if ev.Kind != "up" && ev.Kind != "warning" {
		form.Set("disable_notification", "true")
	}
	endpoint := t.endpoint
	if endpoint == "" {
		endpoint = "https://api.telegram.org/bot" + t.token + "/sendMessage"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return sendErr("telegram", err)
	}
	defer drain(resp)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("telegram returned %s", resp.Status)
	}
	return nil
}

// drain finishes the response body before closing it. net/http only returns a
// connection to the keep-alive pool once its body is read out, and these
// bodies -- a Telegram ack, a webhook's reply -- are small and unread. Without
// this, every notification pays for a new TCP and TLS handshake.
func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
}

// sendErr reports why a request failed without repeating the URL it was sent
// to: the Telegram token sits in that path, and a webhook URL is often a secret
// of its own. *url.Error wraps the cause and holds the URL separately, so
// unwrapping it keeps the part worth debugging -- timeout, DNS failure, TLS
// handshake, EOF -- and drops the part worth hiding.
func sendErr(what string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return fmt.Errorf("%s request failed: %v", what, ue.Err)
	}
	return fmt.Errorf("%s request failed", what)
}

type webhook struct {
	url         string
	body        *template.Template // nil: the event itself, as JSON
	contentType string             // empty: application/json
}

func (w *webhook) Notify(ctx context.Context, ev Event) error {
	var body []byte
	if w.body != nil {
		var buf bytes.Buffer
		if err := w.body.Execute(&buf, ev); err != nil {
			return fmt.Errorf("webhook body: %w", err)
		}
		body = buf.Bytes()
	} else {
		var err error
		if body, err = json.Marshal(ev); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ct := w.contentType
	if ct == "" {
		ct = "application/json"
	}
	req.Header.Set("Content-Type", ct)
	resp, err := client.Do(req)
	if err != nil {
		return sendErr("webhook", err)
	}
	defer drain(resp)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("webhook returned %s", resp.Status)
	}
	return nil
}
