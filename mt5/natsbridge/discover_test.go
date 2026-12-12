package natsbridge_test

// gomql5.discover clears the EA's tick subscriptions before the hello that
// answers it (docs/protocol.md "NATS transport": one Go process controls
// them; decision 2c). The EA itself runs only in a terminal, so its source is
// pinned here, and the fakes that stand in for it are held to the same order.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

// The discover branch of NatsTimer calls NatsDiscover, which empties g_subs
// and g_sub_last before PublishHello. Hello first would let a Go process
// that subscribes right after Accept race the clear and lose its
// subscription.
func TestEADiscoverClearsSubscriptions(t *testing.T) {
	ea := readFile(t, "../../mql5/Experts/GoBridge/GoBridge.mq5")
	if n := len(regexp.MustCompile(`if\(sid==g_sid_discover\)\s*NatsDiscover\(\);`).FindAllString(ea, -1)); n != 1 {
		t.Fatalf("%d discover branches calling NatsDiscover(), want 1", n)
	}
	const head = "void NatsDiscover()\n  {\n"
	at := strings.Index(ea, head)
	if at < 0 || strings.Count(ea, head) != 1 {
		t.Fatalf("GoBridge.mq5: %q not found once", head)
	}
	body := ea[at+len(head):]
	body = body[:strings.Index(body, "\n  }\n")]
	hello := strings.Index(body, "PublishHello();")
	if hello < 0 || strings.Count(body, "PublishHello();") != 1 {
		t.Fatalf("NatsDiscover does not publish the hello once:\n%s", body)
	}
	for _, clear := range []string{"ArrayResize(g_subs,0);", "ArrayResize(g_sub_last,0);"} {
		i := strings.Index(body, clear)
		if i < 0 || i > hello {
			t.Errorf("NatsDiscover has no %s before PublishHello():\n%s", clear, body)
		}
	}
}

// discoverOrder holds the fake EA's OnDiscover (entered/release) while a Go
// side starts (NewServer publishes discover), publishes a marker event from
// the EA's connection while the hook runs, then releases it. NATS keeps one
// publisher's order towards a subscriber, and a ChanSubscribe channel keeps
// the order of its connection, so obs sees the marker before the discover
// hello exactly when the hello went out after OnDiscover.
func discoverOrder(t *testing.T, obs *nats.Conn, entered, release chan struct{}, startGo func(), marker func() error) {
	t.Helper()
	msgs := make(chan *nats.Msg, 16)
	for _, subj := range []string{natsbridge.HelloSubject(node), natsbridge.EventSubject(node, "marker")} {
		sub, err := obs.ChanSubscribe(subj, msgs)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
	}
	if err := obs.Flush(); err != nil {
		t.Fatal(err)
	}
	startGo()
	waitFor(t, entered, 5*time.Second, "OnDiscover after NewServer's discover")
	err := marker()
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for len(got) < 2 {
		select {
		case m := <-msgs:
			got = append(got, m.Subject)
		case <-time.After(5 * time.Second):
			t.Fatalf("got %q within 5s, want the marker event, then the discover hello", got)
		}
	}
	if got[0] != natsbridge.EventSubject(node, "marker") || got[1] != natsbridge.HelloSubject(node) {
		t.Fatalf("got %q, want the marker event (sent while OnDiscover ran), then the discover hello: the fake answered discover before clearing", got)
	}
}

// heldHook returns an OnDiscover that signals entered and waits for release,
// once (later discovers pass through).
func heldHook() (hook func(), entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	return func() { once.Do(func() { close(entered); <-release }) }, entered, release
}

func TestNATSFakeEAClearsBeforeDiscoverHello(t *testing.T) {
	url := runNATS(t, 0)
	ea := mt5test.NewNATS(node) // no heartbeat: the only hello after Connect answers discover
	hook, entered, release := heldHook()
	ea.OnDiscover = hook
	connectEA(t, url, ea) // its connect hello is flushed before obs subscribes
	discoverOrder(t, dial(t, url), entered, release,
		func() { newServer(t, url, natsbridge.Config{}) },
		func() error { return ea.SendEvent("marker", true) })
}

func TestWireEAClearsBeforeDiscoverHello(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		cs := runConfNATS(t, nil)
		ea := newWire()
		hook, entered, release := heldHook()
		ea.OnDiscover = hook
		wt.connect(t, cs, ea)
		if err := ea.Flush(5 * time.Second); err != nil { // the connect hello and SUBs are processed
			t.Fatal(err)
		}
		obs, err := nats.Connect(cs.ns.ClientURL(), nats.UserInfo("go", goPass))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(obs.Close)
		discoverOrder(t, obs, entered, release,
			func() { goServer(t, cs, natsbridge.Config{HeartbeatTimeout: -1}) },
			func() error { return ea.SendEvent("marker", true) })
		noServerErrors(t, ea)
	})
}

// subSet is the tick subscription set of a fake EA whose Handlers keep one,
// as GoBridge.mq5 keeps g_subs: subscribe_ticks adds the symbol,
// unsubscribe_ticks removes it ("" all), and OnDiscover empties it
// (NatsDiscover), as the OnDiscover doc tells tests to do.
type subSet struct {
	mu sync.Mutex
	m  map[string]bool
}

func (s *subSet) has(sym string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[sym]
}

func subsEA(node string) (*mt5test.NATSFakeEA, *subSet) {
	ea := mt5test.NewNATS(node)
	s := &subSet{m: map[string]bool{}}
	sym := func(p map[string]any) string { v, _ := p["symbol"].(string); return v }
	ea.Handlers["subscribe_ticks"] = func(p map[string]any) (any, *protocol.Error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.m[sym(p)] = true
		return true, nil
	}
	ea.Handlers["unsubscribe_ticks"] = func(p map[string]any) (any, *protocol.Error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if sym(p) == "" {
			clear(s.m)
		} else {
			delete(s.m, sym(p))
		}
		return true, nil
	}
	ea.OnDiscover = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		clear(s.m)
	}
	return ea, s
}

// helloWaiter subscribes obs to node's hellos and returns a func that waits
// for the next one.
func helloWaiter(t *testing.T, obs *nats.Conn, node string) func(what string) {
	t.Helper()
	msgs := make(chan *nats.Msg, 64)
	sub, err := obs.ChanSubscribe(natsbridge.HelloSubject(node), msgs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sub.Unsubscribe() })
	if err := obs.Flush(); err != nil {
		t.Fatal(err)
	}
	return func(what string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case m := <-msgs:
				var h struct{ Node string }
				if json.Unmarshal(m.Data, &h) == nil && h.Node == node {
					return
				}
			case <-deadline:
				t.Fatalf("no hello of node %s within 5s: %s", node, what)
			}
		}
	}
}

// The real app sequence on one connection: a discover (NewServer, or
// Server.Discover), then subscribe_ticks right behind it. GoBridge.mq5 serves
// both in wire order on its one thread (NatsTimer's Next loop), so the
// discover's clear comes first and the subscription survives. NATSFakeEA must
// do the same, or a test that clears its subscription state in OnDiscover
// loses subscriptions the EA keeps.
func TestNATSFakeEAServesDiscoverThenRPCInOrder(t *testing.T) {
	for _, single := range []bool{false, true} {
		t.Run(fmt.Sprintf("SingleThreaded=%v", single), func(t *testing.T) {
			url := runNATS(t, 0)
			ea, subs := subsEA(node) // no heartbeat: every hello after Connect answers a discover
			ea.SingleThreaded = single
			connectEA(t, url, ea)
			waitHello := helloWaiter(t, dial(t, url), node)
			srv := newServer(t, url, natsbridge.Config{HeartbeatTimeout: -1})
			term := accept(t, srv)
			waitHello("the reply to NewServer's discover")
			const rounds = 200
			lost := 0
			for i := 0; i < rounds; i++ {
				if err := srv.Discover(); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := term.SubscribeTicks(ctx, "EURUSD")
				cancel()
				if err != nil {
					t.Fatal(err)
				}
				waitHello("the reply to Server.Discover") // OnDiscover has run
				if !subs.has("EURUSD") {
					lost++
				}
			}
			if lost > 0 {
				t.Fatalf("%d/%d subscribe_ticks sent right behind gomql5.discover on the same connection were answered OK and then lost to the discover's clear: the fake served them out of wire order (GoBridge.mq5 loses none)", lost, rounds)
			}
		})
	}
}

// gomql5.discover is one subject for every EA, so a Go process that starts
// (NewServer) clears the tick subscriptions of every node, not only of the
// node it is interested in (docs/protocol.md, gomql5.discover row). The
// subject carries no node; the EA side is pinned by TestEAWireMatchesContract
// (SUBJ_DISCOVER == natsbridge.SubjectDiscover).
func TestDiscoverClearsEveryNode(t *testing.T) {
	url := runNATS(t, 0)
	a, subsA := subsEA("nodeA")
	b, subsB := subsEA("nodeB")
	srv := newServer(t, url, natsbridge.Config{HeartbeatTimeout: -1}) // first: the connect hellos are accepted
	connectEA(t, url, a)
	connectEA(t, url, b)
	terms := map[string]*mt5.Terminal{}
	for len(terms) < 2 {
		term := accept(t, srv)
		terms[term.Hello().Node] = term
	}
	for _, n := range []string{"nodeA", "nodeB"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := terms[n].SubscribeTicks(ctx, "EURUSD")
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if !subsA.has("EURUSD") || !subsB.has("EURUSD") {
		t.Fatal("setup: both nodes should hold the subscription")
	}
	obs := dial(t, url)
	waitA, waitB := helloWaiter(t, obs, "nodeA"), helloWaiter(t, obs, "nodeB")
	newServer(t, url, natsbridge.Config{HeartbeatTimeout: -1}) // a second Go process, say for nodeB only
	waitA("nodeA's reply to the second Go process's discover: the discover did not reach every node (docs/protocol.md)")
	waitB("nodeB's reply to the second Go process's discover: the discover did not reach every node (docs/protocol.md)")
	if subsA.has("EURUSD") || subsB.has("EURUSD") {
		t.Fatalf("after a second Go process's discover: nodeA subscribed=%v nodeB subscribed=%v, want both cleared: gomql5.discover is one subject for every node (docs/protocol.md)", subsA.has("EURUSD"), subsB.has("EURUSD"))
	}
}
