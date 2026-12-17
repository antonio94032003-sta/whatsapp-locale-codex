package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"whatsapp-bridge/auth"
	"whatsapp-bridge/config"
	"whatsapp-bridge/wastate"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const (
	alice = "15550001111@s.whatsapp.net"
	bob   = "15550002222@s.whatsapp.net"
	team  = "12036300000000@g.us"
)

// newStore opens an empty store: SQLite by default, or a disposable Postgres
// on 127.0.0.1:$TEST_POSTGRES_PORT (user, password "test", database "whatsapp").
func newStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Chdir(t.TempDir())
	isPostgres = false
	t.Cleanup(func() { isPostgres = false })
	port := os.Getenv("TEST_POSTGRES_PORT")
	if port != "" {
		for k, v := range map[string]string{
			"IS_POSTGRES": "true", "POSTGRES_HOST": "127.0.0.1", "POSTGRES_PORT": port, "POSTGRES_USER": "test", "POSTGRES_PASS": "test",
			"WHATSAPP_JWT_SECRET": strings.Repeat("j", 40), "WHATSAPP_API_KEY": strings.Repeat("a", 40),
		} {
			t.Setenv(k, v)
		}
	} else {
		t.Setenv("IS_POSTGRES", "false")
	}
	s, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if port != "" {
		if _, err := s.db.Exec(`TRUNCATE messages, chats, bridge_settings, bridge_allowlist, bridge_hidden_chats,
			bridge_audit_log, bridge_approvals, bridge_webhook_deliveries`); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// newSession returns a linked session whose client never connects.
func newSession(t *testing.T, h *hub) *session {
	t.Helper()
	c, err := sqlstore.New(context.Background(), "sqlite", "file:"+t.TempDir()+"/wa.db?_pragma=foreign_keys(1)", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	wa := &session{container: c, logger: waLog.Noop, state: wastate.New(), hub: h, onEvent: func(*whatsmeow.Client, any) {}}
	device := c.NewDevice()
	own := jid(t, "15559990000:3@s.whatsapp.net")
	device.ID = &own
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	check(t, c.PutDevice(context.Background(), device))
	wa.install(device)
	return wa
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func jid(t *testing.T, s string) types.JID {
	t.Helper()
	j, err := types.ParseJID(s)
	check(t, err)
	return j
}

func seed(t *testing.T, s *MessageStore) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	for i, c := range []struct{ jid, name string }{{alice, "Alice Secretname"}, {bob, "Bob Secretname"}, {team, "Team Secretname"}} {
		check(t, s.StoreChat(c.jid, c.name, now.Add(-time.Duration(i)*time.Minute)))
		check(t, s.StoreMessage("m-"+c.jid, c.jid, strings.Split(c.jid, "@")[0], "secret words", now.Add(-time.Duration(i)*time.Minute), false, "", "", "", nil, nil, nil, 0))
	}
}

type server struct {
	t     *testing.T
	mux   *http.ServeMux
	ctl   *control
	store *MessageStore
	hooks *webhooks
	api   string
	dash  *http.Cookie
}

func newServer(t *testing.T, reveal bool, webhookURL string) *server {
	t.Helper()
	s := newStore(t)
	seed(t, s)
	h := newHub()
	ctl, err := newControl(s, h)
	check(t, err)
	wa, hooks := newSession(t, h), newWebhooks(s.db, h, webhookURL)
	cfg := &config.Config{JWTSecret: []byte(strings.Repeat("s", 40)), APIKey: strings.Repeat("k", 40),
		DashboardPassword: "correct horse battery", DashboardReveal: reveal, AuthLoginRate: "100/1s"}
	srv := &server{t: t, mux: http.NewServeMux(), ctl: ctl, store: s, hooks: hooks}
	srv.mux.Handle("/api/", http.StripPrefix("/api", auth.JwtAuthMiddleware(cfg, ctl.auditAPI(newAPI(wa, s, wa.state, ctl)))))
	srv.mux.Handle("/auth/login", auth.LoginHandler(cfg))
	registerDashboard(srv.mux, wa, s, cfg, wa.state, ctl, hooks)

	r := httptest.NewRequest("POST", "/auth/login", nil)
	r.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, r)
	var tok struct{ Token string }
	check(t, json.Unmarshal(w.Body.Bytes(), &tok))
	srv.api = tok.Token

	r = httptest.NewRequest("POST", "/dashboard/api/login", strings.NewReader(`{"password":"correct horse battery"}`))
	r.Header.Set("X-Dashboard", "1")
	w = httptest.NewRecorder()
	srv.mux.ServeHTTP(w, r)
	if len(w.Result().Cookies()) != 1 {
		t.Fatalf("dashboard login failed: %d %s", w.Code, w.Body)
	}
	srv.dash = w.Result().Cookies()[0]
	return srv
}

func (s *server) do(method, path, body string, want int) string {
	s.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if strings.HasPrefix(path, "/api/") {
		r.Header.Set("Authorization", "Bearer "+s.api)
	} else {
		r.AddCookie(s.dash)
		r.Header.Set("X-Dashboard", "1")
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	if w.Code != want {
		s.t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w.Body.String()
}

func TestSendPolicy(t *testing.T) {
	s := newStore(t)
	c, err := newControl(s, newHub())
	check(t, err)
	denied := func(j string) bool { return c.sendDenied(jid(t, j), jid(t, j)) != "" }

	t.Setenv("READ_ONLY", "")
	if !denied(alice) {
		t.Error("read-only is the default and must win over the dashboard")
	}
	t.Setenv("READ_ONLY", "false")
	if denied(alice) {
		t.Error("sending should work with the default policy")
	}
	check(t, c.setAllowlistEnabled(true))
	if !denied(alice) {
		t.Error("an empty allowlist must block everyone")
	}
	check(t, c.setAllowed(alice, true))
	if denied(alice) || !denied(bob) {
		t.Error("only listed recipients may receive messages")
	}
	check(t, c.setHidden(alice, true))
	if !denied(alice) {
		t.Error("hidden chats must not be messaged")
	}
	check(t, c.setHidden(alice, false))
	check(t, c.setMode(modeBlocked))
	if !denied(alice) {
		t.Error("paused must block")
	}

	again, err := newControl(s, newHub())
	check(t, err)
	if mode, on := again.policy(); mode != modeBlocked || !on || !again.isAllowed(alice) {
		t.Error("policy did not survive a restart")
	}
	check(t, c.saveSetting("send_mode", "nonsense"))
	check(t, again.load())
	if mode, _ := again.policy(); mode != modeBlocked {
		t.Error("an unknown stored mode must fail closed")
	}
}

func TestParseRecipient(t *testing.T) {
	for in, want := range map[string]string{
		"15550001111": alice, "+15550001111": alice, alice: alice, "15550001111:7@s.whatsapp.net": alice, team: team,
	} {
		got, err := parseRecipient(in)
		if err != nil || got.String() != want {
			t.Errorf("%q: got %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "+", "@s.whatsapp.net"} {
		if got, err := parseRecipient(in); err == nil {
			t.Errorf("%q: expected an error, got %v", in, got)
		}
	}
}

func TestApprovalIsDecidedOnce(t *testing.T) {
	s := newStore(t)
	c, err := newControl(s, newHub())
	check(t, err)
	id, err := c.addApproval(alice, "hello", "a.png", []byte("data"))
	check(t, err)

	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if ok, err := c.claimApproval(id, "sending"); err == nil && ok {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claimed %d times", wins.Load())
	}
	check(t, c.finishApproval(id, "sent", "Sent"))
	a, err := c.getApproval(id)
	check(t, err)
	if a.Message != "" || a.MediaSize != 0 || a.Status != "sent" {
		t.Errorf("content was kept after the decision: %+v", a)
	}

	old, err := c.addApproval(alice, "old", "", nil)
	check(t, err)
	_, err = s.db.Exec(rebind("UPDATE bridge_approvals SET created_at = ? WHERE id = ?"), time.Now().Add(-25*time.Hour).UnixMilli(), old)
	check(t, err)
	if ok, _ := c.claimApproval(old, "sending"); ok {
		t.Error("an expired message was approved")
	}
	c.housekeeping()
	if a, _ := c.getApproval(old); a.Status != "expired" || a.Message != "" {
		t.Errorf("not expired: %+v", a)
	}

	stuck, err := c.addApproval(alice, "stuck", "", nil)
	check(t, err)
	_, err = c.claimApproval(stuck, "sending")
	check(t, err)
	_, err = newControl(s, newHub())
	check(t, err)
	if a, _ := c.getApproval(stuck); a.Status != "failed" {
		t.Errorf("an interrupted send must not be retried: %+v", a)
	}

	for range maxPending {
		_, err = c.addApproval(alice, "x", "", nil)
		check(t, err)
	}
	if _, err := c.addApproval(alice, "x", "", nil); !errors.Is(err, errQueueFull) {
		t.Errorf("queue has no limit: %v", err)
	}
}

func TestWebhookRetriesOnlyWhenSafe(t *testing.T) {
	var code atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(int(code.Load()))
	}))
	defer receiver.Close()
	s := newStore(t)
	w := newWebhooks(s.db, newHub(), receiver.URL+"/secret-token")

	status := func(id string) webhookDelivery {
		t.Helper()
		for range 100 {
			list, err := w.list("")
			check(t, err)
			for _, d := range list {
				if d.ID == id && d.Status != "sending" {
					return d
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("delivery never finished")
		return webhookDelivery{}
	}
	payload := func(id string) (p string) {
		check(t, s.db.QueryRow(rebind("SELECT payload FROM bridge_webhook_deliveries WHERE id = ?"), id).Scan(&p))
		return p
	}
	for c, want := range map[int]string{200: "delivered", 204: "delivered", 400: "failed", 500: "failed", 504: "failed", 503: "retrying", 429: "retrying"} {
		code.Store(int32(c))
		id, err := w.enqueue(alice, map[string]any{"content": "secret words"})
		check(t, err)
		d := status(id)
		if d.Status != want || d.HTTPStatus != c {
			t.Errorf("HTTP %d: got %+v, want %s", c, d, want)
		}
		if kept := payload(id) != ""; kept == (want == "delivered") {
			t.Errorf("HTTP %d: payload kept=%v", c, kept)
		}
	}

	code.Store(500)
	id, err := w.enqueue(alice, map[string]any{"content": "x"})
	check(t, err)
	status(id)
	code.Store(200)
	ok, err := w.resend(id, "failed")
	check(t, err)
	if d := status(id); !ok || d.Status != "delivered" || d.Attempts != 2 {
		t.Errorf("manual resend: %v %+v", ok, d)
	}
	if ok, _ := w.resend(id, "failed"); ok {
		t.Error("a delivered webhook was sent again")
	}

	receiver.Close()
	id, err = w.enqueue(alice, map[string]any{"content": "x"})
	check(t, err)
	d := status(id)
	if d.Status != "retrying" || strings.Contains(d.Error, "secret-token") {
		t.Errorf("unreachable receiver: %+v", d)
	}
	_, err = s.db.Exec(rebind("UPDATE bridge_webhook_deliveries SET created_at = ? WHERE id = ?"), time.Now().Add(-time.Hour).UnixMilli(), id)
	check(t, err)
	w.retryDue()
	if d := status(id); d.Status != "failed" || d.Attempts != 1 {
		t.Errorf("an old message must not be retried by itself: %+v", d)
	}
}

func TestSentMessageIsStored(t *testing.T) {
	s := newStore(t)
	wa := newSession(t, newHub())
	ts := time.Now().Truncate(time.Second)
	check(t, s.StoreChat(alice, "Alice", ts.Add(-time.Hour)))

	msg := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{URL: proto.String("https://x/y"), MediaKey: []byte{1}, FileLength: proto.Uint64(3)}}
	check(t, storeSentMessage(wa.Client(), s, jid(t, alice), whatsmeow.SendResponse{ID: "ID1", Timestamp: ts}, "caption", "dir/photo.png", msg))
	a := alice
	got, err := s.QueryMessages(ListMessagesParams{ChatJid: &a, Limit: 5})
	check(t, err)
	if len(got) != 1 || !got[0].IsFromMe || got[0].Content != "caption" || got[0].MediaType != "image" || got[0].Sender != "15559990000" || got[0].ChatName != "Alice" {
		t.Fatalf("got %+v", got)
	}
	chat, err := s.GetChat(alice, true)
	check(t, err)
	if chat.LastMessage != "caption" {
		t.Errorf("chat does not show the sent message: %+v", chat)
	}
	check(t, s.StoreChat(alice, "Alice", ts.Add(-48*time.Hour)))
	if chat, _ = s.GetChat(alice, true); !chat.LastMessageTime.Equal(ts) && chat.LastMessage != "caption" {
		t.Error("older history moved last_message_time back")
	}
}

func TestIncomingMessageReachesWebhookAndLogsNoContent(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&lockedWriter{w: &logs, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	got := make(chan map[string]any, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	defer receiver.Close()
	s := newStore(t)
	wa := newSession(t, newHub())
	evt := &events.Message{Message: &waE2E.Message{Conversation: proto.String("secret words")}}
	evt.Info.Chat, evt.Info.Sender = jid(t, alice), jid(t, alice)
	evt.Info.ID, evt.Info.PushName, evt.Info.Timestamp = "X1", "Alice Secretname", time.Now()
	handleMessage(wa.Client(), s, newWebhooks(s.db, newHub(), receiver.URL), evt, waLog.Noop)

	select {
	case m := <-got:
		if m["content"] != "secret words" || m["message_id"] != "X1" || m["sender"] != "15550001111" || m["chat_jid"] != alice || m["is_group"] != false {
			t.Errorf("payload changed: %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("webhook not called")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, leak := range []string{"secret words", "Secretname", "15550001111"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("logs contain %q: %s", leak, logs.String())
		}
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestHiddenChatIsInvisibleToAPI(t *testing.T) {
	s := newServer(t, true, "")
	check(t, s.ctl.setHidden(alice, true))
	if b := s.do("GET", "/api/chats", "", 200); strings.Contains(b, "Alice") || !strings.Contains(b, "Bob") {
		t.Errorf("list chats: %s", b)
	}
	s.do("GET", "/api/chats/"+alice, "", 404)
	if b := s.do("GET", "/api/messages", "", 200); strings.Contains(b, "Alice") || !strings.Contains(b, "Bob") {
		t.Errorf("list messages: %s", b)
	}
	if b := s.do("GET", "/api/messages?sender="+alice, "", 200); !strings.Contains(b, "No messages") {
		t.Errorf("messages by sender: %s", b)
	}
	if b := s.do("GET", "/api/messages?sender="+bob, "", 200); !strings.Contains(b, "secret words") {
		t.Errorf("a JID must work as sender: %s", b)
	}
	s.do("GET", "/api/messages/context/m-"+alice, "", 404)
	s.do("GET", "/api/messages?chat=alice+secretname", "", 400)
	s.do("GET", "/api/direct-contacts/15550001111/chat", "", 404)
	if b := s.do("GET", "/api/contacts/"+alice+"/chats", "", 200); strings.Contains(b, "Alice") {
		t.Errorf("contact chats: %s", b)
	}
	s.do("POST", "/api/download", `{"message_id":"m-`+alice+`","chat_jid":"`+alice+`"}`, 404)
	s.do("GET", "/api/media/m-"+alice+"?chat_jid="+alice, "", 404)
	t.Setenv("READ_ONLY", "false")
	s.do("POST", "/api/send", `{"recipient":"15550001111","message":"hi"}`, 403)

	var out struct{ Messages []MessageInteraction }
	check(t, json.Unmarshal([]byte(s.do("GET", "/api/messages?format=json&chat="+bob, "", 200)), &out))
	if len(out.Messages) != 1 || out.Messages[0].Content != "secret words" {
		t.Errorf("structured messages: %+v", out)
	}
}

func TestStrictPrivacyNeverSendsPersonalData(t *testing.T) {
	s := newServer(t, false, "")
	t.Setenv("READ_ONLY", "false")
	check(t, s.ctl.setAllowed(alice, true))
	_, err := s.ctl.addApproval(alice, "secret words", "secret words.pdf", []byte("x"))
	check(t, err)
	s.do("GET", "/api/messages?chat="+alice+"&search=secret", "", 200)
	key := chatKey(alice)
	for _, p := range []string{"overview", "activity", "policy", "chats", "chats?q=Alice", "chats/" + key + "/messages", "approvals", "webhooks"} {
		sep := "?"
		if strings.Contains(p, "?") {
			sep = "&"
		}
		b := s.do("GET", "/dashboard/api/"+p+sep+"reveal=1", "", 200)
		for _, leak := range []string{"secret", "Secretname", "15550001111", "15550002222", "12036300000000", "m-"} {
			if strings.Contains(b, leak) {
				t.Errorf("%s leaks %q: %s", p, leak, b)
			}
		}
	}
	s.do("GET", "/dashboard/api/chats/"+key+"/media/m-"+alice+"?reveal=1", "", 403)
	s.do("PUT", "/dashboard/api/policy", `{"mode":"approval"}`, 409)
}

func TestRevealShowsContentOnRequestOnly(t *testing.T) {
	s := newServer(t, true, "")
	key := chatKey(alice)
	if b := s.do("GET", "/dashboard/api/chats/"+key+"/messages", "", 200); strings.Contains(b, "secret") {
		t.Errorf("content sent without being asked for: %s", b)
	}
	if b := s.do("GET", "/dashboard/api/chats/"+key+"/messages?reveal=1", "", 200); !strings.Contains(b, "secret words") {
		t.Errorf("content missing: %s", b)
	}
	if b := s.do("GET", "/dashboard/api/activity", "", 200); !strings.Contains(b, "view_messages") {
		t.Errorf("viewing was not recorded: %s", b)
	}
}

func TestApprovalFlowOverHTTP(t *testing.T) {
	s := newServer(t, true, "")
	t.Setenv("READ_ONLY", "false")
	s.do("PUT", "/dashboard/api/policy", `{"mode":"approval"}`, 200)
	var res SendMessageResponse
	check(t, json.Unmarshal([]byte(s.do("POST", "/api/send", `{"recipient":"+15550001111","message":"hi there"}`, 202)), &res))
	if res.Success || res.Status != "pending_approval" || res.ApprovalID == "" {
		t.Fatalf("got %+v", res)
	}
	if b := s.do("GET", "/api/approvals/"+res.ApprovalID, "", 200); !strings.Contains(b, `"pending"`) || strings.Contains(b, "hi there") {
		t.Errorf("status: %s", b)
	}
	if b := s.do("GET", "/dashboard/api/approvals?reveal=1", "", 200); !strings.Contains(b, "hi there") {
		t.Errorf("operator can't read it: %s", b)
	}
	// Not connected: approving must fail and leave the message in the queue.
	s.do("POST", "/dashboard/api/approvals/"+res.ApprovalID+"/approve", `{}`, 409)
	s.do("POST", "/dashboard/api/approvals/"+res.ApprovalID+"/reject", `{}`, 200)
	s.do("POST", "/dashboard/api/approvals/"+res.ApprovalID+"/reject", `{}`, 409)
	if b := s.do("GET", "/api/approvals/"+res.ApprovalID, "", 200); !strings.Contains(b, `"rejected"`) {
		t.Errorf("status: %s", b)
	}
	if b := s.do("GET", "/dashboard/api/activity", "", 200); !strings.Contains(b, "text, 8 characters") || strings.Contains(b, "hi there") {
		t.Errorf("audit log: %s", b)
	}
}

func TestDashboardRejectsOtherCredentials(t *testing.T) {
	s := newServer(t, true, "")
	try := func(method, path string, edit func(*http.Request)) int {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"mode":"allow"}`))
		edit(r)
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		return w.Code
	}
	const policy = "/dashboard/api/policy"
	for name, code := range map[string]int{
		"no session": try("GET", policy, func(*http.Request) {}),
		"API token as bearer": try("PUT", policy, func(r *http.Request) {
			r.Header.Set("X-Dashboard", "1")
			r.Header.Set("Authorization", "Bearer "+s.api)
		}),
		"API token as cookie": try("PUT", policy, func(r *http.Request) {
			r.Header.Set("X-Dashboard", "1")
			r.AddCookie(&http.Cookie{Name: dashboardCookie, Value: s.api})
		}),
		"dashboard session on the API": try("GET", "/api/chats", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+s.dash.Value)
		}),
	} {
		if code != http.StatusUnauthorized {
			t.Errorf("%s: got %d", name, code)
		}
	}
	if code := try("PUT", policy, func(r *http.Request) { r.AddCookie(s.dash) }); code != http.StatusForbidden {
		t.Errorf("cross-site request: got %d", code)
	}
}

func TestLIDMigrationKeepsChatHidden(t *testing.T) {
	s := newStore(t)
	wa := newSession(t, newHub())
	lid := "99887766@lid"
	check(t, s.StoreChat(lid, "Alice", time.Now()))
	c, err := newControl(s, newHub())
	check(t, err)
	check(t, c.setHidden(lid, true))
	check(t, wa.Client().Store.LIDs.PutLIDMapping(context.Background(), jid(t, lid), jid(t, alice)))
	migrateLIDChatsToPhoneJIDs(wa.Client(), s, waLog.Noop, isPostgres)
	check(t, c.load())
	if !c.isHidden(alice) {
		t.Error("the chat became visible when it was merged")
	}
}

func TestMediaFilesDoNotCollide(t *testing.T) {
	s := newStore(t)
	check(t, s.StoreChat(alice, "A", time.Now()))
	for _, id := range []string{"A1", "A2"} {
		check(t, s.StoreMessage(id, alice, "1", "", time.Now(), false, "document", "invoice.pdf", "", nil, nil, nil, 0))
	}
	check(t, os.MkdirAll("store/"+alice, 0o755))
	check(t, os.WriteFile("store/"+alice+"/A1_invoice.pdf", []byte("one"), 0o644))
	if ok, _, _, _, err := downloadMedia(nil, s, "A1", alice); !ok || err != nil {
		t.Errorf("cached file not found: %v", err)
	}
	if ok, _, _, _, _ := downloadMedia(nil, s, "A2", alice); ok {
		t.Error("the second invoice.pdf was served as the first")
	}
}

func TestResetAllowsLinkingAgain(t *testing.T) {
	wa := newSession(t, newHub())
	old := wa.Client()
	if err := wa.startPairing(); !errors.Is(err, errAlreadyLinked) {
		t.Fatalf("a linked session must not start pairing: %v", err)
	}
	wa.reset()
	if c := wa.Client(); c == old || c.Store.ID != nil || c.Store.Deleted {
		t.Error("no fresh client after logout")
	}
}
