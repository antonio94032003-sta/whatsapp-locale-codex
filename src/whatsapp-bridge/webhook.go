package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"
)

const (
	webhookRetention   = 7 * 24 * time.Hour
	webhookRetryWindow = 15 * time.Minute
)

// webhookBackoff is the wait before each automatic retry.
var webhookBackoff = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// webhooks delivers incoming messages to WEBHOOK_URL and keeps a delivery log.
type webhooks struct {
	db     *sql.DB
	hub    *hub
	url    string
	client *http.Client
}

func newWebhooks(db *sql.DB, h *hub, target string) *webhooks {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Shorter than the overall timeout, so "never connected" can be told apart
	// from "connected but slow to answer".
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	// A reused connection can die mid-request, which looks the same as a message
	// that arrived. A fresh one each time keeps the two cases distinct.
	tr.DisableKeepAlives = true
	return &webhooks{db: db, hub: h, url: target, client: &http.Client{Timeout: 10 * time.Second, Transport: tr}}
}

// host is the part of the URL that is safe to show; paths often carry tokens.
func (w *webhooks) host() string {
	u, err := url.Parse(w.url)
	if err != nil {
		return ""
	}
	return u.Host
}

func (w *webhooks) start() {
	if w.url == "" {
		return
	}
	// These were in flight when the process stopped. The receiver may have
	// handled them, so leave the decision to resend to a person.
	if _, err := w.db.Exec(rebind(`UPDATE bridge_webhook_deliveries SET status = 'failed', error = ?, updated_at = ?
		WHERE status = 'sending'`), "Interrupted by a restart; it may have been delivered", nowMS()); err != nil {
		slog.Error("failed to recover webhook deliveries", "err", err)
	}
	go func() {
		for range time.Tick(5 * time.Second) {
			w.retryDue()
		}
	}()
}

// enqueue logs the delivery and makes the first attempt in the background.
func (w *webhooks) enqueue(chatJID string, payload map[string]any) (string, error) {
	if w.url == "" {
		return "", errors.New("no webhook URL is configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	id, now := newID(), nowMS()
	_, err = w.db.Exec(rebind(`INSERT INTO bridge_webhook_deliveries
		(id, created_at, updated_at, chat_jid, payload, status) VALUES (?, ?, ?, ?, ?, 'sending')`),
		id, now, now, chatJID, string(body))
	if err != nil {
		// Delivering matters more than logging it.
		slog.Error("failed to log webhook delivery", "err", err)
	}
	go w.attempt(id, body, 1, now)
	return id, nil
}

func (w *webhooks) attempt(id string, body []byte, attempt int, createdAt int64) {
	code, reason, retryable := w.post(body)
	status, next := "failed", int64(0)
	switch {
	case reason == "":
		status, body = "delivered", nil
	case retryable && attempt <= len(webhookBackoff):
		at := time.Now().Add(webhookBackoff[attempt-1])
		if at.Sub(time.UnixMilli(createdAt)) <= webhookRetryWindow {
			status, next = "retrying", at.UnixMilli()
		}
	}
	if reason == "" {
		slog.Info("webhook delivered", "delivery", id, "http_status", code, "attempt", attempt)
	} else {
		slog.Warn("webhook not delivered", "delivery", id, "http_status", code, "attempt", attempt, "reason", reason, "status", status)
	}
	// Delivered payloads hold message text nobody needs any more.
	if _, err := w.db.Exec(rebind(`UPDATE bridge_webhook_deliveries
		SET status = ?, attempts = ?, http_status = ?, error = ?, next_attempt_at = ?, updated_at = ?, payload = ? WHERE id = ?`),
		status, attempt, code, reason, next, nowMS(), string(body), id); err != nil {
		slog.Error("failed to update webhook delivery", "delivery", id, "err", err)
	}
	w.hub.publish("webhooks")
}

// post returns an empty reason on success. retryable is true only when the
// receiver cannot have processed the message: it was unreachable, or it said
// "not now". Repeating a message after a timeout or a 500 could make an
// automation answer the same person twice.
func (w *webhooks) post(body []byte) (code int, reason string, retryable bool) {
	resp, err := w.client.Post(w.url, "application/json", bytes.NewReader(body))
	if err != nil {
		// err contains the URL, which may hold a token, so it is not logged.
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return 0, "Could not connect", true
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return 0, "Timed out; the receiver may still have processed it", false
		}
		return 0, "Connection failed while sending; the receiver may have processed it", false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, "", false
	}
	return resp.StatusCode, fmt.Sprintf("Receiver answered HTTP %d", resp.StatusCode),
		resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable
}

func (w *webhooks) retryDue() {
	// After a long outage an old message is better left to a person than
	// answered out of the blue.
	if _, err := w.db.Exec(rebind(`UPDATE bridge_webhook_deliveries SET status = 'failed', updated_at = ?
		WHERE status = 'retrying' AND created_at < ?`), nowMS(), time.Now().Add(-webhookRetryWindow).UnixMilli()); err != nil {
		slog.Error("failed to expire webhook retries", "err", err)
	}
	rows, err := w.db.Query(rebind(`SELECT id FROM bridge_webhook_deliveries
		WHERE status = 'retrying' AND next_attempt_at <= ? ORDER BY created_at LIMIT 20`), nowMS())
	if err != nil {
		slog.Error("failed to read webhook retries", "err", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if _, err := w.resend(id, "retrying"); err != nil {
			slog.Error("webhook retry failed", "delivery", id, "err", err)
		}
	}
}

// resend claims a delivery in the given state and tries it again. It reports
// false if someone else got there first.
func (w *webhooks) resend(id, from string) (bool, error) {
	res, err := w.db.Exec(rebind("UPDATE bridge_webhook_deliveries SET status = 'sending', updated_at = ? WHERE id = ? AND status = ?"),
		nowMS(), id, from)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	var (
		payload   string
		attempts  int
		createdAt int64
	)
	if err := w.db.QueryRow(rebind("SELECT payload, attempts, created_at FROM bridge_webhook_deliveries WHERE id = ?"), id).
		Scan(&payload, &attempts, &createdAt); err != nil {
		return false, err
	}
	go w.attempt(id, []byte(payload), attempts+1, createdAt)
	return true, nil
}

type webhookDelivery struct {
	ID         string
	CreatedAt  int64
	UpdatedAt  int64
	ChatJID    string
	Status     string
	Attempts   int
	HTTPStatus int
	Error      string
}

func (w *webhooks) list(status string) ([]webhookDelivery, error) {
	q := "SELECT id, created_at, updated_at, chat_jid, status, attempts, http_status, error FROM bridge_webhook_deliveries"
	var args []any
	if status != "" {
		q += " WHERE status = ?"
		args = append(args, status)
	}
	rows, err := w.db.Query(rebind(q+" ORDER BY created_at DESC LIMIT 100"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []webhookDelivery{}
	for rows.Next() {
		var d webhookDelivery
		if err := rows.Scan(&d.ID, &d.CreatedAt, &d.UpdatedAt, &d.ChatJID, &d.Status, &d.Attempts, &d.HTTPStatus, &d.Error); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
