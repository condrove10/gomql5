package mt5

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/condrove10/gomql5/protocol"
)

// Link is a message transport a Terminal can run over instead of the EA's
// TCP connection. It is the seam for transport packages such as
// mt5/natsbridge; applications normally never implement it.
//
// The contract is message-oriented, not byte-oriented: one call to RoundTrip
// carries one request object and returns one response object, and events are
// pushed by the Link through the LinkFeed returned by NewLinkTerminal.
//
// The smallest surface that lets another package build Terminals is exported:
// Link, NewLinkTerminal and LinkFeed. The Terminal API itself is unchanged, and
// everything above the transport (Call and the typed wrappers, request
// timeouts, tick decoding, ReceivedAt, DroppedTicks, Done/Err/Close) is the
// same code as on the direct path.
type Link interface {
	// RoundTrip sends one encoded request object and returns the EA's
	// encoded response object. It must return promptly once ctx is done
	// (the Terminal cancels ctx when it closes). Return an error wrapping
	// ErrClosed when the EA is known to be gone: the Terminal then closes
	// with ErrClosed. Any other error fails only this call.
	RoundTrip(ctx context.Context, request []byte) ([]byte, error)
	// RemoteAddr identifies the EA for Terminal.RemoteAddr. Must not be nil.
	RemoteAddr() net.Addr
	// Close releases the Link (subscriptions, timers). The Terminal calls it
	// exactly once, when it closes, and does not call RoundTrip afterwards.
	Close() error
}

// linkIDs numbers requests sent over any Link, so request ids are unique per
// Go process rather than per Terminal (on NATS several Terminals of the same
// node may exist over time on the same subjects).
var linkIDs atomic.Uint64

// NewLinkTerminal returns a Terminal that talks to the EA through link, and
// the LinkFeed the transport uses to deliver events and to close it.
//
// hello is what Terminal.Hello reports (Token is cleared). cfg is the same
// Config a Server takes; the transport-independent fields apply unchanged:
// RequestTimeout, PingInterval (the heartbeat ping is a normal Call), MaxFrame
// (the largest accepted response or event), TickBuffer and Logger. Token,
// AllowNoToken and HandshakeTimeout are the transport's business and are
// ignored here.
func NewLinkTerminal(link Link, hello protocol.Hello, cfg Config) (*Terminal, *LinkFeed) {
	if link == nil {
		panic("mt5: NewLinkTerminal with nil Link")
	}
	cfg.setDefaults()
	hello.Token = ""
	t := &Terminal{
		link:    link,
		hello:   hello,
		cfg:     cfg,
		pending: make(map[uint64]chan *protocol.Envelope),
		ticks:   make(chan Tick, cfg.TickBuffer),
		done:    make(chan struct{}),
	}
	t.linkDone, t.linkCancel = context.WithCancel(context.Background())
	if cfg.PingInterval > 0 {
		go t.pingLoop()
	}
	return t, &LinkFeed{t: t}
}

// LinkFeed is the transport side of a Terminal built by NewLinkTerminal.
// Its methods are safe for concurrent use and are no-ops once the Terminal
// has closed.
type LinkFeed struct{ t *Terminal }

// Event delivers one message the EA sent outside a request (an event
// object, see docs/protocol.md "Events"). receivedAt should be taken when the
// transport received the message; it becomes Tick.ReceivedAt. Ticks are
// queued without blocking: when Ticks() is full the tick is dropped and
// counted in DroppedTicks, exactly as on the direct path.
func (f *LinkFeed) Event(msg []byte, receivedAt time.Time) {
	t := f.t
	if len(msg) > t.cfg.MaxFrame {
		t.cfg.Logger.Warn("mt5: event too large", "bytes", len(msg), "max", t.cfg.MaxFrame)
		return
	}
	var env protocol.Envelope
	if err := json.Unmarshal(msg, &env); err != nil {
		t.cfg.Logger.Warn("mt5: bad event message", "err", err)
		return
	}
	if env.Type != protocol.TypeEvent {
		t.cfg.Logger.Warn("mt5: unexpected message type on event path", "type", env.Type)
		return
	}
	t.evMu.Lock()
	defer t.evMu.Unlock()
	if t.evClosed {
		return
	}
	t.handleEvent(&env, receivedAt)
}

// Close closes the Terminal with err (ErrClosed when err is nil), failing
// pending calls, closing Ticks() and Done(), and calling Link.Close.
func (f *LinkFeed) Close(err error) {
	if err == nil {
		err = ErrClosed
	}
	f.t.fail(err)
}

// callLink is Call's body on the link path; ctx already has a deadline.
func (t *Terminal) callLink(ctx context.Context, method string, params map[string]any, out any) error {
	t.mu.Lock()
	closed := t.pending == nil
	err := t.err
	t.mu.Unlock()
	if closed {
		return err
	}
	id := linkIDs.Add(1)
	payload, err := json.Marshal(protocol.Request{ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	// As on the direct path, a call that has already expired is not sent.
	if dl, ok := ctx.Deadline(); ctx.Err() != nil || (ok && !time.Now().Before(dl)) {
		err := ctx.Err()
		if err == nil {
			err = context.DeadlineExceeded
		}
		return fmt.Errorf("mt5: %s: %w", method, err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(t.linkDone, cancel)
	defer stop()

	b, err := t.link.RoundTrip(rctx, payload)
	if err != nil {
		// fail() sets t.err, then cancels linkDone, then calls Link.Close and
		// only then closes t.done. A call released by that cancellation must
		// report why the Terminal closed, not "context canceled", so test
		// linkDone, not t.done.
		if t.linkDone.Err() != nil {
			return t.Err()
		}
		if errors.Is(err, ErrClosed) {
			t.fail(ErrClosed)
			return t.Err()
		}
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("mt5: %s: %w", method, cerr)
		}
		return fmt.Errorf("mt5: %s: %w", method, err)
	}
	if len(b) > t.cfg.MaxFrame {
		return fmt.Errorf("mt5: %s: %w: %d > %d bytes", method, protocol.ErrFrameTooLarge, len(b), t.cfg.MaxFrame)
	}
	var env protocol.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("mt5: decode %s response: %w", method, err)
	}
	if env.Type != protocol.TypeResponse || env.ID != id {
		return fmt.Errorf("mt5: %s: unexpected response (type %q, id %d, want res %d)", method, env.Type, env.ID, id)
	}
	return decodeResult(method, &env, out)
}
