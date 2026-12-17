package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"whatsapp-bridge/auth"
	"whatsapp-bridge/config"
	"whatsapp-bridge/wastate"

	"github.com/golang-jwt/jwt/v5"
	"go.mau.fi/whatsmeow/types"
)

//go:embed dashboard
var dashboardFiles embed.FS

const (
	dashboardCookie   = "wa_dashboard"
	dashboardAudience = "whatsapp-dashboard"
	dashboardSession  = 12 * time.Hour
	maxDashboardBody  = 256 << 10
)

// dashboard serves the operator UI. It has its own password and session: a
// token issued to the MCP server is not accepted here, so an agent holding the
// API key can't approve its own messages or lift its own limits.
type dashboard struct {
	wa     *session
	store  *MessageStore
	state  *wastate.State
	ctl    *control
	hooks  *webhooks
	cfg    *config.Config
	key    []byte
	reveal bool
}

func registerDashboard(mux *http.ServeMux, wa *session, store *MessageStore, cfg *config.Config, state *wastate.State, ctl *control, hooks *webhooks) {
	if cfg.DashboardPassword == "" {
		slog.Info("dashboard disabled: set DASHBOARD_PASSWORD to enable it")
		return
	}
	limit, err := auth.NewLoginGuard(cfg.AuthLoginRate)
	if err != nil {
		slog.Error("dashboard disabled: invalid AUTH_LOGIN_RATE", "err", err)
		return
	}
	// Mixing in the password ends every session when it is changed.
	m := hmac.New(sha256.New, cfg.JWTSecret)
	m.Write([]byte("whatsapp-bridge/dashboard/" + cfg.DashboardPassword))
	d := &dashboard{wa: wa, store: store, state: state, ctl: ctl, hooks: hooks, cfg: cfg, key: m.Sum(nil), reveal: cfg.DashboardReveal}

	static, err := fs.Sub(dashboardFiles, "dashboard")
	if err != nil {
		slog.Error("dashboard files missing", "err", err)
		return
	}

	api := http.NewServeMux()
	api.HandleFunc("GET /overview", d.overview)
	api.HandleFunc("GET /activity", d.activity)
	api.HandleFunc("GET /events", d.events)
	api.HandleFunc("GET /policy", d.getPolicy)
	api.HandleFunc("PUT /policy", d.putPolicy)
	api.HandleFunc("POST /allowlist", d.addAllowed)
	api.HandleFunc("DELETE /allowlist/{key}", d.removeAllowed)
	api.HandleFunc("GET /chats", d.chats)
	api.HandleFunc("PATCH /chats/{key}", d.patchChat)
	api.HandleFunc("GET /chats/{key}/messages", d.messages)
	api.HandleFunc("GET /chats/{key}/media/{id}", d.media)
	api.HandleFunc("GET /approvals", d.approvals)
	api.HandleFunc("POST /approvals/{id}/approve", d.approve)
	api.HandleFunc("POST /approvals/{id}/reject", d.reject)
	api.HandleFunc("GET /webhooks", d.webhooks)
	api.HandleFunc("POST /webhooks/test", d.webhookTest)
	api.HandleFunc("POST /webhooks/{id}/retry", d.webhookRetry)
	api.HandleFunc("GET /pairing-qr", d.pairingQR)
	api.HandleFunc("POST /pair", d.pair)
	api.HandleFunc("POST /unlink", d.unlink)

	root := http.NewServeMux()
	root.Handle("POST /dashboard/api/login", limit(http.HandlerFunc(d.login)))
	root.HandleFunc("POST /dashboard/api/logout", d.logout)
	root.Handle("/dashboard/api/", d.requireSession(http.StripPrefix("/dashboard/api", api)))
	root.Handle("/dashboard/", http.StripPrefix("/dashboard/", http.FileServerFS(static)))

	mux.Handle("/dashboard/", secureHeaders(root))
	mux.Handle("GET /{$}", http.RedirectHandler("/dashboard/", http.StatusFound))
	slog.Info("dashboard enabled", "path", "/dashboard/", "reveal", d.reveal)
}

// secureHeaders also requires a custom header on anything that changes state.
// Browsers won't send one across origins, and other ports on this host count as
// "same site" for cookies, so SameSite alone isn't enough.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-Dashboard") != "1" {
				respondError(w, http.StatusForbidden, "missing X-Dashboard header")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxDashboardBody)
		}
		next.ServeHTTP(w, r)
	})
}

// ---- Session ----

func (d *dashboard) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	got, want := sha256.Sum256([]byte(req.Password)), sha256.Sum256([]byte(d.cfg.DashboardPassword))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		d.ctl.record(auditEntry{Source: "dashboard", Action: "sign_in", Outcome: "denied", Status: http.StatusUnauthorized, Detail: "wrong password"})
		respondError(w, http.StatusUnauthorized, "Wrong password")
		return
	}
	now := time.Now()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Issuer:    "whatsapp-bridge",
		Audience:  []string{dashboardAudience},
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(dashboardSession)),
	}).SignedString(d.key)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not sign in")
		return
	}
	http.SetCookie(w, d.cookie(r, token, int(dashboardSession.Seconds())))
	d.ctl.recordDashboard("sign_in", "", "")
	respondJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (d *dashboard) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, d.cookie(r, "", -1))
	respondJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (d *dashboard) cookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: dashboardCookie, Value: value, Path: "/dashboard/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	}
}

func (d *dashboard) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(dashboardCookie)
		if err == nil {
			_, err = jwt.ParseWithClaims(c.Value, &jwt.RegisteredClaims{},
				func(*jwt.Token) (any, error) { return d.key, nil },
				jwt.WithIssuer("whatsapp-bridge"), jwt.WithAudience(dashboardAudience),
				jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
		}
		if err != nil {
			respondError(w, http.StatusUnauthorized, "Sign in required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- Masking ----

// wantsReveal reports whether this response may contain names, numbers and
// content: the operator must have allowed it, and the request must ask for it.
func (d *dashboard) wantsReveal(r *http.Request) bool {
	return d.reveal && r.URL.Query().Get("reveal") == "1"
}

type chatRef struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Kind  string `json:"kind"`
	Name  string `json:"name,omitempty"`
	JID   string `json:"jid,omitempty"`
}

// ref describes a chat. Unless revealed it holds only a pseudonym and whether
// the chat is a group.
func (d *dashboard) ref(jid, name string, reveal bool) *chatRef {
	if jid == "" {
		return nil
	}
	key := chatKey(jid)
	c := &chatRef{Key: key, Kind: chatKind(jid)}
	c.Label = map[string]string{"group": "Group ", "direct": "Chat ", "status": "Status ", "channel": "Channel "}[c.Kind] + key[:6]
	if reveal {
		c.JID, c.Name = jid, name
	}
	return c
}

func chatKind(jid string) string {
	_, server, _ := strings.Cut(jid, "@")
	switch server {
	case types.GroupServer:
		return "group"
	case types.BroadcastServer:
		return "status"
	case types.NewsletterServer:
		return "channel"
	}
	return "direct"
}

func (d *dashboard) chatNames() (map[string]string, error) {
	rows, err := d.store.db.Query("SELECT jid, COALESCE(name, '') FROM chats")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var jid, name string
		if err := rows.Scan(&jid, &name); err != nil {
			return nil, err
		}
		names[jid] = name
	}
	return names, rows.Err()
}

// namesIf loads chat names only when they will be shown.
func (d *dashboard) namesIf(reveal bool) map[string]string {
	if !reveal {
		return nil
	}
	names, err := d.chatNames()
	if err != nil {
		slog.Error("dashboard: failed to load chat names", "err", err)
	}
	return names
}

// findChat resolves a pseudonym back to the chat it stands for.
func (d *dashboard) findChat(w http.ResponseWriter, key string) (string, bool) {
	names, err := d.chatNames()
	if err != nil {
		d.fail(w, "load chats", err)
		return "", false
	}
	for jid := range names {
		if chatKey(jid) == key {
			return jid, true
		}
	}
	respondError(w, http.StatusNotFound, "Unknown chat")
	return "", false
}

func (d *dashboard) fail(w http.ResponseWriter, what string, err error) {
	slog.Error("dashboard: failed to "+what, "err", err)
	respondError(w, http.StatusInternalServerError, "Could not "+what)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request")
		return false
	}
	return true
}

func unixMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// ---- Overview ----

type dayCount struct {
	Day      string `json:"day"`
	Received int    `json:"received"`
	Sent     int    `json:"sent"`
}

func (d *dashboard) dailyCounts(days int) ([]dayCount, error) {
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1-days)
	out := make([]dayCount, days)
	index := map[string]int{}
	for i := range out {
		out[i].Day = start.AddDate(0, 0, i).Format(time.DateOnly)
		index[out[i].Day] = i
	}
	day := "substr(timestamp, 1, 10)"
	if isPostgres {
		day = "to_char(timestamp, 'YYYY-MM-DD')"
	}
	rows, err := d.store.db.Query(rebind(`SELECT `+day+` AS day, is_from_me, COUNT(*) FROM messages
		WHERE timestamp >= ? GROUP BY 1, 2`), start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			key  string
			mine sql.NullBool
			n    int
		)
		if err := rows.Scan(&key, &mine, &n); err != nil {
			return nil, err
		}
		if i, ok := index[key]; ok {
			if mine.Bool {
				out[i].Sent += n
			} else {
				out[i].Received += n
			}
		}
	}
	return out, rows.Err()
}

func (d *dashboard) count(q string, args ...any) (int, error) {
	var n int
	err := d.store.db.QueryRow(rebind(q), args...).Scan(&n)
	return n, err
}

func (d *dashboard) overview(w http.ResponseWriter, r *http.Request) {
	daily, err := d.dailyCounts(14)
	if err != nil {
		d.fail(w, "count messages", err)
		return
	}
	since := time.Now().Add(-24 * time.Hour).UnixMilli()
	sendActions := "('send', 'send_message', 'send_file', 'send_audio_message')"
	counts := map[string]int{}
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"messages":          {"SELECT COUNT(*) FROM messages", nil},
		"chats":             {"SELECT COUNT(*) FROM chats", nil},
		"calls":             {"SELECT COUNT(*) FROM bridge_audit_log WHERE source <> 'dashboard' AND ts >= ?", []any{since}},
		"sends":             {"SELECT COUNT(*) FROM bridge_audit_log WHERE source <> 'dashboard' AND outcome = 'ok' AND action IN " + sendActions + " AND ts >= ?", []any{since}},
		"denied":            {"SELECT COUNT(*) FROM bridge_audit_log WHERE source <> 'dashboard' AND outcome = 'denied' AND ts >= ?", []any{since}},
		"errors":            {"SELECT COUNT(*) FROM bridge_audit_log WHERE source <> 'dashboard' AND outcome = 'error' AND ts >= ?", []any{since}},
		"approvals":         {"SELECT COUNT(*) FROM bridge_approvals WHERE status = 'pending'", nil},
		"webhook_delivered": {"SELECT COUNT(*) FROM bridge_webhook_deliveries WHERE status = 'delivered' AND created_at >= ?", []any{since}},
		"webhook_failed":    {"SELECT COUNT(*) FROM bridge_webhook_deliveries WHERE status = 'failed' AND created_at >= ?", []any{since}},
		"webhook_retrying":  {"SELECT COUNT(*) FROM bridge_webhook_deliveries WHERE status IN ('retrying', 'sending')", nil},
	} {
		n, err := d.count(q.sql, q.args...)
		if err != nil {
			d.fail(w, "read statistics", err)
			return
		}
		counts[name] = n
	}
	started, connected, disconnected, lastMessage := d.state.Times()
	zone, _ := time.Now().Zone()
	respondJSON(w, http.StatusOK, map[string]any{
		"reveal_available": d.reveal,
		"status": map[string]any{
			"connected":        d.state.Connected(),
			"logged_in":        d.state.LoggedIn(),
			"pairing_active":   d.wa.pairingActive(),
			"qr_available":     d.state.PairingRequired(),
			"wa_version":       d.state.WAVersion(),
			"started_at":       unixMS(started),
			"connected_since":  unixMS(connected),
			"disconnected_at":  unixMS(disconnected),
			"last_message_at":  unixMS(lastMessage),
			"webhook_set":      d.hooks.url != "",
			"database":         map[bool]string{true: "Postgres", false: "SQLite"}[isPostgres],
			"server_time_zone": zone,
		},
		"counts": counts,
		"daily":  daily,
		"policy": d.policyView(false),
	})
}

// ---- Activity ----

func (d *dashboard) activity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	before, err := strconv.ParseInt(q.Get("before"), 10, 64)
	if err != nil {
		before = nowMS() + 1
	}
	const pageSize = 50
	entries, err := d.ctl.listAudit(before, pageSize, q.Get("outcome"), q.Get("source"))
	if err != nil {
		d.fail(w, "load activity", err)
		return
	}
	reveal := d.wantsReveal(r)
	names := d.namesIf(reveal)
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		items = append(items, map[string]any{
			"id": e.ID, "ts": e.TS, "source": e.Source, "action": e.Action, "outcome": e.Outcome,
			"status": e.Status, "detail": e.Detail, "duration_ms": e.DurationMS,
			"chat": d.ref(e.Target, names[e.Target], reveal),
		})
	}
	respondJSON(w, http.StatusOK, map[string]any{"items": items, "more": len(entries) == pageSize})
}

// events streams change hints so open pages know when to refetch.
func (d *dashboard) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	ch, stop := d.ctl.hub.subscribe()
	defer stop()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 5000\n\n")
	if rc.Flush() != nil {
		return
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	expires := time.After(time.Hour) // reconnecting re-checks the session
	for {
		select {
		case <-r.Context().Done():
			return
		case <-expires:
			return
		case topic := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", topic)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		if rc.Flush() != nil {
			return
		}
	}
}

// ---- Policy ----

func maskJID(jid string) string {
	user, _, _ := strings.Cut(jid, "@")
	if len(user) < 6 {
		return "••••"
	}
	return "•••• " + user[len(user)-2:]
}

func (d *dashboard) policyView(reveal bool) map[string]any {
	mode, listOn := d.ctl.policy()
	names := d.namesIf(reveal)
	allowed := d.ctl.allowedJIDs()
	slices.Sort(allowed)
	list := make([]map[string]any, 0, len(allowed))
	for _, jid := range allowed {
		item := map[string]any{"chat": d.ref(jid, names[jid], reveal), "masked": maskJID(jid)}
		list = append(list, item)
	}
	return map[string]any{
		"mode":              mode,
		"allowlist_enabled": listOn,
		"allowlist":         list,
		"env_read_only":     readOnly(),
		"env_allowlist":     envAllowlistSet(),
		// Approving a message you aren't allowed to read would be meaningless.
		"approval_available": d.reveal,
	}
}

func (d *dashboard) getPolicy(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, d.policyView(d.wantsReveal(r)))
}

func (d *dashboard) putPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode             *string `json:"mode"`
		AllowlistEnabled *bool   `json:"allowlist_enabled"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if req.Mode != nil {
		switch *req.Mode {
		case modeAllow, modeBlocked:
		case modeApproval:
			if !d.reveal {
				respondError(w, http.StatusConflict, "Approval needs DASHBOARD_PRIVACY=reveal, so that you can read what you approve")
				return
			}
		default:
			respondError(w, http.StatusBadRequest, "Unknown send mode")
			return
		}
		if err := d.ctl.setMode(*req.Mode); err != nil {
			d.fail(w, "save the send mode", err)
			return
		}
		d.ctl.recordDashboard("set_send_mode", "", *req.Mode)
	}
	if req.AllowlistEnabled != nil {
		if err := d.ctl.setAllowlistEnabled(*req.AllowlistEnabled); err != nil {
			d.fail(w, "save the allowlist setting", err)
			return
		}
		d.ctl.recordDashboard("set_allowlist", "", map[bool]string{true: "on", false: "off"}[*req.AllowlistEnabled])
	}
	respondJSON(w, http.StatusOK, d.policyView(false))
}

func (d *dashboard) addAllowed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Recipient string `json:"recipient"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	jid, err := parseRecipient(req.Recipient)
	if err != nil {
		respondError(w, http.StatusBadRequest, "Enter a phone number with country code, or a chat JID")
		return
	}
	if jid.Server == types.DefaultUserServer {
		if strings.Trim(jid.User, "0123456789") != "" || len(jid.User) < 6 {
			respondError(w, http.StatusBadRequest, "Use digits only, with the country code")
			return
		}
	}
	if err := d.ctl.setAllowed(jid.String(), true); err != nil {
		d.fail(w, "update the allowlist", err)
		return
	}
	d.ctl.recordDashboard("allow_recipient", jid.String(), "")
	respondJSON(w, http.StatusOK, d.policyView(d.wantsReveal(r)))
}

func (d *dashboard) removeAllowed(w http.ResponseWriter, r *http.Request) {
	for _, jid := range d.ctl.allowedJIDs() {
		if chatKey(jid) != r.PathValue("key") {
			continue
		}
		if err := d.ctl.setAllowed(jid, false); err != nil {
			d.fail(w, "update the allowlist", err)
			return
		}
		d.ctl.recordDashboard("remove_recipient", jid, "")
		respondJSON(w, http.StatusOK, d.policyView(d.wantsReveal(r)))
		return
	}
	respondError(w, http.StatusNotFound, "Not on the allowlist")
}

// ---- Chats ----

func (d *dashboard) chats(w http.ResponseWriter, r *http.Request) {
	const pageSize = 50
	reveal := d.wantsReveal(r)
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	offset = max(offset, 0)
	where, args := "", []any{}
	// Searching masked chats would leak their names one guess at a time.
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" && reveal {
		where = "WHERE LOWER(COALESCE(c.name, '')) LIKE LOWER(?) OR c.jid LIKE ?"
		args = append(args, "%"+q+"%", "%"+q+"%")
	}
	args = append(args, pageSize+1, offset)
	rows, err := d.store.db.Query(rebind(`SELECT c.jid, COALESCE(c.name, ''), c.last_message_time,
			(SELECT COUNT(*) FROM messages m WHERE m.chat_jid = c.jid),
			(SELECT COUNT(*) FROM messages m WHERE m.chat_jid = c.jid AND m.is_from_me),
			(SELECT COUNT(*) FROM messages m WHERE m.chat_jid = c.jid AND COALESCE(m.media_type, '') <> '')
		FROM chats c `+where+` ORDER BY c.last_message_time DESC, c.jid LIMIT ? OFFSET ?`), args...)
	if err != nil {
		d.fail(w, "load chats", err)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var (
			jid, name          string
			last               sql.NullTime
			total, sent, media int
		)
		if err := rows.Scan(&jid, &name, &last, &total, &sent, &media); err != nil {
			d.fail(w, "load chats", err)
			return
		}
		items = append(items, map[string]any{
			"chat": d.ref(jid, name, reveal), "last_active": unixMS(last.Time),
			"messages": total, "sent": sent, "media": media,
			"hidden": d.ctl.isHidden(jid), "allowed": d.ctl.isAllowed(jid),
		})
	}
	if err := rows.Err(); err != nil {
		d.fail(w, "load chats", err)
		return
	}
	more := len(items) > pageSize
	if more {
		items = items[:pageSize]
	}
	_, listOn := d.ctl.policy()
	respondJSON(w, http.StatusOK, map[string]any{"items": items, "more": more, "allowlist_enabled": listOn})
}

func (d *dashboard) patchChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hidden  *bool `json:"hidden"`
		Allowed *bool `json:"allowed"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	jid, ok := d.findChat(w, r.PathValue("key"))
	if !ok {
		return
	}
	if req.Hidden != nil {
		if err := d.ctl.setHidden(jid, *req.Hidden); err != nil {
			d.fail(w, "update the chat", err)
			return
		}
		d.ctl.recordDashboard(map[bool]string{true: "hide_chat", false: "show_chat"}[*req.Hidden], jid, "")
	}
	if req.Allowed != nil {
		if err := d.ctl.setAllowed(jid, *req.Allowed); err != nil {
			d.fail(w, "update the chat", err)
			return
		}
		d.ctl.recordDashboard(map[bool]string{true: "allow_recipient", false: "remove_recipient"}[*req.Allowed], jid, "")
	}
	respondJSON(w, http.StatusOK, map[string]bool{"hidden": d.ctl.isHidden(jid), "allowed": d.ctl.isAllowed(jid)})
}

// messages lists a chat's messages. Unless revealed, each is only a time, a
// direction and a type.
func (d *dashboard) messages(w http.ResponseWriter, r *http.Request) {
	jid, ok := d.findChat(w, r.PathValue("key"))
	if !ok {
		return
	}
	const pageSize = 50
	reveal := d.wantsReveal(r)
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	params := ListMessagesParams{ChatJid: &jid, Limit: pageSize, Page: max(page, 0), IncludeHidden: true}
	if s := strings.TrimSpace(q.Get("q")); s != "" && reveal {
		params.Query = &s
	}
	msgs, err := d.store.QueryMessages(params)
	if err != nil {
		d.fail(w, "load messages", err)
		return
	}
	items := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		item := map[string]any{"ts": m.Timestamp.UnixMilli(), "from_me": m.IsFromMe, "kind": "text"}
		if m.MediaType != "" {
			item["kind"] = m.MediaType
		}
		if reveal {
			item["id"], item["content"] = m.ID, m.Content
			if !m.IsFromMe {
				item["sender"] = d.store.GetSenderName(m.Sender)
			}
		}
		items = append(items, item)
	}
	if reveal {
		d.ctl.recordDashboard("view_messages", jid, "")
	}
	respondJSON(w, http.StatusOK, map[string]any{"items": items, "more": len(msgs) == pageSize})
}

func (d *dashboard) media(w http.ResponseWriter, r *http.Request) {
	if !d.wantsReveal(r) {
		respondError(w, http.StatusForbidden, "Media is hidden")
		return
	}
	jid, ok := d.findChat(w, r.PathValue("key"))
	if !ok {
		return
	}
	d.ctl.recordDashboard("view_media", jid, "")
	serveMedia(w, r, d.wa.Client(), d.store, r.PathValue("id"), jid)
}

// ---- Approvals ----

func (d *dashboard) approvals(w http.ResponseWriter, r *http.Request) {
	list, err := d.ctl.listApprovals()
	if err != nil {
		d.fail(w, "load approvals", err)
		return
	}
	reveal := d.wantsReveal(r)
	names := d.namesIf(reveal)
	items := make([]map[string]any, 0, len(list))
	for _, a := range list {
		item := map[string]any{
			"id": a.ID, "created_at": a.CreatedAt, "decided_at": a.DecidedAt, "status": a.Status, "result": a.Result,
			"chat": d.ref(a.Recipient, names[a.Recipient], reveal), "has_media": a.MediaName != "", "media_size": a.MediaSize,
		}
		if reveal && a.Status == "pending" {
			item["message"], item["media_name"] = a.Message, a.MediaName
		}
		items = append(items, item)
	}
	respondJSON(w, http.StatusOK, map[string]any{"items": items, "approve_available": d.reveal})
}

func (d *dashboard) approve(w http.ResponseWriter, r *http.Request) {
	if !d.reveal {
		respondError(w, http.StatusConflict, "Approval needs DASHBOARD_PRIVACY=reveal, so that you can read what you approve")
		return
	}
	var req struct {
		Message *string `json:"message"` // edited text, if changed
	}
	if !readJSON(w, r, &req) {
		return
	}
	id := r.PathValue("id")
	a, err := d.ctl.getApproval(id)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "Unknown message")
		return
	}
	if err != nil {
		d.fail(w, "load the message", err)
		return
	}
	text := a.Message
	if req.Message != nil {
		text = *req.Message
	}
	if strings.TrimSpace(text) == "" && a.MediaSize == 0 {
		respondError(w, http.StatusBadRequest, "The message is empty")
		return
	}
	client := d.wa.Client()
	jid, err := parseRecipient(a.Recipient)
	if err != nil {
		d.fail(w, "read the recipient", err)
		return
	}
	// Check before claiming, so the item stays in the queue if it can't go out.
	if denied := d.ctl.sendDenied(jid, normalizeUserJID(client, jid)); denied != "" {
		respondError(w, http.StatusConflict, denied)
		return
	}
	if !client.IsConnected() {
		respondError(w, http.StatusConflict, "Not connected to WhatsApp")
		return
	}
	claimed, err := d.ctl.claimApproval(id, "sending")
	if err != nil {
		d.fail(w, "approve the message", err)
		return
	}
	if !claimed {
		respondError(w, http.StatusConflict, "This message was already decided or has expired")
		return
	}
	media, err := d.ctl.approvalMedia(id)
	ok, result := false, "Could not read the attached file"
	if err == nil {
		ok, result = sendWhatsAppMessage(client, d.store, jid, text, a.MediaName, media)
	}
	status, outcome, code := "sent", "ok", http.StatusOK
	if ok {
		result = "Sent"
		if text != a.Message {
			result = "Sent with edits"
		}
	} else {
		status, outcome, code = "failed", "error", http.StatusBadGateway
	}
	if err := d.ctl.finishApproval(id, status, result); err != nil {
		slog.Error("failed to store approval result", "err", err)
	}
	d.ctl.record(auditEntry{Source: "dashboard", Action: "approve_message", Target: a.Recipient, Outcome: outcome, Status: code, Detail: describeSend(text, len(media))})
	if !ok {
		respondError(w, code, result)
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": status})
}

func (d *dashboard) reject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a, err := d.ctl.getApproval(id)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "Unknown message")
		return
	}
	if err != nil {
		d.fail(w, "load the message", err)
		return
	}
	claimed, err := d.ctl.claimApproval(id, "rejected")
	if err == nil && claimed {
		err = d.ctl.finishApproval(id, "rejected", "Rejected by the operator")
	}
	if err != nil {
		d.fail(w, "reject the message", err)
		return
	}
	if !claimed {
		respondError(w, http.StatusConflict, "This message was already decided or has expired")
		return
	}
	d.ctl.recordDashboard("reject_message", a.Recipient, "")
	respondJSON(w, http.StatusOK, map[string]string{"status": "rejected"})
}

// ---- Webhooks ----

func (d *dashboard) webhooks(w http.ResponseWriter, r *http.Request) {
	list, err := d.hooks.list(r.URL.Query().Get("status"))
	if err != nil {
		d.fail(w, "load webhook deliveries", err)
		return
	}
	reveal := d.wantsReveal(r)
	names := d.namesIf(reveal)
	items := make([]map[string]any, 0, len(list))
	for _, h := range list {
		items = append(items, map[string]any{
			"id": h.ID, "created_at": h.CreatedAt, "updated_at": h.UpdatedAt, "status": h.Status,
			"attempts": h.Attempts, "http_status": h.HTTPStatus, "error": h.Error,
			"chat": d.ref(h.ChatJID, names[h.ChatJID], reveal),
		})
	}
	respondJSON(w, http.StatusOK, map[string]any{"items": items, "configured": d.hooks.url != "", "host": d.hooks.host()})
}

func (d *dashboard) webhookTest(w http.ResponseWriter, r *http.Request) {
	_, err := d.hooks.enqueue("", map[string]any{
		"test": true, "chat_jid": "", "sender": "", "content": "Test from the WhatsApp bridge dashboard",
		"is_from_me": false, "timestamp": time.Now().String(), "push_name": "", "is_group": false,
		"message_id": "", "media_type": "", "filename": "",
	})
	if err != nil {
		respondError(w, http.StatusConflict, "No webhook URL is configured")
		return
	}
	d.ctl.recordDashboard("test_webhook", "", "")
	respondJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (d *dashboard) webhookRetry(w http.ResponseWriter, r *http.Request) {
	if d.hooks.url == "" {
		respondError(w, http.StatusConflict, "No webhook URL is configured")
		return
	}
	ok, err := d.hooks.resend(r.PathValue("id"), "failed")
	if err != nil {
		d.fail(w, "resend the webhook", err)
		return
	}
	if !ok {
		respondError(w, http.StatusConflict, "Only failed deliveries can be resent")
		return
	}
	d.ctl.recordDashboard("retry_webhook", "", "")
	respondJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

// ---- Linking ----

func (d *dashboard) pairingQR(w http.ResponseWriter, r *http.Request) {
	png := d.state.PairingQRPNG()
	if png == nil {
		respondError(w, http.StatusGone, "No QR code available")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(png)
}

func (d *dashboard) pair(w http.ResponseWriter, r *http.Request) {
	if err := d.wa.startPairing(); errors.Is(err, errAlreadyLinked) {
		respondError(w, http.StatusConflict, "Already linked to WhatsApp")
		return
	} else if err != nil {
		d.fail(w, "start linking", err)
		return
	}
	d.ctl.recordDashboard("start_pairing", "", "")
	respondJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (d *dashboard) unlink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm string `json:"confirm"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if req.Confirm != "UNLINK" {
		respondError(w, http.StatusBadRequest, "Type UNLINK to confirm")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := d.wa.unlink(ctx); err != nil {
		d.fail(w, "unlink the device", err)
		return
	}
	d.ctl.recordDashboard("unlink_device", "", "")
	respondJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
