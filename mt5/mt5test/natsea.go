package mt5test

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/protocol"
)

// NATSFakeEA behaves like GoBridge.mq5 with InpTransport=nats: it connects
// to a NATS server, answers requests on gomql5.<node>.rpc with the same
// Handlers as FakeEA, publishes its hello on gomql5.hello.<node> (on connect,
// every HeartbeatInterval and in reply to gomql5.discover, after OnDiscover),
// publishes events on gomql5.<node>.evt.<event> and says bye on
// gomql5.bye.<node>.
//
// Requests and discovers are served by one goroutine in the order the NATS
// server delivered them, as NatsTimer's Next loop does on the EA: a request
// sent right behind a discover on the same connection is served after the
// discover's OnDiscover, never before it.
//
// The subjects are spelled out here, not taken from mt5/natsbridge, so the
// fake checks the wire contract of docs/protocol.md independently.
type NATSFakeEA struct {
	// Hello is published as is, except that Token is always cleared and
	// that HeartbeatMs, when 0, is sent as HeartbeatInterval in ms, as
	// GoBridge.mq5 sends InpHeartbeatMs (so with HeartbeatInterval 0 the
	// key is left out). NewNATS fills Node, Session (random) and Transport
	// ("nats-tcp").
	Hello    protocol.Hello
	Handlers map[string]Handler
	// HeartbeatInterval is the hello period (InpHeartbeatMs). 0 sends no
	// periodic hello.
	HeartbeatInterval time.Duration
	// SingleThreaded makes the periodic hello and the reply to discover wait
	// while a request handler runs, as on the EA, where requests, hellos and
	// ticks share the one MQL5 thread: a handler that blocks also stops the
	// heartbeat, and the hello that was due goes out right after it returns.
	SingleThreaded bool
	// OnDiscover runs on gomql5.discover before the hello that answers it
	// (on the EA's thread when SingleThreaded). GoBridge.mq5 clears its tick
	// subscriptions there (docs/protocol.md: one Go process controls them);
	// a test whose Handlers keep subscription state resets it here.
	OnDiscover func()

	ea     *FakeEA // request recording and dispatch
	nc     *nats.Conn
	rpc    *nats.Subscription
	mu     sync.Mutex
	thread sync.Mutex // the MQL5 thread when SingleThreaded
	stopHB chan struct{}
	hbDone chan struct{}
	stopRx chan struct{} // ends the dispatch goroutine
}

// dispatchBuffer bounds the requests and discovers waiting for the dispatch
// goroutine; past it nats.go drops the message as a slow consumer, as it
// would for an async subscription past its pending limit.
const dispatchBuffer = 4096

// NewNATS returns a NATS fake EA for node with the same default hello and
// handlers as New and a fresh random session.
func NewNATS(node string) *NATSFakeEA {
	base := New("")
	h := base.Hello
	h.Node, h.Session, h.Transport = node, NewSession(), "nats-tcp"
	return &NATSFakeEA{Hello: h, Handlers: base.Handlers}
}

// NewSession returns a random session value, as the EA makes per connection.
func NewSession() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Connect connects to url, subscribes to the rpc and discover subjects,
// publishes the hello and starts the heartbeat.
func (f *NATSFakeEA) Connect(url string, opts ...nats.Option) error {
	f.ea = &FakeEA{Handlers: f.Handlers}
	nc, err := nats.Connect(url, opts...)
	if err != nil {
		return err
	}
	f.nc = nc
	// One channel for both subjects: nats.go fills it from its read loop in
	// wire order (two async subscriptions would each get a goroutine).
	msgs := make(chan *nats.Msg, dispatchBuffer)
	rpc, err := nc.ChanSubscribe("gomql5."+f.Hello.Node+".rpc", msgs)
	if err != nil {
		nc.Close()
		return err
	}
	f.rpc = rpc
	if _, err := nc.ChanSubscribe("gomql5.discover", msgs); err != nil {
		nc.Close()
		return err
	}
	f.stopRx = make(chan struct{})
	go f.dispatch(msgs, rpc, f.stopRx)
	if err := f.PublishHello(); err != nil {
		nc.Close()
		return err
	}
	if err := nc.Flush(); err != nil {
		nc.Close()
		return err
	}
	if f.HeartbeatInterval > 0 {
		f.stopHB, f.hbDone = make(chan struct{}), make(chan struct{})
		go f.heartbeat(f.HeartbeatInterval, f.stopHB, f.hbDone)
	}
	return nil
}

// dispatch serves requests and discovers one at a time, in wire order.
func (f *NATSFakeEA) dispatch(msgs <-chan *nats.Msg, rpc *nats.Subscription, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case m := <-msgs:
			if m.Sub == rpc {
				if rpc.IsValid() { // StopServing drops what is still queued
					f.serveRPC(m)
				}
				continue
			}
			release := f.onThread()
			if f.OnDiscover != nil {
				f.OnDiscover()
			}
			_ = f.PublishHello()
			release()
		}
	}
}

func (f *NATSFakeEA) serveRPC(m *nats.Msg) {
	defer f.onThread()()
	out, reply, err := f.ea.answer(m.Data)
	if err != nil || !reply {
		return
	}
	if err := m.Respond(out); err != nil && f.nc.IsConnected() {
		// As GoBridge.mq5 NatsRpc does: a response the client refuses
		// (over the server's max_payload) is replaced by an error
		// response, so the call fails at once instead of timing out.
		_ = m.Respond(tooLarge(m.Data, err))
	}
}

func (f *NATSFakeEA) heartbeat(every time.Duration, stop, done chan struct{}) {
	defer close(done)
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
			release := f.onThread()
			_ = f.PublishHello()
			release()
		}
	}
}

// onThread takes the EA's single thread when SingleThreaded and returns
// the func that releases it.
func (f *NATSFakeEA) onThread() func() {
	if !f.SingleThreaded {
		return func() {}
	}
	f.thread.Lock()
	return f.thread.Unlock
}

// PublishHello publishes the hello once.
func (f *NATSFakeEA) PublishHello() error {
	f.mu.Lock()
	h := f.Hello
	f.mu.Unlock()
	h.Token = ""
	if h.HeartbeatMs == 0 {
		h.HeartbeatMs = int(f.HeartbeatInterval / time.Millisecond)
	}
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return f.nc.Publish("gomql5.hello."+h.Node, b)
}

// tooLarge is the EA's E_FAIL response for a response it could not publish.
func tooLarge(req []byte, why error) []byte {
	var r struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(req, &r)
	b, _ := json.Marshal(map[string]any{
		"type": protocol.TypeResponse, "id": r.ID, "ok": false,
		"error": &protocol.Error{Code: protocol.ErrCodeFail, Message: "response too large: " + why.Error()},
	})
	return b
}

// StopHeartbeat stops the periodic hello (the EA hangs but stays connected).
func (f *NATSFakeEA) StopHeartbeat() {
	if f.stopHB == nil {
		return
	}
	close(f.stopHB)
	<-f.hbDone
	f.stopHB = nil
}

// StopServing drops the rpc subscription, so requests get "no responders"
// while the connection and the heartbeat stay up.
func (f *NATSFakeEA) StopServing() error {
	if err := f.rpc.Unsubscribe(); err != nil {
		return err
	}
	return f.nc.Flush()
}

// Requests returns every request received so far (as decoded flat objects).
func (f *NATSFakeEA) Requests() []map[string]any {
	if f.ea == nil {
		return nil
	}
	return f.ea.Requests()
}

// SendEvent publishes an event object on gomql5.<node>.evt.<event>.
func (f *NATSFakeEA) SendEvent(event string, data any) error {
	d, err := json.Marshal(data)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(protocol.Envelope{Type: protocol.TypeEvent, Event: event, Data: d})
	return f.SendRaw(event, b)
}

// SendRaw publishes an arbitrary payload on gomql5.<node>.evt.<event>.
func (f *NATSFakeEA) SendRaw(event string, b []byte) error {
	return f.nc.Publish("gomql5."+f.Hello.Node+".evt."+event, b)
}

// Flush waits until the NATS server has processed everything published so far.
func (f *NATSFakeEA) Flush() error { return f.nc.Flush() }

// Bye publishes {"node","session"} on gomql5.bye.<node>, as the EA does on a clean
// shutdown. It does not disconnect.
func (f *NATSFakeEA) Bye() error {
	b, _ := json.Marshal(map[string]string{"node": f.Hello.Node, "session": f.Hello.Session})
	if err := f.nc.Publish("gomql5.bye."+f.Hello.Node, b); err != nil {
		return err
	}
	return f.nc.Flush()
}

// Close stops the heartbeat and disconnects without a bye.
func (f *NATSFakeEA) Close() error {
	if f.nc == nil {
		return errors.New("mt5test: not connected")
	}
	f.StopHeartbeat()
	f.nc.Close()
	if f.stopRx != nil {
		close(f.stopRx) // a handler still running finishes first
		f.stopRx = nil
	}
	return nil
}
