package mt5

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/condrove10/gomql5/protocol"
)

func TestCallCancelsWhileWaitingForWriter(t *testing.T) {
	term := &Terminal{
		cfg:       Config{RequestTimeout: time.Minute},
		pending:   make(map[uint64]chan *protocol.Envelope),
		writeGate: make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	term.writeGate <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- term.Call(ctx, "order_send", nil, nil) }()
	deadline := time.Now().Add(time.Second)
	for {
		term.mu.Lock()
		registered := len(term.pending) == 1
		term.mu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("call did not register")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not stop while writer was unavailable")
	}
	term.mu.Lock()
	defer term.mu.Unlock()
	if len(term.pending) != 0 {
		t.Fatalf("leaked %d pending requests", len(term.pending))
	}
}

// lagCtx reports a deadline before its Err does, like a real context whose
// timer has not fired yet.
type lagCtx struct {
	context.Context
	dl time.Time
}

func (c lagCtx) Deadline() (time.Time, bool) { return c.dl, true }

// answer replies ok to every request read from c until c fails.
func answer(c net.Conn) {
	for {
		b, err := protocol.ReadFrame(c, 0)
		if err != nil {
			return
		}
		var req protocol.Envelope
		if json.Unmarshal(b, &req) != nil {
			return
		}
		out, _ := json.Marshal(map[string]any{"type": protocol.TypeResponse, "id": req.ID, "ok": true})
		if protocol.WriteFrame(c, out) != nil {
			return
		}
	}
}

func TestCallPastDeadlineKeepsConnection(t *testing.T) {
	srv, peer := net.Pipe()
	defer peer.Close()
	term := newTerminal(srv, protocol.Hello{}, Config{RequestTimeout: time.Minute, PingInterval: -1, TickBuffer: 1})
	defer term.Close()
	ctx := lagCtx{context.Background(), time.Now().Add(-time.Millisecond)}
	err := term.Call(ctx, "ping", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
	if err := term.Err(); err != nil {
		t.Fatalf("connection failed for a frame that was never sent: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if b, err := protocol.ReadFrame(peer, 0); err == nil {
		t.Fatalf("expired call was sent: %s", b)
	}
	// Clear the expired deadline before the answerer reads, or its first
	// ReadFrame can fail at once and the next call would hang.
	_ = peer.SetReadDeadline(time.Time{})
	go answer(peer)
	if err := term.Call(context.Background(), "ping", nil, nil); err != nil {
		t.Fatalf("next call: %v", err)
	}
}

func TestCallDeadlineDuringSlowWriteKeepsConnection(t *testing.T) {
	srv, peer := net.Pipe()
	defer peer.Close()
	term := newTerminal(srv, protocol.Hello{}, Config{RequestTimeout: time.Minute, PingInterval: -1, TickBuffer: 1})
	defer term.Close()
	// The deadline leaves scheduling slack before the write starts; the peer
	// reads after it has passed but well within minWriteBudget.
	ctx := lagCtx{context.Background(), time.Now().Add(200 * time.Millisecond)}
	go func() {
		time.Sleep(500 * time.Millisecond) // the peer is slow, not stuck
		answer(peer)
	}()
	if err := term.Call(ctx, "ping", nil, nil); err != nil {
		t.Fatalf("got %v", err)
	}
	if err := term.Err(); err != nil {
		t.Fatalf("connection failed: %v", err)
	}
}

func selfSignedTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

// A write timeout on a *tls.Conn is permanent: the connection must fail, not
// stay open returning DeadlineExceeded for every later call.
func TestCallWriteTimeoutOverTLSFailsConnection(t *testing.T) {
	rawSrv, rawPeer := net.Pipe()
	srv := tls.Server(rawSrv, selfSignedTLS(t))
	peer := tls.Client(rawPeer, &tls.Config{InsecureSkipVerify: true})
	defer peer.Close()
	hs := make(chan error, 1)
	go func() { hs <- peer.Handshake() }()
	if err := srv.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-hs; err != nil {
		t.Fatal(err)
	}
	term := newTerminal(srv, protocol.Hello{}, Config{RequestTimeout: time.Minute, PingInterval: -1, TickBuffer: 1})
	defer term.Close()

	// Nobody reads during call 1. Once the terminal fails, drain the raw pipe
	// so crypto/tls's close_notify does not wait out its own 5s deadline.
	call1Done := make(chan struct{})
	go func() {
		for term.Err() == nil {
			select {
			case <-call1Done:
				return
			case <-time.After(time.Millisecond):
			}
		}
		_, _ = io.Copy(io.Discard, rawPeer)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err1 := term.Call(ctx, "ping", nil, nil)
	close(call1Done)
	if err1 == nil {
		t.Fatal("call 1 succeeded with no reader")
	}
	if term.Err() == nil {
		go answer(peer)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	err := term.Call(ctx2, "ping", nil, nil)
	if err != nil && term.Err() == nil {
		t.Fatalf("zombie connection: call 2 err=%v while the terminal reports open", err)
	}
}
