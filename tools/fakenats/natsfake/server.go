// Package natsfake is a scripted NATS server for testing the GoBridge EA's
// NATS client (mql5/Include/GoBridge/Nats.mqh and Ws.mqh) from the outside.
//
// It listens on a TCP port (nats://) and a WebSocket port (ws://, RFC 6455
// server side, no extensions), hands every accepted connection to the
// scenario as a *Conn, and records everything the client sends as Events.
// Unlike nats-server it does nothing on its own: the scenario decides what
// INFO says, when PONG is sent, how bytes are split across writes and
// WebSocket frames, and when the socket closes. The WebSocket listener can
// refuse the upgrade (HTTP 400) to force the client onto TCP.
package natsfake

import (
	"bufio"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// WSMode says how the WebSocket listener answers an opening handshake.
type WSMode int32

const (
	WSAccept    WSMode = iota // 101 Switching Protocols
	WSRefuse400               // 400 Bad Request, then close
)

// Refusal records one refused WebSocket upgrade.
type Refusal struct {
	At  time.Time
	Err string // non-empty when the request itself was invalid
}

// Server owns the two listeners.
type Server struct {
	tcp, ws  net.Listener
	conns    chan *Conn
	refusals chan Refusal
	mode     atomic.Int32
	upGap    atomic.Int64 // >0: trickle the 101 response head, one byte per write
	upExtra  atomic.Pointer[[]byte]
	nextID   atomic.Int64
	wsDials  atomic.Int64 // TCP connections accepted on the WebSocket port
	wg       sync.WaitGroup
	// Logf, when set, reports listener-level problems (bad handshakes).
	Logf func(format string, args ...any)
}

// Listen starts both listeners (addresses as for net.Listen).
func Listen(tcpAddr, wsAddr string) (*Server, error) {
	t, err := net.Listen("tcp", tcpAddr)
	if err != nil {
		return nil, err
	}
	w, err := net.Listen("tcp", wsAddr)
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	s := &Server{tcp: t, ws: w, conns: make(chan *Conn, 64), refusals: make(chan Refusal, 64)}
	s.wg.Add(2)
	go s.accept(t, false)
	go s.accept(w, true)
	return s, nil
}

// TCPAddr and WSAddr are the bound addresses.
func (s *Server) TCPAddr() net.Addr { return s.tcp.Addr() }
func (s *Server) WSAddr() net.Addr  { return s.ws.Addr() }

// SetWSMode changes how later WebSocket handshakes are answered.
func (s *Server) SetWSMode(m WSMode) { s.mode.Store(int32(m)) }

// SetUpgradeTrickle makes later 101 responses go out one byte per write with
// gap between writes (0 = one write).
func (s *Server) SetUpgradeTrickle(gap time.Duration) { s.upGap.Store(int64(gap)) }

// SetUpgradeExtra makes later 101 responses carry b (already framed) in the
// same write, as when the client reads the head and the first frames at once.
// nil turns it off.
func (s *Server) SetUpgradeExtra(b []byte) {
	if b == nil {
		s.upExtra.Store(nil)
		return
	}
	s.upExtra.Store(&b)
}

// Next returns the next accepted connection (TCP, or WebSocket after a
// successful upgrade).
func (s *Server) Next(ctx context.Context) (*Conn, error) {
	select {
	case c := <-s.conns:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Conns delivers accepted connections, like Next, for use in a select.
func (s *Server) Conns() <-chan *Conn { return s.conns }

// WSDials counts the TCP connections accepted on the WebSocket port so far,
// whether or not they completed the upgrade.
func (s *Server) WSDials() int64 { return s.wsDials.Load() }

// Refusals delivers every refused WebSocket upgrade.
func (s *Server) Refusals() <-chan Refusal { return s.refusals }

// Close stops both listeners. Accepted connections stay open.
func (s *Server) Close() error {
	err := errors.Join(s.tcp.Close(), s.ws.Close())
	s.wg.Wait()
	return err
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) accept(l net.Listener, ws bool) {
	defer s.wg.Done()
	for {
		nc, err := l.Accept()
		if err != nil {
			return
		}
		if tc, ok := nc.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true) // each write is its own segment
		}
		if !ws {
			s.conns <- newConn(int(s.nextID.Add(1)), nc, bufio.NewReader(nc), false)
			continue
		}
		s.wsDials.Add(1)
		go s.upgrade(nc)
	}
}

func (s *Server) upgrade(nc net.Conn) {
	br := bufio.NewReader(nc)
	_ = nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	u, err := ReadUpgrade(br)
	_ = nc.SetReadDeadline(time.Time{})
	if err != nil {
		s.logf("ws handshake from %s: %v", nc.RemoteAddr(), err)
	}
	if err != nil || WSMode(s.mode.Load()) == WSRefuse400 {
		_ = nc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, _ = nc.Write(BadRequest)
		_ = nc.Close()
		r := Refusal{At: time.Now()}
		if err != nil {
			r.Err = err.Error()
		}
		select {
		case s.refusals <- r:
		default:
		}
		return
	}
	head := SwitchingProtocols(u.Key)
	if extra := s.upExtra.Load(); extra != nil {
		head = append(head, *extra...)
	}
	if gap := time.Duration(s.upGap.Load()); gap > 0 {
		for i := range head {
			if _, err := nc.Write(head[i : i+1]); err != nil {
				_ = nc.Close()
				return
			}
			time.Sleep(gap)
		}
	} else if _, err := nc.Write(head); err != nil {
		_ = nc.Close()
		return
	}
	s.conns <- newConn(int(s.nextID.Add(1)), nc, br, true)
}
