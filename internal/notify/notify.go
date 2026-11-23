// Package notify delivers SMS and email. Every sender implements Sender so
// the dispatcher does not care which provider is configured.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/smtp"
	"net/url"
	"strings"
	"time"
)

type Message struct {
	To      string
	Subject string // email only
	Body    string
}

type Sender interface {
	Send(ctx context.Context, m Message) error
}

// LogSender prints messages instead of sending them: the default for local use.
type LogSender struct {
	Channel string
	Log     *slog.Logger
}

func (l LogSender) Send(_ context.Context, m Message) error {
	l.Log.Info("NOTIFICATION (log only, nothing was sent)", "channel", l.Channel, "to", m.To, "subject", m.Subject, "body", m.Body)
	return nil
}

// AfricasTalking sends SMS through the Africa's Talking bulk SMS API.
type AfricasTalking struct {
	Username string
	APIKey   string
	SenderID string // optional alphanumeric sender id
	BaseURL  string // default chosen from Username ("sandbox" uses the sandbox host)
	Client   *http.Client
}

func (a *AfricasTalking) Send(ctx context.Context, m Message) error {
	base := a.BaseURL
	if base == "" {
		base = "https://api.africastalking.com"
		if a.Username == "sandbox" {
			base = "https://api.sandbox.africastalking.com"
		}
	}
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	form := url.Values{"username": {a.Username}, "to": {"+" + strings.TrimPrefix(m.To, "+")}, "message": {m.Body}}
	if a.SenderID != "" {
		form.Set("from", a.SenderID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/version1/messaging", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("apiKey", a.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("africastalking: HTTP %d: %.200s", resp.StatusCode, body)
	}
	var out struct {
		SMSMessageData struct {
			Recipients []struct {
				StatusCode int    `json:"statusCode"`
				Status     string `json:"status"`
			} `json:"Recipients"`
			Message string `json:"Message"`
		} `json:"SMSMessageData"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return fmt.Errorf("africastalking: unexpected response: %.200s", body)
	}
	r := out.SMSMessageData.Recipients
	if len(r) == 0 {
		return fmt.Errorf("africastalking: no recipient accepted the message: %s", out.SMSMessageData.Message)
	}
	// 100 Processed, 101 Sent, 102 Queued are the success codes.
	if c := r[0].StatusCode; c < 100 || c > 102 {
		return fmt.Errorf("africastalking: recipient rejected: %s (%d)", r[0].Status, c)
	}
	return nil
}

// SMTP sends plain-text email. STARTTLS is used automatically when the server offers it.
type SMTP struct {
	Host, Port, User, Pass, From string
}

func clean(s string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(s) }

func (s *SMTP) Send(ctx context.Context, m Message) error {
	if s.Host == "" {
		return errors.New("smtp: host not configured")
	}
	to, from := clean(m.To), clean(s.From)
	msg := strings.Join([]string{
		"From: " + from, "To: " + to,
		"Subject: " + mime.QEncoding.Encode("utf-8", clean(m.Subject)),
		"MIME-Version: 1.0", `Content-Type: text/plain; charset="utf-8"`, "Content-Transfer-Encoding: 8bit",
		"", m.Body,
	}, "\r\n")

	var auth smtp.Auth
	if s.User != "" {
		auth = smtp.PlainAuth("", s.User, s.Pass, s.Host)
	}
	done := make(chan error, 1)
	go func() { done <- smtp.SendMail(s.Host+":"+s.Port, auth, from, []string{to}, []byte(msg)) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
