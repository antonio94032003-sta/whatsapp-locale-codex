package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Send modes set from the dashboard. The environment stays the hard limit:
// READ_ONLY and SEND_ALLOWLIST are always checked as well, so the dashboard can
// only tighten what the operator configured.
const (
	modeAllow    = "allow"
	modeApproval = "approval"
	modeBlocked  = "blocked"
)

const (
	auditRetention    = 90 * 24 * time.Hour
	approvalRetention = 30 * 24 * time.Hour
	approvalTTL       = 24 * time.Hour
	maxPending        = 50
)

// controlSchema holds the bridge's own bookkeeping tables. Times are Unix
// milliseconds so they behave the same on SQLite and Postgres.
// %s is the binary column type.
const controlSchema = `
	CREATE TABLE IF NOT EXISTS bridge_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS bridge_allowlist (
		jid TEXT PRIMARY KEY
	);
	CREATE TABLE IF NOT EXISTS bridge_hidden_chats (
		jid TEXT PRIMARY KEY
	);
	CREATE TABLE IF NOT EXISTS bridge_audit_log (
		id TEXT PRIMARY KEY,
		ts BIGINT NOT NULL,
		source TEXT NOT NULL,
		action TEXT NOT NULL,
		target TEXT NOT NULL,
		outcome TEXT NOT NULL,
		status INTEGER NOT NULL,
		detail TEXT NOT NULL,
		duration_ms BIGINT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS bridge_audit_log_ts ON bridge_audit_log (ts);
	CREATE TABLE IF NOT EXISTS bridge_approvals (
		id TEXT PRIMARY KEY,
		created_at BIGINT NOT NULL,
		decided_at BIGINT NOT NULL DEFAULT 0,
		recipient TEXT NOT NULL,
		message TEXT NOT NULL,
		media_name TEXT NOT NULL,
		media_data %s,
		status TEXT NOT NULL,
		result TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS bridge_approvals_status ON bridge_approvals (status, created_at);
	CREATE TABLE IF NOT EXISTS bridge_webhook_deliveries (
		id TEXT PRIMARY KEY,
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL,
		next_attempt_at BIGINT NOT NULL DEFAULT 0,
		chat_jid TEXT NOT NULL,
		payload TEXT NOT NULL,
		status TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		http_status INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS bridge_webhook_deliveries_created ON bridge_webhook_deliveries (created_at);
	CREATE INDEX IF NOT EXISTS bridge_webhook_deliveries_due ON bridge_webhook_deliveries (status, next_attempt_at);
`

// notHidden filters out chats the operator hid from MCP and API clients. The
// query must expose the chats table as "c".
const notHidden = ` NOT EXISTS (SELECT 1 FROM bridge_hidden_chats h WHERE h.jid = c.jid) `

// rebind turns "?" placeholders into "$1", "$2"... for Postgres.
// Queries passed here must not contain a literal question mark.
func rebind(q string) string {
	if !isPostgres {
		return q
	}
	var sb strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			sb.WriteString("$" + strconv.Itoa(n))
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func nowMS() int64 { return time.Now().UnixMilli() }

// labelKey keys the pseudonyms that stand in for chats in logs and in the
// dashboard. main derives it from the JWT secret so labels survive restarts.
var labelKey = []byte(newID())

func setLabelKey(secret []byte) {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("whatsapp-bridge/labels"))
	labelKey = m.Sum(nil)
}

// chatKey is a stable pseudonym for a JID that can't be turned back into a
// phone number without the server's secret.
func chatKey(jid string) string {
	m := hmac.New(sha256.New, labelKey)
	m.Write([]byte(jid))
	return hex.EncodeToString(m.Sum(nil))[:12]
}

// hub fans out "something changed" hints to open dashboards. It carries topic
// names only, never content.
type hub struct {
	mu   sync.Mutex
	subs map[chan string]struct{}
}

func newHub() *hub { return &hub{subs: map[chan string]struct{}{}} }

func (h *hub) subscribe() (chan string, func()) {
	ch := make(chan string, 16)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *hub) publish(topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- topic:
		default: // slow reader; it refetches on the next hint anyway
		}
	}
}

// control owns the operator's send policy, the audit log and the approval queue.
type control struct {
	db  *sql.DB
	hub *hub

	mu          sync.RWMutex
	mode        string
	allowlistOn bool
	allow       map[string]bool
	hidden      map[string]bool
}

func newControl(store *MessageStore, h *hub) (*control, error) {
	c := &control{db: store.db, hub: h, mode: modeAllow}
	if err := c.load(); err != nil {
		// Starting with a policy we could not read might send messages the
		// operator had blocked.
		return nil, fmt.Errorf("failed to load send policy: %w", err)
	}
	// A send that was in flight when the process died may or may not have gone
	// out. Never repeat it automatically.
	_, err := c.db.Exec(rebind(`UPDATE bridge_approvals
		SET status = 'failed', result = 'Interrupted by a restart; it may have been sent', message = '', media_data = NULL
		WHERE status = 'sending'`))
	return c, err
}

func (c *control) load() error {
	settings := map[string]string{}
	rows, err := c.db.Query("SELECT key, value FROM bridge_settings")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		settings[k] = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	allow, err := c.jidSet("bridge_allowlist")
	if err != nil {
		return err
	}
	hidden, err := c.jidSet("bridge_hidden_chats")
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	switch m := settings["send_mode"]; m {
	case "":
		c.mode = modeApproval
	case modeAllow, modeApproval, modeBlocked:
		c.mode = m
	default:
		c.mode = modeBlocked
	}
	c.allowlistOn = settings["allowlist_enabled"] == "true"
	c.allow, c.hidden = allow, hidden
	return nil
}

func (c *control) jidSet(table string) (map[string]bool, error) {
	rows, err := c.db.Query("SELECT jid FROM " + table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return nil, err
		}
		set[jid] = true
	}
	return set, rows.Err()
}

func (c *control) saveSetting(key, value string) error {
	_, err := c.db.Exec(rebind(`INSERT INTO bridge_settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`), key, value)
	return err
}

func (c *control) setMode(mode string) error {
	switch mode {
	case modeAllow, modeApproval, modeBlocked:
	default:
		return fmt.Errorf("unknown send mode %q", mode)
	}
	if err := c.saveSetting("send_mode", mode); err != nil {
		return err
	}
	c.mu.Lock()
	c.mode = mode
	c.mu.Unlock()
	return nil
}

func (c *control) setAllowlistEnabled(on bool) error {
	if err := c.saveSetting("allowlist_enabled", strconv.FormatBool(on)); err != nil {
		return err
	}
	c.mu.Lock()
	c.allowlistOn = on
	c.mu.Unlock()
	return nil
}

func (c *control) setMember(table, jid string, member bool) error {
	q := "DELETE FROM " + table + " WHERE jid = ?"
	if member {
		q = "INSERT INTO " + table + " (jid) VALUES (?) ON CONFLICT (jid) DO NOTHING"
	}
	if _, err := c.db.Exec(rebind(q), jid); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set := c.allow
	if table == "bridge_hidden_chats" {
		set = c.hidden
	}
	if member {
		set[jid] = true
	} else {
		delete(set, jid)
	}
	return nil
}

func (c *control) setAllowed(jid string, v bool) error {
	return c.setMember("bridge_allowlist", jid, v)
}

func (c *control) setHidden(jid string, v bool) error {
	return c.setMember("bridge_hidden_chats", jid, v)
}

func (c *control) isHidden(jid string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hidden[jid]
}

func (c *control) isAllowed(jid string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.allow[jid]
}

func (c *control) allowedJIDs() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, len(c.allow))
	for jid := range c.allow {
		out = append(out, jid)
	}
	return out
}

func (c *control) policy() (mode string, allowlistOn bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mode, c.allowlistOn
}

// sendDenied returns why a send to this recipient is refused, or "" if it may
// go ahead. jid is the recipient as given, normalized its phone-number form.
func (c *control) sendDenied(jid, normalized types.JID) string {
	if readOnly() {
		return "Sending is disabled (READ_ONLY=true)"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.mode == modeBlocked {
		return "Sending is paused from the dashboard"
	}
	if c.hidden[jid.String()] || c.hidden[normalized.String()] {
		return "This chat is not available"
	}
	if c.allowlistOn && !c.allow[jid.String()] && !c.allow[normalized.String()] {
		return "Recipient is not on the dashboard allowlist"
	}
	if !recipientAllowed(jid) && !recipientAllowed(normalized) {
		return "Recipient is not in SEND_ALLOWLIST"
	}
	return ""
}

// parseRecipient accepts a phone number or a full JID.
func parseRecipient(recipient string) (types.JID, error) {
	recipient = strings.TrimSpace(recipient)
	if strings.Contains(recipient, "@") {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return types.JID{}, fmt.Errorf("Error parsing JID: %v", err)
		}
		if jid.User == "" {
			return types.JID{}, errors.New("Error parsing JID: missing user")
		}
		return jid.ToNonAD(), nil
	}
	phone := strings.TrimPrefix(recipient, "+")
	if phone == "" {
		return types.JID{}, errors.New("Recipient is required")
	}
	return types.JID{User: phone, Server: types.DefaultUserServer}, nil
}

// ---- Audit log ----

// auditEntry describes one call or operator action. It must never hold message
// text, search terms, names or file names.
type auditEntry struct {
	ID         string
	TS         int64
	Source     string // mcp, api or dashboard
	Action     string
	Target     string // chat JID, shown only as a pseudonym unless revealed
	Outcome    string // ok, denied, pending or error
	Status     int
	Detail     string
	DurationMS int64
}

func (c *control) record(e auditEntry) {
	e.ID = newID()
	if e.TS == 0 {
		e.TS = nowMS()
	}
	_, err := c.db.Exec(rebind(`INSERT INTO bridge_audit_log
		(id, ts, source, action, target, outcome, status, detail, duration_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		e.ID, e.TS, e.Source, e.Action, e.Target, e.Outcome, e.Status, e.Detail, e.DurationMS)
	if err != nil {
		slog.Error("failed to write audit log", "action", e.Action, "err", err)
		return
	}
	c.hub.publish("activity")
}

func (c *control) recordDashboard(action, target, detail string) {
	c.record(auditEntry{Source: "dashboard", Action: action, Target: target, Outcome: "ok", Status: 200, Detail: detail})
}

func (c *control) listAudit(before int64, limit int, outcome, source string) ([]auditEntry, error) {
	q := `SELECT id, ts, source, action, target, outcome, status, detail, duration_ms FROM bridge_audit_log WHERE ts < ?`
	args := []any{before}
	if outcome != "" {
		q += " AND outcome = ?"
		args = append(args, outcome)
	}
	if source != "" {
		q += " AND source = ?"
		args = append(args, source)
	}
	q += " ORDER BY ts DESC, id LIMIT ?"
	args = append(args, limit)
	rows, err := c.db.Query(rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []auditEntry{}
	for rows.Next() {
		var e auditEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Source, &e.Action, &e.Target, &e.Outcome, &e.Status, &e.Detail, &e.DurationMS); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type auditCtxKey struct{}

// auditNote lets a handler add the chat and a content-free detail to the audit
// entry of the request it is serving.
func auditNote(r *http.Request, target, detail string) {
	if e, ok := r.Context().Value(auditCtxKey{}).(*auditEntry); ok {
		if target != "" {
			e.Target = target
		}
		if detail != "" {
			e.Detail = detail
		}
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

var toolNameRe = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)

// auditAPI records every API call. The MCP server names the tool in X-MCP-Tool;
// that is the caller's own claim, so it labels the entry and grants nothing.
func (c *control) auditAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/") {
			next.ServeHTTP(w, r) // status polling would drown everything else
			return
		}
		e := &auditEntry{Source: "api", Action: apiAction(r.URL.Path), TS: nowMS()}
		if tool := r.Header.Get("X-MCP-Tool"); toolNameRe.MatchString(tool) {
			e.Source, e.Action = "mcp", tool
		}
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), auditCtxKey{}, e)))
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		e.Status = rec.status
		e.DurationMS = nowMS() - e.TS
		switch {
		case rec.status == http.StatusAccepted:
			e.Outcome = "pending"
		case rec.status < 400:
			e.Outcome = "ok"
		case rec.status == http.StatusForbidden:
			e.Outcome = "denied"
		default:
			e.Outcome = "error"
		}
		c.record(*e)
	})
}

// apiAction names an endpoint without copying IDs or phone numbers from the path.
func apiAction(path string) string {
	switch {
	case path == "/send":
		return "send"
	case path == "/download", strings.HasPrefix(path, "/media/"):
		return "download_media"
	case path == "/chats":
		return "list_chats"
	case strings.HasPrefix(path, "/chats/"):
		return "get_chat"
	case path == "/messages":
		return "list_messages"
	case strings.HasPrefix(path, "/messages/context/"):
		return "get_message_context"
	case path == "/contacts/search":
		return "search_contacts"
	case strings.HasPrefix(path, "/contacts/"):
		return "get_contact_chats"
	case strings.HasPrefix(path, "/direct-contacts/"):
		return "get_direct_chat_by_contact"
	case strings.HasPrefix(path, "/approvals/"):
		return "get_send_status"
	}
	return "unknown"
}

// ---- Approval queue ----

type approval struct {
	ID        string
	CreatedAt int64
	DecidedAt int64
	Recipient string
	Message   string
	MediaName string
	MediaSize int64
	Status    string // pending, sending, sent, rejected, failed or expired
	Result    string
}

var errQueueFull = errors.New("the approval queue is full")

func (c *control) addApproval(recipient, message, mediaName string, mediaData []byte) (string, error) {
	var pending int
	if err := c.db.QueryRow("SELECT COUNT(*) FROM bridge_approvals WHERE status = 'pending'").Scan(&pending); err != nil {
		return "", err
	}
	if pending >= maxPending {
		return "", errQueueFull
	}
	id := newID()
	_, err := c.db.Exec(rebind(`INSERT INTO bridge_approvals
		(id, created_at, recipient, message, media_name, media_data, status) VALUES (?, ?, ?, ?, ?, ?, 'pending')`),
		id, nowMS(), recipient, message, mediaName, mediaData)
	if err != nil {
		return "", err
	}
	c.hub.publish("approvals")
	return id, nil
}

const approvalCols = `id, created_at, decided_at, recipient, message, media_name, COALESCE(LENGTH(media_data), 0), status, result`

func scanApproval(row interface{ Scan(...any) error }) (approval, error) {
	var a approval
	err := row.Scan(&a.ID, &a.CreatedAt, &a.DecidedAt, &a.Recipient, &a.Message, &a.MediaName, &a.MediaSize, &a.Status, &a.Result)
	return a, err
}

func (c *control) getApproval(id string) (approval, error) {
	return scanApproval(c.db.QueryRow(rebind("SELECT "+approvalCols+" FROM bridge_approvals WHERE id = ?"), id))
}

func (c *control) listApprovals() ([]approval, error) {
	rows, err := c.db.Query("SELECT " + approvalCols + ` FROM bridge_approvals
		ORDER BY CASE WHEN status = 'pending' THEN 0 ELSE 1 END, created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []approval{}
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// claimApproval moves a pending item to the given status. Only one caller can
// win, so a double click can't send a message twice.
func (c *control) claimApproval(id, status string) (bool, error) {
	res, err := c.db.Exec(rebind("UPDATE bridge_approvals SET status = ?, decided_at = ? WHERE id = ? AND status = 'pending' AND created_at > ?"),
		status, nowMS(), id, time.Now().Add(-approvalTTL).UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (c *control) approvalMedia(id string) ([]byte, error) {
	var data []byte
	err := c.db.QueryRow(rebind("SELECT media_data FROM bridge_approvals WHERE id = ?"), id).Scan(&data)
	return data, err
}

// finishApproval stores the outcome and drops the content, which is no longer needed.
func (c *control) finishApproval(id, status, result string) error {
	_, err := c.db.Exec(rebind("UPDATE bridge_approvals SET status = ?, result = ?, decided_at = ?, message = '', media_data = NULL WHERE id = ?"),
		status, result, nowMS(), id)
	c.hub.publish("approvals")
	return err
}

// housekeeping expires old approvals and prunes the bookkeeping tables.
func (c *control) housekeeping() {
	res, err := c.db.Exec(rebind(`UPDATE bridge_approvals
		SET status = 'expired', result = 'Nobody approved it within 24 hours', decided_at = ?, message = '', media_data = NULL
		WHERE status = 'pending' AND created_at <= ?`), nowMS(), time.Now().Add(-approvalTTL).UnixMilli())
	if err != nil {
		slog.Error("failed to expire approvals", "err", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		c.hub.publish("approvals")
	}
	for _, p := range []struct {
		q   string
		age time.Duration
	}{
		{"DELETE FROM bridge_audit_log WHERE ts < ?", auditRetention},
		{"DELETE FROM bridge_approvals WHERE status <> 'pending' AND created_at < ?", approvalRetention},
		{"DELETE FROM bridge_webhook_deliveries WHERE status <> 'retrying' AND created_at < ?", webhookRetention},
	} {
		if _, err := c.db.Exec(rebind(p.q), time.Now().Add(-p.age).UnixMilli()); err != nil {
			slog.Error("housekeeping failed", "err", err)
		}
	}
}

func (c *control) runHousekeeping() {
	c.housekeeping()
	for range time.Tick(10 * time.Minute) {
		c.housekeeping()
	}
}
