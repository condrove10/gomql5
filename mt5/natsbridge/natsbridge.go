// Package natsbridge runs mt5 Terminals over NATS instead of a direct TCP
// connection (docs/protocol.md, "NATS transport").
//
// The GoBridge EA (InpTransport=nats) and the Go application both connect to
// a NATS server. The EA announces itself on gomql5.hello.<node>; a Server
// turns each new (node, session) pair into an *mt5.Terminal with the usual
// API. Requests travel as NATS requests on gomql5.<node>.rpc and events arrive
// on gomql5.<node>.evt.<event>. Every subject an EA uses names its node, so
// the NATS server can hold each node's user to its own subjects (UsersConf):
//
//	nc, _ := nats.Connect("nats://127.0.0.1:4222", nats.UserInfo(user, pass))
//	srv, _ := natsbridge.NewServer(nc, natsbridge.Config{})
//	term, _ := srv.Accept(ctx)
//	tick, _ := term.SymbolInfoTick(ctx, "EURUSD")
//
// Lifecycle: a new session for a known node closes the node's previous
// Terminal with mt5.ErrClosed before the new one is offered to Accept (renew
// tick subscriptions on it, as after a reconnect in direct mode). A Terminal
// also closes with mt5.ErrClosed when its hellos stop for its heartbeat
// timeout (Config.HeartbeatTimeout, else 3 x the hello's heartbeat_ms), when
// a ping fails (mt5.Config.PingInterval; the close error also wraps the
// ping's own error), when the EA says bye, and when a request finds no
// subscriber on the node's rpc subject (NATS "no responders"). A node whose
// event subject the NATS server refuses to the Go user is not offered: its
// Terminal is closed with that error. A hello or bye whose body names another
// node than its subject is dropped (and logged): the server checked the
// subject, not the body. When the *nats.Conn closes for good (the caller
// closes it, or its reconnect attempts run out), the Server shuts down: every
// Terminal closes with mt5.ErrClosed and Accept returns an error matching
// both mt5.ErrServerClosed and nats.ErrConnectionClosed.
package natsbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/protocol"
)

// Subjects (docs/protocol.md, "NATS transport").
const (
	SubjectDiscover = "gomql5.discover" // Go -> EA: {} asks every EA to publish its hello now
	// HelloWildcard and ByeWildcard are what the Go side subscribes to; an
	// EA publishes on HelloSubject and ByeSubject of its own node.
	HelloWildcard = "gomql5.hello.*"
	ByeWildcard   = "gomql5.bye.*"
)

// HelloSubject is the subject node publishes its hello to (on connect, every
// InpHeartbeatMs, on discover).
func HelloSubject(node string) string { return "gomql5.hello." + node }

// ByeSubject is the subject node publishes {"node","session"} to on a clean
// shutdown.
func ByeSubject(node string) string { return "gomql5.bye." + node }

// RPCSubject is the subject requests for node are sent to.
func RPCSubject(node string) string { return "gomql5." + node + ".rpc" }

// EventSubject is the subject node publishes event to (e.g. "tick").
func EventSubject(node, event string) string { return "gomql5." + node + ".evt." + event }

// DefaultHeartbeatTimeout is 3 x the EA's default InpHeartbeatMs (2000 ms).
// It applies when Config.HeartbeatTimeout is 0 and the hello carries no
// usable heartbeat_ms.
const DefaultHeartbeatTimeout = 6 * time.Second

// The range of a usable hello heartbeat_ms. GoBridge.mq5 refuses an
// InpHeartbeatMs outside [MinHeartbeatMs, MaxHeartbeatMs] at init (the
// range is pinned by TestEAHeartbeatBoundsMatchGo). Above MaxHeartbeatMs
// (10 min) a dead EA would hold its node for over half an hour; such a value,
// like a negative one, is taken as a fault: the Server logs it and uses
// DefaultHeartbeatTimeout.
const (
	MinHeartbeatMs = 100
	MaxHeartbeatMs = 600_000
)

// Config configures a Server.
type Config struct {
	// Config is applied to every Terminal: RequestTimeout, PingInterval,
	// MaxFrame, TickBuffer and Logger mean what they mean for mt5.Server
	// (see mt5.NewLinkTerminal). Token, AllowNoToken and HandshakeTimeout
	// are not used: NATS users and subject permissions replace the token.
	mt5.Config
	// HeartbeatTimeout closes a Terminal whose hellos stop for this long,
	// whatever period the EA announces. 0 (the default) takes the timeout
	// per Terminal from its first hello: 3 x heartbeat_ms when it lies in
	// [MinHeartbeatMs, MaxHeartbeatMs], else DefaultHeartbeatTimeout (a
	// warning is logged when heartbeat_ms is present but out of range, 0
	// included; a missing or null heartbeat_ms is not warned).
	// Negative disables.
	HeartbeatTimeout time.Duration
}

// Server finds GoBridge EAs on a NATS connection and offers each new
// (node, session) as a Terminal through Accept. It mirrors mt5.Server.
type Server struct {
	nc   *nats.Conn
	cfg  Config
	log  *slog.Logger
	subs []*nats.Subscription

	status  chan nats.Status // nc.StatusChanged(nats.CLOSED); removed by Close
	watched chan struct{}    // closed when watch returns

	mu     sync.Mutex
	closed bool
	err    error             // what Accept returns once closed
	nodes  map[string]*peer  // current session per node
	bye    map[string]string // node -> last session that said bye
	queue  []*mt5.Terminal   // created, not yet accepted
	notify chan struct{}     // cap 1: queue grew
	done   chan struct{}
}

// NewServer subscribes to gomql5.hello.* and gomql5.bye.* on nc and publishes
// gomql5.discover, so EAs that are already running announce themselves at
// once (and drop the tick subscriptions they had; see Discover). It fails with an error wrapping nats.ErrPermissionViolation when the
// NATS server refuses either subscription. The caller keeps ownership of nc:
// Server.Close does not close it. The Server watches nc for nats.CLOSED with
// its own status listener (the caller's ClosedHandler is left alone) and
// shuts down when nc closes for good.
func NewServer(nc *nats.Conn, cfg Config) (*Server, error) {
	if nc == nil {
		return nil, errors.New("natsbridge: nil *nats.Conn")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		nc: nc, cfg: cfg, log: log,
		nodes:   make(map[string]*peer),
		bye:     make(map[string]string),
		notify:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		watched: make(chan struct{}),
		err:     mt5.ErrServerClosed,
	}
	// Registered before the first Subscribe: if nc closes after that, the
	// CLOSED event waits in the channel's buffer for watch. If nc is already
	// closed, Subscribe fails. This order is reviewed, not tested: a close
	// that lands between Subscribe and the end of NewServer cannot be timed
	// from outside, and registering later would leave Accept and idle
	// Terminals waiting after such a close. Keep it first.
	s.status = nc.StatusChanged(nats.CLOSED)
	fail := func(err error) (*Server, error) {
		nc.RemoveStatusListener(s.status)
		s.unsubscribe()
		return nil, err
	}
	prev := nc.LastError()
	for subj, h := range map[string]nats.MsgHandler{HelloWildcard: s.onHello, ByeWildcard: s.onBye} {
		sub, err := nc.Subscribe(subj, h)
		if err != nil {
			return fail(fmt.Errorf("natsbridge: subscribe %s: %w", subj, err))
		}
		s.subs = append(s.subs, sub)
	}
	// The subscriptions must be in place on the server before EAs answer.
	if err := nc.Flush(); err != nil {
		return fail(fmt.Errorf("natsbridge: flush: %w", err))
	}
	for _, subj := range []string{HelloWildcard, ByeWildcard} {
		if err := subDenied(nc, prev, subj); err != nil {
			return fail(fmt.Errorf("natsbridge: subscribe %s: %w", subj, err))
		}
	}
	if err := s.Discover(); err != nil {
		return fail(err)
	}
	go s.watch()
	return s, nil
}

// watch shuts the Server down when nc reports CLOSED. It returns without
// doing so when Close removes the listener, which closes s.status.
func (s *Server) watch() {
	defer close(s.watched)
	for st := range s.status {
		if st == nats.CLOSED {
			s.log.Warn("natsbridge: NATS connection closed; closing the Server")
			s.shutdown(fmt.Errorf("%w: %w", mt5.ErrServerClosed, nats.ErrConnectionClosed))
			return
		}
	}
}

// Discover publishes gomql5.discover; every connected EA, of every node,
// clears its tick subscriptions, then replies with its hello
// (docs/protocol.md: one Go process controls them). NewServer calls it once,
// so subscribe after Accept; another process's NewServer clears this one's
// subscriptions on every node.
func (s *Server) Discover() error {
	if err := s.nc.Publish(SubjectDiscover, []byte("{}")); err != nil {
		return fmt.Errorf("natsbridge: publish %s: %w", SubjectDiscover, err)
	}
	return nil
}

// Accept waits for the next new (node, session). Terminals that closed while
// waiting in the queue (replaced, timed out, bye) are skipped.
func (s *Server) Accept(ctx context.Context) (*mt5.Terminal, error) {
	for {
		s.mu.Lock()
		for len(s.queue) > 0 {
			t := s.queue[0]
			s.queue[0] = nil
			s.queue = s.queue[1:]
			select {
			case <-t.Done():
				continue
			default:
			}
			s.mu.Unlock()
			return t, nil
		}
		closed, err := s.closed, s.err
		s.mu.Unlock()
		if closed {
			return nil, err
		}
		select {
		case <-s.notify:
		case <-s.done:
			continue // s.closed is set: return s.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Close stops accepting and closes every Terminal the Server created, accepted
// or not, with mt5.ErrClosed: their liveness tracking ends with the Server.
// (mt5.Server.Close leaves accepted Terminals open; a direct connection
// detects a dead peer by itself, a NATS Terminal cannot.) It removes the
// Server's status listener from nc and leaves nc open. After nc has closed,
// Close only does that and returns nil.
func (s *Server) Close() error {
	s.nc.RemoveStatusListener(s.status)
	<-s.watched
	return s.shutdown(mt5.ErrServerClosed)
}

// shutdown marks the Server closed with acceptErr as Accept's error,
// unsubscribes and closes every Terminal with mt5.ErrClosed. Only the first
// call does anything.
func (s *Server) shutdown(acceptErr error) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.err = acceptErr
	peers := make([]*peer, 0, len(s.nodes))
	for _, p := range s.nodes {
		peers = append(peers, p)
	}
	s.queue = nil
	close(s.done)
	s.mu.Unlock()
	err := s.unsubscribe()
	for _, p := range peers {
		p.feed.Close(mt5.ErrClosed)
	}
	return err
}

func (s *Server) unsubscribe() error {
	var errs []error
	for _, sub := range s.subs {
		if err := sub.Unsubscribe(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// subjectNode is the node token of a hello or bye subject (its last token).
func subjectNode(subject string) string { return subject[strings.LastIndexByte(subject, '.')+1:] }

// ReservedNodes are the node ids UsersConf, the Server and GoBridge.mq5
// refuse: the second tokens of the hello and bye subjects. Node hello's rpc
// subject gomql5.hello.rpc is node rpc's hello subject (bye likewise), so
// with both nodes, EA rpc could publish a request on its own hello subject,
// with a reply subject it reads, and node hello's EA would run and answer
// it (docs/protocol.md, "Node").
func ReservedNodes() []string { return []string{"hello", "bye"} }

// validNode reports whether node is one subject token of letters, digits,
// '-' and '_', and not one of ReservedNodes.
func validNode(node string) bool {
	if node == "" || slices.Contains(ReservedNodes(), node) {
		return false
	}
	for _, c := range node {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func (s *Server) onHello(m *nats.Msg) {
	var in struct {
		protocol.Hello
		// HeartbeatMs shadows Hello.HeartbeatMs (encoding/json takes the
		// shallower field) to tell a present 0, which is out of range, from
		// an absent key; null counts as absent.
		HeartbeatMs *int `json:"heartbeat_ms"`
	}
	if err := json.Unmarshal(m.Data, &in); err != nil {
		s.log.Warn("natsbridge: bad hello", "err", err)
		return
	}
	h, beatSet := in.Hello, in.HeartbeatMs != nil
	if beatSet {
		h.HeartbeatMs = *in.HeartbeatMs
	}
	switch {
	case h.Type != protocol.TypeHello:
		s.log.Warn("natsbridge: hello with wrong type", "type", h.Type)
		return
	case h.Proto != protocol.Version:
		s.log.Warn("natsbridge: hello with unsupported protocol", "node", h.Node, "proto", h.Proto, "want", protocol.Version)
		return
	case !validNode(h.Node):
		s.log.Warn("natsbridge: hello with invalid node", "node", h.Node)
		return
	case h.Session == "":
		s.log.Warn("natsbridge: hello without session", "node", h.Node)
		return
	case h.Node != subjectNode(m.Subject):
		s.log.Warn("natsbridge: hello for another node than its subject, dropped", "node", h.Node, "subject", m.Subject)
		return
	}
	h.Token = ""

	s.mu.Lock()
	if s.closed || s.bye[h.Node] == h.Session {
		s.mu.Unlock()
		return
	}
	old := s.nodes[h.Node]
	if old != nil && old.session == h.Session {
		old.beat()
		s.mu.Unlock()
		return
	}
	p := s.newPeer(h, beatSet)
	s.nodes[h.Node] = p
	s.mu.Unlock()

	if old != nil {
		s.log.Info("natsbridge: new session replaces old", "node", h.Node, "old", old.session, "new", h.Session)
		old.feed.Close(mt5.ErrClosed)
	}
	if err := p.subscribeEvents(); err != nil {
		s.log.Error("natsbridge: subscribe events", "node", h.Node, "err", err)
		p.feed.Close(fmt.Errorf("natsbridge: subscribe events: %w", err))
		return
	}
	s.mu.Lock()
	if !s.closed {
		s.queue = append(s.queue, p.term)
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Server) onBye(m *nats.Msg) {
	var b struct {
		Node    string `json:"node"`
		Session string `json:"session"`
	}
	if err := json.Unmarshal(m.Data, &b); err != nil || b.Node == "" || b.Session == "" {
		s.log.Warn("natsbridge: bad bye", "data", string(m.Data))
		return
	}
	if b.Node != subjectNode(m.Subject) {
		s.log.Warn("natsbridge: bye for another node than its subject, dropped", "node", b.Node, "subject", m.Subject)
		return
	}
	s.mu.Lock()
	s.bye[b.Node] = b.Session
	p := s.nodes[b.Node]
	if p != nil && p.session != b.Session {
		p = nil
	}
	s.mu.Unlock()
	if p != nil {
		s.log.Info("natsbridge: bye", "node", b.Node, "session", b.Session)
		p.feed.Close(mt5.ErrClosed)
	}
}

// peer is one (node, session) and the mt5.Link its Terminal runs over.
type peer struct {
	s             *Server
	node, session string
	addr          addr
	term          *mt5.Terminal
	feed          *mt5.LinkFeed

	mu     sync.Mutex
	closed bool
	evSub  *nats.Subscription
	timer  *time.Timer
	// timeout is the heartbeat timeout, fixed at the session's first hello
	// (heartbeatTimeout); later hellos of the session only reset the timer.
	timeout time.Duration
}

// newPeer builds the Terminal. beatSet says whether the hello carries
// heartbeat_ms (heartbeatTimeout). Called with s.mu held; makes no NATS calls.
func (s *Server) newPeer(h protocol.Hello, beatSet bool) *peer {
	p := &peer{s: s, node: h.Node, session: h.Session, addr: addr{node: h.Node, session: h.Session}}
	p.term, p.feed = mt5.NewLinkTerminal(p, h, s.cfg.Config)
	p.timeout = s.heartbeatTimeout(h, beatSet)
	s.log.Debug("natsbridge: new terminal", "node", h.Node, "session", h.Session, "heartbeat_ms", h.HeartbeatMs, "heartbeat_timeout", p.timeout)
	if d := p.timeout; d > 0 {
		p.timer = time.AfterFunc(d, func() {
			s.log.Warn("natsbridge: heartbeat timeout", "node", p.node, "session", p.session, "after", d)
			p.feed.Close(mt5.ErrClosed)
		})
	}
	return p
}

// heartbeatTimeout is the timeout for a Terminal announced by h: an explicit
// Config.HeartbeatTimeout (negative: none), else 3 x h.HeartbeatMs when it is
// in range, else DefaultHeartbeatTimeout, silently when the hello has no
// heartbeat_ms (beatSet false: absent or null).
func (s *Server) heartbeatTimeout(h protocol.Hello, beatSet bool) time.Duration {
	if d := s.cfg.HeartbeatTimeout; d != 0 {
		return d
	}
	switch ms := h.HeartbeatMs; {
	case !beatSet:
		return DefaultHeartbeatTimeout
	case ms < MinHeartbeatMs || ms > MaxHeartbeatMs:
		s.log.Warn("natsbridge: hello heartbeat_ms out of range, using the default timeout",
			"node", h.Node, "session", h.Session, "heartbeat_ms", ms,
			"min", MinHeartbeatMs, "max", MaxHeartbeatMs, "timeout", DefaultHeartbeatTimeout)
		return DefaultHeartbeatTimeout
	default:
		return 3 * time.Duration(ms) * time.Millisecond
	}
}

// beat records a hello from the peer's session.
func (p *peer) beat() {
	if p.timer != nil {
		p.timer.Reset(p.timeout)
	}
}

func (p *peer) subscribeEvents() error {
	subj := "gomql5." + p.node + ".evt.>"
	prev := p.s.nc.LastError()
	sub, err := p.s.nc.Subscribe(subj, func(m *nats.Msg) {
		p.feed.Event(m.Data, time.Now().UTC())
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return sub.Unsubscribe()
	}
	p.evSub = sub
	p.mu.Unlock()
	// Make the subscription effective before the Terminal is offered to
	// Accept, so no event published after Accept returns is lost.
	if err := p.s.nc.FlushTimeout(flushTimeout); err != nil {
		return err
	}
	return subDenied(p.s.nc, prev, subj)
}

// subDenied returns nc's last error if it is new since prev and is the NATS
// server refusing a subscription to subject. The server answers a refused SUB
// with -ERR before the PONG of a later flush, so after a flush the error, if
// any, is already recorded. nats.go keeps it only as the connection's
// LastError (and the async error callback) for an asynchronous subscription.
func subDenied(nc *nats.Conn, prev error, subject string) error {
	err := nc.LastError()
	if err == nil || (prev != nil && errors.Is(err, prev)) || !errors.Is(err, nats.ErrPermissionViolation) {
		return nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(`subscription to "`+subject+`"`)) {
		return nil
	}
	return err
}

// flushTimeout bounds the round trip that confirms an event subscription.
const flushTimeout = 2 * time.Second

// RoundTrip implements mt5.Link with a NATS request on gomql5.<node>.rpc.
func (p *peer) RoundTrip(ctx context.Context, req []byte) ([]byte, error) {
	m, err := p.s.nc.RequestWithContext(ctx, RPCSubject(p.node), req)
	if err != nil {
		if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, nats.ErrConnectionClosed) {
			return nil, fmt.Errorf("%w: %w", mt5.ErrClosed, err)
		}
		return nil, err
	}
	return m.Data, nil
}

// RemoteAddr implements mt5.Link.
func (p *peer) RemoteAddr() net.Addr { return p.addr }

// Close implements mt5.Link: the Terminal is closing.
func (p *peer) Close() error {
	p.mu.Lock()
	p.closed = true
	sub := p.evSub
	p.evSub = nil
	p.mu.Unlock()
	if p.timer != nil {
		p.timer.Stop()
	}
	p.s.mu.Lock()
	if p.s.nodes[p.node] == p {
		delete(p.s.nodes, p.node)
	}
	p.s.mu.Unlock()
	if sub != nil {
		if err := sub.Unsubscribe(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			return err
		}
	}
	return nil
}

// addr is a Terminal's RemoteAddr on NATS: "nats:<node>/<session>".
type addr struct{ node, session string }

func (a addr) Network() string { return "nats" }
func (a addr) String() string  { return "nats:" + a.node + "/" + a.session }
