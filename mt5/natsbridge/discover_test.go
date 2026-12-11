package natsbridge_test

// gomql5.discover clears the EA's tick subscriptions before the hello that
// answers it (docs/protocol.md "NATS transport": one Go process controls
// them; decision 2c). The EA itself runs only in a terminal, so its source is
// pinned here, and the fakes that stand in for it are held to the same order.

import (
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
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
	for _, subj := range []string{natsbridge.SubjectHello, natsbridge.EventSubject(node, "marker")} {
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
	if got[0] != natsbridge.EventSubject(node, "marker") || got[1] != natsbridge.SubjectHello {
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
