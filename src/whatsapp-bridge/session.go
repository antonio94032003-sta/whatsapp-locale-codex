package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"whatsapp-bridge/wastate"

	"github.com/mdp/qrterminal"
	qrcode "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
)

var errAlreadyLinked = errors.New("already linked to WhatsApp")

// session owns the WhatsApp client. whatsmeow wipes a device for good when it
// is logged out, so linking again needs a new client. Callers must ask for
// Client() each time instead of keeping the pointer.
type session struct {
	container *sqlstore.Container
	logger    waLog.Logger
	state     *wastate.State
	hub       *hub
	onEvent   func(*whatsmeow.Client, any)

	cur atomic.Pointer[whatsmeow.Client]

	mu          sync.Mutex
	pairing     bool
	stopPairing context.CancelFunc
	pairingDone chan struct{}
}

func (s *session) Client() *whatsmeow.Client { return s.cur.Load() }

func (s *session) install(device *store.Device) {
	client := whatsmeow.NewClient(device, s.logger)
	client.InitialAutoReconnect = true // don't give up if the network isn't ready at startup
	s.cur.Store(client)
	client.AddEventHandler(func(evt any) {
		if s.cur.Load() == client { // ignore stragglers from a replaced client
			s.onEvent(client, evt)
		}
	})
}

// reset replaces a logged-out client with a blank one that can be linked.
func (s *session) reset() {
	s.mu.Lock()
	stop, done := s.stopPairing, s.pairingDone
	s.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}

	old := s.Client()
	s.state.SetLoggedIn(false)
	s.state.SetConnected(false)
	s.state.ClearPairingQR()
	s.install(s.container.NewDevice())
	if old != nil {
		old.Disconnect()
	}
	s.hub.publish("status")
}

// connect resumes an existing session, or starts linking if there is none.
func (s *session) connect() {
	client := s.Client()
	if client.Store.ID == nil {
		if err := s.startPairing(); err != nil {
			slog.Error("failed to start pairing", "err", err)
		}
		return
	}
	if err := client.Connect(); err != nil {
		slog.Error("failed to connect", "err", err)
	}
}

func (s *session) pairingActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pairing
}

// startPairing begins showing QR codes. They run out after a few minutes; call
// it again for a new set. It does nothing if pairing is already under way.
func (s *session) startPairing() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pairing {
		return nil
	}
	client := s.Client()
	if client.Store.ID != nil {
		return errAlreadyLinked
	}
	client.Disconnect()
	ctx, stop := context.WithCancel(context.Background())
	codes, err := client.GetQRChannel(ctx)
	if err != nil {
		stop()
		return err
	}
	done := make(chan struct{})
	s.pairing, s.stopPairing, s.pairingDone = true, stop, done
	go func() {
		defer close(done)
		defer func() {
			stop()
			s.state.ClearPairingQR() // never leave an expired code on offer
			s.mu.Lock()
			s.pairing = false
			s.mu.Unlock()
			s.hub.publish("status")
		}()
		if err := client.Connect(); err != nil {
			slog.Error("failed to connect for pairing", "err", err)
			client.Disconnect()
			return
		}
		s.showCodes(ctx, codes)
	}()
	return nil
}

func (s *session) showCodes(ctx context.Context, codes <-chan whatsmeow.QRChannelItem) {
	for {
		var evt whatsmeow.QRChannelItem
		var open bool
		select {
		case <-ctx.Done():
			return
		case evt, open = <-codes:
			if !open {
				return
			}
		}
		switch evt.Event {
		case whatsmeow.QRChannelEventCode:
			fmt.Println("\nScan this QR code with your WhatsApp app:")
			qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			png, err := qrcode.Encode(evt.Code, qrcode.Medium, 256)
			if err != nil {
				slog.Warn("failed to encode pairing qr as png", "err", err)
				continue
			}
			s.state.SetPairingQRPNG(png)
			s.hub.publish("status")
		case whatsmeow.QRChannelSuccess.Event:
			fmt.Println("\nSuccessfully connected and authenticated!")
			return
		case whatsmeow.QRChannelTimeout.Event:
			slog.Warn("pairing QR expired; request a new one from the dashboard or the get_pairing_qr tool")
			return
		default:
			slog.Warn("pairing event", "event", evt.Event, "err", evt.Error)
		}
	}
}

// waitForQR starts pairing if needed and waits briefly for a code to show.
func (s *session) waitForQR(ctx context.Context, wait time.Duration) []byte {
	if png := s.state.PairingQRPNG(); png != nil {
		return png
	}
	if err := s.startPairing(); err != nil {
		if !errors.Is(err, errAlreadyLinked) {
			slog.Warn("failed to start pairing", "err", err)
		}
		return nil
	}
	deadline := time.After(wait)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-deadline:
			return nil
		case <-tick.C:
			if png := s.state.PairingQRPNG(); png != nil {
				return png
			}
		}
	}
}

// unlink logs this device out of WhatsApp and offers a fresh QR code.
func (s *session) unlink(ctx context.Context) error {
	if err := s.Client().Logout(ctx); err != nil {
		return err
	}
	s.reset()
	return s.startPairing()
}
