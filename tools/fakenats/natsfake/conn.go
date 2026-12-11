package natsfake

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Transport names, as the EA reports them in its hello.
const (
	TransportWS  = "nats-ws"
	TransportTCP = "nats-tcp"
)

const maxWSFrame = 64 << 20

// Conn is one accepted client connection. A reader goroutine turns
// everything the client sends into Events; writes are under the scenario's
// control, including how they are split.
type Conn struct {
	ID        int
	Transport string
	Opened    time.Time

	nc       net.Conn
	br       *bufio.Reader
	ws       bool
	wmu      sync.Mutex
	events   chan Event
	autoPong atomic.Bool
	maxPay   atomic.Int64
	once     sync.Once
}

func newConn(id int, nc net.Conn, br *bufio.Reader, ws bool) *Conn {
	c := &Conn{ID: id, Opened: time.Now(), nc: nc, br: br, ws: ws,
		events: make(chan Event, 1<<14)}
	c.Transport = TransportTCP
	if ws {
		c.Transport = TransportWS
	}
	go c.read()
	return c
}

// Events delivers client operations in order; it is closed after a
// KindClosed event.
func (c *Conn) Events() <-chan Event { return c.events }

// SetAutoPong makes the reader answer every client PING with PONG.
func (c *Conn) SetAutoPong(on bool) { c.autoPong.Store(on) }

// SetMaxPayload is the max_payload the parser checks PUBs against.
func (c *Conn) SetMaxPayload(n int) { c.maxPay.Store(int64(n)) }

func (c *Conn) emit(e Event) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	c.events <- e
}

func (c *Conn) read() {
	defer close(c.events)
	var p Parser
	feed := func(b []byte) bool {
		p.MaxPayload = int(c.maxPay.Load())
		evs, err := p.Feed(b, time.Now())
		for _, e := range evs {
			if e.Kind == KindPing && c.autoPong.Load() {
				if werr := c.Send([]byte("PONG\r\n")); werr != nil {
					e.Err = "auto PONG: " + werr.Error()
				}
			}
			c.emit(e)
		}
		if err != nil {
			c.emit(Event{Kind: KindError, Err: err.Error()})
			return false
		}
		return true
	}
	var why error
	if !c.ws {
		buf := make([]byte, 64<<10)
		for {
			n, err := c.br.Read(buf)
			if n > 0 && !feed(buf[:n]) {
				why = errors.New("protocol error")
				break
			}
			if err != nil {
				why = err
				break
			}
		}
	} else {
		for {
			f, err := ReadFrame(c.br, maxWSFrame)
			if err != nil {
				why = err
				break
			}
			if !f.Masked {
				c.emit(Event{Kind: KindError, Err: fmt.Sprintf("ws: unmasked client frame (opcode %d)", f.Op)})
			}
			if f.RSV != 0 {
				c.emit(Event{Kind: KindError, Err: fmt.Sprintf("ws: reserved bits %d set", f.RSV)})
			}
			switch f.Op {
			case OpCont, OpText, OpBinary:
				if f.Op == OpText {
					c.emit(Event{Kind: KindError, Err: "ws: text frame (the EA must send binary frames)"})
				}
				if !feed(f.Payload) {
					why = errors.New("protocol error")
				}
			case OpPing:
				c.emit(Event{Kind: KindWSPing, Data: f.Payload})
			case OpPong:
				c.emit(Event{Kind: KindWSPong, Data: f.Payload})
			case OpClose:
				e := Event{Kind: KindWSClose}
				if len(f.Payload) >= 2 {
					e.Code = int(f.Payload[0])<<8 | int(f.Payload[1])
					e.Data = f.Payload[2:]
				}
				c.emit(e)
			default:
				c.emit(Event{Kind: KindError, Err: fmt.Sprintf("ws: unknown opcode %d", f.Op)})
			}
			if why != nil {
				break
			}
		}
	}
	if why == nil {
		why = io.EOF
	}
	c.emit(Event{Kind: KindClosed, Err: why.Error()})
}

// WriteRaw writes b to the socket as is (WebSocket frames included).
func (c *Conn) WriteRaw(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := c.nc.Write(b)
	return err
}

// Wrap frames NATS bytes for the transport: one binary frame on a WebSocket,
// unchanged on TCP.
func (c *Conn) Wrap(b []byte) []byte {
	if c.ws {
		return Frame(true, OpBinary, b)
	}
	return b
}

// Send writes NATS protocol bytes in one write (one frame on a WebSocket).
func (c *Conn) Send(b []byte) error { return c.WriteRaw(c.Wrap(b)) }

// Trickle writes raw bytes one at a time, pausing gap after each. The pause
// shapes the fault (one write per byte, so the client most likely reads
// them apart; its read boundaries are not observed); it is not used to wait
// for the client.
func (c *Conn) Trickle(raw []byte, gap time.Duration) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	for i := range raw {
		_ = c.nc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.nc.Write(raw[i : i+1]); err != nil {
			return fmt.Errorf("byte %d of %d: %w", i, len(raw), err)
		}
		time.Sleep(gap)
	}
	return nil
}

// Close closes the socket the ordinary way (FIN after any unsent data), with
// no WebSocket closing handshake.
func (c *Conn) Close() {
	c.once.Do(func() { _ = c.nc.Close() })
}

// Reset aborts the connection (RST).
func (c *Conn) Reset() {
	c.once.Do(func() {
		if tc, ok := c.nc.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = c.nc.Close()
	})
}
