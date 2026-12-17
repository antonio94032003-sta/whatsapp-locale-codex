package wastate

import (
	"sync"
	"time"
)

// State tracks the WhatsApp client's connection + login state, the
// current pairing QR PNG bytes (populated only while pairing is required),
// and the most recent WhatsApp Web client version string applied to the store.
type State struct {
	mu           sync.RWMutex
	connected    bool
	loggedIn     bool
	pairingQRPNG []byte
	waVersion    string

	startedAt      time.Time
	connectedSince time.Time
	disconnectedAt time.Time
	lastMessageAt  time.Time
}

func New() *State {
	return &State{startedAt: time.Now()}
}

// Times reports when the process started, when the current connection began,
// when the last one dropped, and when a message last arrived. Unknown times are
// zero.
func (s *State) Times() (started, connected, disconnected, lastMessage time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.startedAt, s.connectedSince, s.disconnectedAt, s.lastMessageAt
}

func (s *State) MessageSeen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastMessageAt = time.Now()
}

func (s *State) Connected() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connected
}

func (s *State) LoggedIn() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loggedIn
}

// PairingQRPNG returns a copy of the current QR PNG bytes, or nil if
// pairing is not required. Returning a copy avoids aliasing issues if
// the state is updated concurrently.
func (s *State) PairingQRPNG() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.pairingQRPNG == nil {
		return nil
	}
	out := make([]byte, len(s.pairingQRPNG))
	copy(out, s.pairingQRPNG)
	return out
}

// PairingRequired returns true when the client is not logged in AND
// a pairing QR is currently available.
func (s *State) PairingRequired() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.loggedIn && s.pairingQRPNG != nil
}

func (s *State) SetConnected(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v && !s.connected {
		s.connectedSince = time.Now()
	}
	if !v && s.connected {
		s.disconnectedAt = time.Now()
		s.connectedSince = time.Time{}
	}
	s.connected = v
}

func (s *State) SetLoggedIn(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loggedIn = v
}

func (s *State) SetPairingQRPNG(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pairingQRPNG = b
}

func (s *State) ClearPairingQR() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pairingQRPNG = nil
}

func (s *State) WAVersion() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.waVersion
}

func (s *State) SetWAVersion(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waVersion = v
}
