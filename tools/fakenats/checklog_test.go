package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

const (
	sessA = "0123456789abcdef0123456789abcdef"
	sessB = "fedcba9876543210fedcba9876543210"
)

var t0 = time.Date(2026, 12, 10, 21, 0, 0, 0, time.UTC)

// writeLog writes lines ("+<seconds> <message>") as the terminal does:
// UTF-16LE with BOM, CRLF, tab-separated, named after the day.
func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	var sb strings.Builder
	for _, l := range lines {
		off, msg, _ := strings.Cut(l, " ")
		d, err := time.ParseDuration(strings.TrimPrefix(off, "+") + "s")
		if err != nil {
			t.Fatal(err)
		}
		sb.WriteString("QK\t0\t" + t0.Add(d).Format("15:04:05.000") + "\tGoBridge (EURUSD,M1)\t" + msg + "\r\n")
	}
	u := utf16.Encode([]rune(sb.String()))
	b := []byte{0xFF, 0xFE}
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	p := filepath.Join(t.TempDir(), "20261210.log")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func connected(tr, sess string) string {
	return "GoBridge: connected to NATS 172.30.0.2 via " + tr + " as node 't3' (session " + sess + ", max_payload 1048576)"
}

const authFail = "GoBridge: NATS connect to 172.30.0.2 failed: server: 'Authorization Violation'"

func span(id string, from, to float64, sessions ...string) result {
	return result{ID: id, OK: true, Start: t0.Add(time.Duration(from * float64(time.Second))),
		End: t0.Add(time.Duration(to * float64(time.Second))), Sessions: sessions}
}

// at is a fact time, seconds after t0.
func at(sec float64) string {
	return t0.Add(time.Duration(sec * float64(time.Second))).Format(time.RFC3339Nano)
}

func withFacts(r result, kv ...string) result {
	r.Facts = map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		r.Facts[kv[i]] = kv[i+1]
	}
	return r
}

func disc(why string) string { return "GoBridge: disconnected from NATS (" + why + ")" }

func runCheck(t *testing.T, results []result, lines ...string) (int, string) {
	t.Helper()
	ls, err := readLog(writeLog(t, lines...), t0)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rc := checkLines(results, ls, checkCfg{reconnect: 2 * time.Second}, &out)
	return rc, out.String()
}

func TestCheckLog(t *testing.T) {
	h := span("h", 0, 10, sessA+" nats-ws")
	h.Facts = map[string]string{"max_payload": "320"}
	// c: connected at +1, last pong checked at +3 (c_done), teardown at +4;
	// the previous scenario's teardown at +0.2.
	c := withFacts(span("c", 0, 4, sessA+" nats-ws"), "c_done", at(3))
	cOK := []string{"+0.2 " + disc("ws: read failed: 5273"), "+1 " + connected("nats-ws", sessA), "+4.1 " + disc("ws: read failed: 5273")}
	// e: the three ends and their reconnections; the previous scenario's
	// teardown (+0.01) and e's final close (+9.5) pad the window.
	e := withFacts(span("e", 0, 9.4), "end_fin", at(2), "accept_fin", at(4), "end_1001", at(4.5), "accept_1001", at(6.5),
		"end_rst", at(7), "accept_rst", at(9))
	eLines := func(drop ...string) []string {
		all := map[string]string{
			"teardown": "+0.01 " + disc("ws: read failed: 5273"),
			"fin":      "+2.01 " + disc("ws: read failed: 5273"),
			"1001":     "+4.51 " + disc("ws: server closed the connection (1001 t3 going away)"),
			"rst":      "+7.01 " + disc("ws: read failed: 5273"),
			"final":    "+9.5 " + disc("ws: read failed: 5273"),
		}
		var out []string
		for _, k := range []string{"teardown", "fin", "1001", "rst", "final"} {
			if !slices.Contains(drop, k) {
				out = append(out, all[k])
			}
		}
		return out
	}
	cases := []struct {
		name    string
		results []result
		lines   []string
		wantRC  int
		want    string
	}{
		{"session logged", []result{span("g", 0, 5, sessA+" nats-ws")},
			[]string{"+1 " + connected("nats-ws", sessA)}, 0, "ok   log-g"},
		{"session missing", []result{span("g", 0, 5, sessA+" nats-ws", sessB+" nats-ws")},
			[]string{"+1 " + connected("nats-ws", sessA)}, 1, "FAIL log-g: sessions the server accepted but the EA did not log: fedcba98"},
		{"wrong transport", []result{span("g", 0, 5, sessA+" nats-tcp")},
			[]string{"+1 " + connected("nats-ws", sessA)}, 1, "FAIL log-g"},
		{"runtime error", []result{span("g", 0, 5)},
			[]string{"+1 array out of range in 'Nats.mqh' (312,21)"}, 1, "FAIL log-all"},
		{"parse complaint", []result{span("g", 0, 5)},
			[]string{"+1 GoBridge: disconnected from NATS (bad MSG line: MSG x)"}, 1, "FAIL log-all"},
		{"d backoff", []result{span("d", 0, 10)},
			[]string{"+1 " + authFail, "+3.01 " + authFail, "+5.02 " + authFail}, 0, "ok   log-d"},
		{"d tight loop", []result{span("d", 0, 10)},
			[]string{"+1 " + authFail, "+1.01 " + authFail, "+3.02 " + authFail}, 1, "tight loop"},
		{"d too few", []result{span("d", 0, 10)},
			[]string{"+1 " + authFail, "+3.01 " + authFail, "+11 " + authFail}, 1, "2 'Authorization Violation'"},
		{"f fallback", []result{span("f", 0, 5, sessB+" nats-tcp")},
			[]string{"+1 GoBridge: nats websocket handshake failed (ws handshake: unexpected status 'HTTP/1.1 400 Bad Request'); falling back to nats://172.30.0.2:4222",
				"+1.02 " + connected("nats-tcp", sessB)}, 0, "ok   log-f"},
		{"f no fallback line", []result{span("f", 0, 5, sessB+" nats-tcp")},
			[]string{"+1.02 " + connected("nats-tcp", sessB)}, 1, "FAIL log-f"},
		{"h refusal", []result{h},
			[]string{"+1 " + connected("nats-ws", sessA), "+2 GoBridge: response to request 7402 not sent: payload of 900 bytes exceeds the server's max_payload 320"}, 0, "ok   log-h"},
		{"h other max_payload", []result{h},
			[]string{"+1 " + connected("nats-ws", sessA), "+2 GoBridge: response to request 7402 not sent: payload of 900 bytes exceeds the server's max_payload 1048576"}, 1, "FAIL log-h"},
		{"a ok", []result{span("a", 0, 10)},
			[]string{"+1 GoBridge: nats websocket handshake failed (ws handshake: unexpected status 'HTTP/1.1 400 Bad Request'); falling back to nats://x:4222"}, 0, "ok   log-a"},
		{"a INFO timeout", []result{span("a", 0, 10)},
			[]string{"+6 GoBridge: NATS connect to x failed: no INFO from server"}, 1, "FAIL log-a: the EA timed out on trickled bytes"},
		{"a PONG timeout", []result{span("a", 0, 10)},
			[]string{"+6 GoBridge: NATS connect to x failed: no PONG after CONNECT"}, 1, "FAIL log-a"},
		{"a ws handshake timeout", []result{span("a", 0, 10)},
			[]string{"+6 GoBridge: nats websocket handshake failed (ws handshake: no response within timeout); falling back to nats://x:4222"}, 1, "FAIL log-a"},
		{"c ok", []result{c}, cOK, 0, "ok   log-c: 1 sessions logged with their transport; connection kept"},
		{"c stale", []result{c}, append(cOK, "+2 "+disc("stale connection (no PONG)")), 1, "FAIL log-c: the EA dropped the connection"},
		{"c dropped", []result{c}, append(cOK, "+2.9 "+disc("ws: read failed: 5273")), 1, "FAIL log-c: the EA dropped the connection"},
		{"c no c_done fact", []result{span("c", 0, 4, sessA+" nats-ws")}, cOK, 1, `FAIL log-c: results.json has no "c_done" fact`},
		{"e ok", []result{e}, eLines(), 0, "ok   log-e: 0 sessions logged with their transport; one disconnect logged per end"},
		{"e FIN disconnect missing", []result{e}, eLines("fin"), 1, "FAIL log-e: end fin: 0 disconnect lines"},
		{"e RST disconnect missing", []result{e}, eLines("rst"), 1, "FAIL log-e: end rst: 0 disconnect lines"},
		{"e no 1001", []result{e}, append(eLines("1001"), "+4.51 "+disc("ws: read failed: 5273")), 1,
			"FAIL log-e: end 1001: the disconnect does not report the server's close code"},
		{"e two disconnects for one end", []result{e}, append(eLines(), "+3 "+disc("peer closed")), 1, "FAIL log-e: end fin: 2 disconnect lines"},
		{"e no facts", []result{span("e", 0, 9.4)}, eLines(), 1, `FAIL log-e: results.json has no "end_fin" fact`},
		{"h outside the window", []result{h},
			[]string{"+1 " + connected("nats-ws", sessA), "+12 GoBridge: response to request 7402 not sent: payload of 900 bytes exceeds the server's max_payload 320"}, 1, "FAIL log-h"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rc, out := runCheck(t, c.results, c.lines...)
			if rc != c.wantRC || !strings.Contains(out, c.want) {
				t.Fatalf("rc %d (want %d), output:\n%s\nwant it to contain %q", rc, c.wantRC, out, c.want)
			}
		})
	}
}
