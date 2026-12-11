package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// eaSource is the EA's MQL5 source: GoBridge.mq5 and its includes.
func eaSource(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob("../../mql5/Include/GoBridge/*.mqh")
	if err != nil || len(files) == 0 {
		t.Fatalf("no EA includes: %v", err)
	}
	files = append(files, "../../mql5/Experts/GoBridge/GoBridge.mq5")
	var sb strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
	}
	return sb.String()
}

var verbRe = regexp.MustCompile(`%(I64d|d|u|s)`)

// render fills a PrintFormat/StringFormat format the way MQL5 does for the
// verbs the EA uses here.
func render(format string, args ...string) string {
	i := 0
	return verbRe.ReplaceAllStringFunc(format, func(string) string {
		i++
		return args[i-1]
	})
}

// Every EA line checklog matches is pinned to the EA source: the format (or
// literal) must appear in mql5/ as an MQL5 string literal, and the line it
// produces must match checklog's pattern. A renamed message then fails here
// instead of turning a log check vacuous.
func TestEAStrings(t *testing.T) {
	src := eaSource(t)
	lit := func(s string) {
		t.Helper()
		if !strings.Contains(src, `"`+s+`"`) {
			t.Errorf("the EA source has no string literal %q", s)
		}
	}
	matches := func(name string, re *regexp.Regexp, line string) {
		t.Helper()
		if !re.MatchString(line) {
			t.Errorf("%s: %q does not match %s", name, line, re)
		}
	}
	contains := func(name, line, sub string) {
		t.Helper()
		if !strings.Contains(line, sub) {
			t.Errorf("%s: %q does not contain %q", name, line, sub)
		}
	}

	// reConnected (sessions, log-f).
	const fConnected = "GoBridge: connected to NATS %s via %s as node '%s' (session %s, max_payload %I64d)"
	lit(fConnected)
	l := render(fConnected, "172.30.0.2", "nats-ws", "t3", sessA, "1048576")
	matches("connected", reConnected, l)
	if sm := reConnected.FindStringSubmatch(l); sm == nil || sm[1] != "nats-ws" || sm[2] != "t3" || sm[3] != sessA {
		t.Errorf("connected: submatches %q", sm)
	}

	// Connect failures and disconnects (log-a, log-c, log-d, log-e).
	const fConnectFailed = "GoBridge: NATS connect to %s failed: %s"
	const fDisconnected = "GoBridge: disconnected from NATS (%s)"
	lit(fConnectFailed)
	lit(fDisconnected)
	lit("server: ") // Nats.mqh: Lost("server: "+e) for an -ERR before READY
	matches("auth failure", reAuthFail, render(fConnectFailed, "172.30.0.2", "server: "+"'Authorization Violation'"))
	contains("disconnect", render(fDisconnected, "x"), msgDisconnected)

	// log-a: the step timeouts.
	for _, s := range []string{"no INFO from server", "no PONG after CONNECT", "ws handshake: no response within timeout"} {
		lit(s)
	}
	// log-c: the stale-connection drop.
	lit(msgStale)
	// log-e: the server's close frame, code and reason.
	const fClosed = "ws: server closed the connection (%d%s%s)"
	lit(fClosed)
	contains("close 1001", render(fDisconnected, render(fClosed, "1001", " ", "t3 going away")), msgClose1001)

	// log-f: the fallback after a refused upgrade.
	const fFallback = "GoBridge: nats websocket handshake failed (%s); falling back to nats://%s:%u"
	lit(fFallback)
	if !strings.Contains(src, `Fail("ws handshake: unexpected status '"+`) {
		t.Errorf("the EA source has no Fail(\"ws handshake: unexpected status '\"+...)")
	}
	matches("fallback", reFallback, render(fFallback, "ws handshake: unexpected status 'HTTP/1.1 400 Bad Request'", "172.30.0.2", "4222"))

	// log-h: the max_payload refusal.
	const fNotSent = "GoBridge: response to request %I64d not sent: %s"
	const fTooLarge = "payload of %d bytes exceeds the server's max_payload %I64d"
	lit(fNotSent)
	lit(fTooLarge)
	matches("too large", reTooLarge, render(fNotSent, "7402", render(fTooLarge, "459", "320")))

	// log-j: the dropped event.
	const fEvtNotSent = "GoBridge: %s event not sent: %s"
	lit(fEvtNotSent)
	if !strings.Contains(src, `NatsEvent("tick",`) {
		t.Errorf("the EA source does not publish tick events through NatsEvent(\"tick\", ...)")
	}
	matches("event drop", reEvtDrop, render(fEvtNotSent, "tick", render(fTooLarge, "175", "123")))

	// log-y, log-z: the bye line, on the session's connection or a new one.
	const fBye = "GoBridge: bye %s%s (node '%s', session %s)"
	lit(fBye)
	lit("sent")
	lit(" on a new connection")
	for _, how := range []string{"", " on a new connection"} {
		l := render(fBye, "sent", how, "t3", sessA)
		if sm := reBye.FindStringSubmatch(l); sm == nil || sm[1] != "sent" || sm[2] != how || sm[3] != "t3" || sm[4] != sessA {
			t.Errorf("bye: %q gives submatches %q", l, sm)
		}
	}
	// The bye connection's CONNECT name (byeConn, y3).
	if !strings.Contains(src, `"gomql5-ea-"+g_node+"-bye"`) || !strings.Contains(src, `"gomql5-ea-"+g_node,`) {
		t.Errorf("the EA source does not name its connections gomql5-ea-<node> and gomql5-ea-<node>-bye")
	}

	// log-v: the refusal; log-y, log-v: the OnInit line.
	const fBadNode = "GoBridge: InpNode '%s' is not a single subject token (letters, digits, '-', '_')"
	lit(fBadNode)
	if sm := reBadNode.FindStringSubmatch(render(fBadNode, "a b")); sm == nil || sm[1] != "a b" {
		t.Errorf("bad node: submatches %q", sm)
	}
	const fReservedNode = "GoBridge: InpNode '%s' is reserved (hello and bye are subject names)"
	lit(fReservedNode)
	if sm := reBadNode.FindStringSubmatch(render(fReservedNode, "hello")); sm == nil || sm[1] != "hello" {
		t.Errorf("reserved node: submatches %q", sm)
	}
	const fInit = "GoBridge %s: will connect to NATS at %s (ws port %u, tcp port %u)"
	lit(fInit)
	contains("init", render(fInit, "0.1.0", "172.30.0.2", "8080", "4222"), msgInit)

	// log-w: both WebSocket fallback lines mention it.
	const fUnavailable = "GoBridge: nats websocket unavailable (%s); falling back to nats://%s:%u"
	lit(fUnavailable)
	contains("ws unavailable", strings.ToLower(render(fUnavailable, "x", "h", "4222")), msgWebSocket)
	contains("ws fallback", strings.ToLower(render(fFallback, "x", "h", "4222")), msgWebSocket)

	// log-n: the node change.
	const fNodeChange = "GoBridge: node id changes from '%s' to '%s'; reconnecting"
	lit(fNodeChange)
	contains("node change", render(fNodeChange, "default", "1"), msgNodeChange)

	// log-v with -v-heartbeat-ms: the refusal names the value. The EA's
	// bounds themselves are pinned by TestEAHeartbeatRange.
	const fBeatLow = "GoBridge: InpHeartbeatMs %d is below 100"
	const fBeatHigh = "GoBridge: InpHeartbeatMs %d is above 600000"
	lit(fBeatLow)
	lit(fBeatHigh)
	if sm := reBadBeat.FindStringSubmatch(render(fBeatHigh, "600001")); sm == nil || sm[1] != "600001" {
		t.Errorf("heartbeat above: submatches %q", sm)
	}
	if sm := reBadBeat.FindStringSubmatch(render(fBeatLow, "-5")); sm == nil || sm[1] != "-5" {
		t.Errorf("heartbeat below: submatches %q", sm)
	}

	// log-all: every protocol complaint checklog treats as an EA bug is a
	// message the EA can print.
	alts := strings.Split(reParseBug.String(), "|")
	if len(alts) < 10 {
		t.Fatalf("reParseBug has %d alternatives", len(alts))
	}
	for _, a := range alts {
		if regexp.QuoteMeta(a) != a {
			t.Errorf("reParseBug alternative %q is not a literal; pin it here by hand", a)
			continue
		}
		if !strings.Contains(src, a) {
			t.Errorf("reParseBug alternative %q is not in the EA source", a)
		}
	}
}

// The InpHeartbeatMs range scenario v probes with -v-heartbeat-ms is the
// EA's: NatsInit refuses a value below eaHeartbeatMin or above eaHeartbeatMax.
func TestEAHeartbeatRange(t *testing.T) {
	src := eaSource(t)
	for _, c := range []struct {
		re   string
		want int
	}{
		{`if\(InpHeartbeatMs<(\d+)\)`, eaHeartbeatMin},
		{`if\(InpHeartbeatMs>(\d+)\)`, eaHeartbeatMax},
	} {
		sm := regexp.MustCompile(c.re).FindStringSubmatch(src)
		if sm == nil {
			t.Errorf("%s: not in the EA source", c.re)
			continue
		}
		if got, _ := strconv.Atoi(sm[1]); got != c.want {
			t.Errorf("%s: the EA refuses at %s, fakenats assumes %d", c.re, sm[0], c.want)
		}
	}
}

// The deadlines scenario a's trickling is budgeted against (main.go) are the
// EA's.
func TestEAConstants(t *testing.T) {
	src := eaSource(t)
	for _, c := range []struct {
		re   string
		want time.Duration
	}{
		{`#define\s+WS_HANDSHAKE_MS\s+(\d+)`, eaWSHandshake},
		{`#define\s+NATS_TIMEOUT_MS\s+(\d+)`, eaNATSStep},
		{`input\s+int\s+InpTimerMs\s*=\s*(\d+);`, eaTimer},
		{`#define\s+NATS_PING_MS\s+(\d+)`, eaPing},
		{`input\s+int\s+InpReconnectMs\s*=\s*(\d+);`, eaReconnect},
		{`input\s+int\s+InpHeartbeatMs\s*=\s*(\d+);`, eaHeartbeat},
	} {
		sm := regexp.MustCompile(c.re).FindStringSubmatch(src)
		if sm == nil {
			t.Errorf("%s: not in the EA source", c.re)
			continue
		}
		ms, _ := strconv.Atoi(sm[1])
		if got := time.Duration(ms) * time.Millisecond; got != c.want {
			t.Errorf("%s: the EA has %s, fakenats assumes %s", sm[0], got, c.want)
		}
	}
	// Scenario k counts the unanswered PINGs.
	if sm := regexp.MustCompile(`#define\s+NATS_MAX_PINGS_OUT\s+(\d+)`).FindStringSubmatch(src); sm == nil || sm[1] != strconv.Itoa(eaMaxPingsOut) {
		t.Errorf("NATS_MAX_PINGS_OUT: the EA has %q, fakenats assumes %d", sm, eaMaxPingsOut)
	}
}
