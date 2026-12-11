package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// logLine is one line of the terminal's MQL5/Logs/YYYYMMDD.log (the Experts
// tab): "<code>\t<level>\t<HH:MM:SS.mmm>\t<source>\t<message>". The terminal
// writes it in the container's local time, which is UTC.
type logLine struct {
	At     time.Time
	Source string
	Msg    string
}

func (l logLine) String() string { return l.At.Format("15:04:05.000") + " " + l.Msg }

// readLog decodes one Experts log (UTF-16LE with BOM, or UTF-8). The date
// comes from the file name (YYYYMMDD.log), else from def.
func readLog(path string, def time.Time) ([]logLine, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		u := make([]uint16, 0, len(raw)/2)
		for i := 2; i+1 < len(raw); i += 2 {
			u = append(u, uint16(raw[i])|uint16(raw[i+1])<<8)
		}
		text = string(utf16.Decode(u))
	}
	text = strings.TrimPrefix(text, "\uFEFF")
	day := time.Date(def.Year(), def.Month(), def.Day(), 0, 0, 0, 0, time.UTC)
	if d, err := time.Parse("20060102", strings.TrimSuffix(filepath.Base(path), ".log")); err == nil {
		day = d
	}
	var out []logLine
	for _, ln := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		f := strings.Split(ln, "\t")
		if len(f) < 5 {
			continue
		}
		tod, err := time.Parse("15:04:05.000", f[2])
		if err != nil {
			continue
		}
		at := day.Add(time.Duration(tod.Hour())*time.Hour + time.Duration(tod.Minute())*time.Minute +
			time.Duration(tod.Second())*time.Second + time.Duration(tod.Nanosecond()))
		out = append(out, logLine{At: at, Source: f[3], Msg: strings.Join(f[4:], "\t")})
	}
	return out, nil
}

var (
	// MQL5 runtime errors stop the EA; the terminal logs them in the same tab.
	reRuntime = regexp.MustCompile(`(?i)array out of range|zero divide|invalid pointer|stack overflow|critical runtime error|not enough memory|incorrect casting`)
	// Lines the EA prints when it decided the server broke the protocol. The
	// fake server never does, so each one is an EA parsing bug.
	reParseBug  = regexp.MustCompile(`protocol line too long|bad MSG|MSG payload not followed|unexpected protocol line|ws: reserved bits|ws: continuation frame without|ws: new message inside|ws: unknown|ws: bad control frame|Sec-WebSocket-Accept mismatch`)
	reConnected = regexp.MustCompile(`GoBridge: connected to NATS \S+ via (nats-ws|nats-tcp) as node '([^']*)' \(session ([0-9a-f]{32}), max_payload (\d+)\)`)
	reAuthFail  = regexp.MustCompile(`GoBridge: NATS connect to \S+ failed: server: 'Authorization Violation'`)
	reFallback  = regexp.MustCompile(`GoBridge: nats websocket handshake failed \(ws handshake: unexpected status 'HTTP/1\.1 400 Bad Request'\); falling back to nats://`)
	reTooLarge  = regexp.MustCompile(`GoBridge: response to request (\d+) not sent: payload of (\d+) bytes exceeds the server's max_payload (\d+)`)
	reEvtDrop   = regexp.MustCompile(`GoBridge: tick event not sent: payload of (\d+) bytes exceeds the server's max_payload (\d+)`)
	reBye       = regexp.MustCompile(`GoBridge: bye (sent|not confirmed)( on a new connection)? \(node '([^']*)', session ([0-9a-f]{32})\)`)
	reBadNode   = regexp.MustCompile(`GoBridge: InpNode '(.*)' is (?:not a single subject token|reserved)`)
	reBadBeat   = regexp.MustCompile(`GoBridge: InpHeartbeatMs (-?\d+) is (?:below 100|above 600000)`)
)

// Substrings of EA lines; TestEAStrings pins each to mql5/.
const (
	msgDisconnected = "GoBridge: disconnected from NATS ("
	msgStale        = "stale connection (no PONG)"
	msgClose1001    = "server closed the connection (1001 t3 going away)"
	msgInit         = ": will connect to NATS at "
	msgWebSocket    = "websocket"
	msgNodeChange   = "GoBridge: node id changes from"
)

// byeLine finds the bye line for session.
func byeLine(in []logLine, session string) (logLine, []string, bool) {
	for _, l := range in {
		if sm := reBye.FindStringSubmatch(l.Msg); sm != nil && sm[4] == session {
			return l, sm, true
		}
	}
	return logLine{}, nil, false
}

// within returns the lines in [from, to].
func within(in []logLine, from, to time.Time) []logLine {
	var out []logLine
	for _, l := range in {
		if !l.At.Before(from) && !l.At.After(to) {
			out = append(out, l)
		}
	}
	return out
}

// factTime reads a time fact written by the scenario (runner.factTime).
func factTime(res result, k string) (time.Time, error) {
	v, ok := res.Facts[k]
	if !ok {
		return time.Time{}, fmt.Errorf("results.json has no %q fact for %s (written by an older fakenats run?)", k, res.ID)
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("fact %s=%q: %v", k, v, err)
	}
	return t, nil
}

// logCheck checks the EA's own account of one scenario.
type logCheck func(res result, in []logLine, cfg checkCfg) (string, error)

type checkCfg struct {
	reconnect time.Duration
}

var logChecks = map[string]logCheck{
	"a": func(res result, in []logLine, _ checkCfg) (string, error) {
		for _, bad := range []string{"no INFO from server", "no PONG after CONNECT", "no response within timeout"} {
			if l, ok := find(in, bad); ok {
				return "", fmt.Errorf("the EA timed out on trickled bytes: %s", l)
			}
		}
		return "no handshake timeout while bytes were trickled", nil
	},
	// c: the connection must survive the three server PINGs and the
	// WebSocket ping: no disconnect (stale or any other) logged between the
	// connection of c's session and the moment the server checked the last
	// pong (fact c_done). The connection before c and c's own teardown fall
	// outside that span.
	"c": func(res result, in []logLine, _ checkCfg) (string, error) {
		done, err := factTime(res, "c_done")
		if err != nil {
			return "", err
		}
		if len(res.Sessions) == 0 {
			return "", fmt.Errorf("results.json lists no session for c")
		}
		sess, _, _ := strings.Cut(res.Sessions[0], " ")
		var from time.Time
		for _, l := range in {
			if sm := reConnected.FindStringSubmatch(l.Msg); sm != nil && sm[3] == sess {
				from = l.At
				break
			}
		}
		if from.IsZero() {
			return "", fmt.Errorf("no 'connected to NATS' line for session %s in the c window", sess)
		}
		for _, l := range in {
			if l.At.Before(from) || l.At.After(done) {
				continue
			}
			if strings.Contains(l.Msg, msgDisconnected) || strings.Contains(l.Msg, msgStale) {
				return "", fmt.Errorf("the EA dropped the connection while the server pinged it: %s", l)
			}
		}
		return fmt.Sprintf("connection kept from %s to %s (no disconnect)", from.Format("15:04:05.000"), done.Format("15:04:05.000")), nil
	},
	"d": func(res result, in []logLine, cfg checkCfg) (string, error) {
		var at []time.Time
		for _, l := range in {
			if reAuthFail.MatchString(l.Msg) {
				at = append(at, l.At)
			}
		}
		if len(at) < 3 {
			return "", fmt.Errorf("%d 'Authorization Violation' connect failures logged, want 3", len(at))
		}
		min := time.Duration(float64(cfg.reconnect) * 0.75)
		var gaps []string
		for i := 1; i < len(at); i++ {
			g := at[i].Sub(at[i-1])
			gaps = append(gaps, g.String())
			if g < min {
				return "", fmt.Errorf("logged failures %s apart (want >= %s): tight loop", g, min)
			}
		}
		return fmt.Sprintf("%d auth failures logged, %s apart", len(at), strings.Join(gaps, ", ")), nil
	},
	// e: each of the four ends (facts end_<x>, then accept_<x> for the
	// reconnection) must be logged as exactly one disconnect in
	// [end - 500ms, accept]; the two 1001 ones with the server's code and
	// reason.
	// The previous scenario's teardown and e's own final close fall outside
	// those slots.
	"e": func(res result, in []logLine, _ checkCfg) (string, error) {
		var notes []string
		for _, end := range []string{"fin", "1001", "rst", "1001fin"} {
			from, err := factTime(res, "end_"+end)
			if err != nil {
				return "", err
			}
			to, err := factTime(res, "accept_"+end)
			if err != nil {
				return "", err
			}
			var got []logLine
			for _, l := range in {
				if !l.At.Before(from.Add(-500*time.Millisecond)) && !l.At.After(to) && strings.Contains(l.Msg, msgDisconnected) {
					got = append(got, l)
				}
			}
			if len(got) != 1 {
				return "", fmt.Errorf("end %s: %d disconnect lines between %s and the reconnection at %s, want 1 %v",
					end, len(got), from.Format("15:04:05.000"), to.Format("15:04:05.000"), got)
			}
			if strings.HasPrefix(end, "1001") && !strings.Contains(got[0].Msg, msgClose1001) {
				return "", fmt.Errorf("end %s: the disconnect does not report the server's close code and reason: %s", end, got[0])
			}
			notes = append(notes, end+" at "+got[0].At.Format("15:04:05.000"))
		}
		return "one disconnect logged per end (" + strings.Join(notes, ", ") + "), close code 1001 reported", nil
	},
	"f": func(res result, in []logLine, _ checkCfg) (string, error) {
		for i, l := range in {
			if !reFallback.MatchString(l.Msg) {
				continue
			}
			for _, m := range in[i+1:] {
				if sm := reConnected.FindStringSubmatch(m.Msg); sm != nil {
					if sm[1] != "nats-tcp" {
						return "", fmt.Errorf("after the fallback line the EA connected via %s: %s", sm[1], m)
					}
					return fmt.Sprintf("fallback logged, then connected via nats-tcp %s later", m.At.Sub(l.At)), nil
				}
			}
			return "", fmt.Errorf("fallback logged but no connection after it")
		}
		return "", fmt.Errorf("no 'websocket handshake failed (... 400 Bad Request); falling back' line")
	},
	"h": func(res result, in []logLine, _ checkCfg) (string, error) {
		want := res.Facts["max_payload"]
		for _, l := range in {
			if sm := reTooLarge.FindStringSubmatch(l.Msg); sm != nil && sm[1] == "7402" {
				if sm[3] != want {
					return "", fmt.Errorf("logged max_payload %s, the server announced %s: %s", sm[3], want, l)
				}
				n, _ := strconv.Atoi(sm[2])
				m, _ := strconv.Atoi(sm[3])
				if n <= m {
					return "", fmt.Errorf("refused a %d-byte payload under max_payload %d", n, m)
				}
				return fmt.Sprintf("refusal logged: %d bytes > max_payload %d", n, m), nil
			}
		}
		return "", fmt.Errorf("no 'response to request 7402 not sent: ... exceeds the server's max_payload %s' line", want)
	},
}

func init() {
	// j: the dropped event is logged with the announced max_payload, and the
	// connection stays up: no disconnect between lowering max_payload (j_tiny)
	// and the last check on the connection (j_done); j's teardown follows.
	logChecks["j"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		want, size := res.Facts["evt_max_payload"], res.Facts["evt_bytes"]
		from, err := factTime(res, "j_tiny")
		if err != nil {
			return "", err
		}
		to, err := factTime(res, "j_done")
		if err != nil {
			return "", err
		}
		var drop logLine
		for _, l := range in {
			if sm := reEvtDrop.FindStringSubmatch(l.Msg); sm != nil {
				if sm[2] != want {
					return "", fmt.Errorf("logged max_payload %s, the server announced %s: %s", sm[2], want, l)
				}
				if sm[1] != size {
					return "", fmt.Errorf("logged an event of %s bytes, the server measured %s: %s", sm[1], size, l)
				}
				drop = l
				break
			}
		}
		if drop.At.IsZero() {
			return "", fmt.Errorf("no 'tick event not sent: payload of %s bytes exceeds the server's max_payload %s' line", size, want)
		}
		if l, ok := find(within(in, from, to), msgDisconnected); ok {
			return "", fmt.Errorf("the connection did not stay up: %s", l)
		}
		return fmt.Sprintf("drop logged at %s (%s bytes > %s), no disconnect", drop.At.Format("15:04:05.000"), size, want), nil
	}
	// k: the drop is logged as a stale connection, between the moment the
	// server went silent and the moment it saw the connection close.
	logChecks["k"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		from, err := factTime(res, "k_silent")
		if err != nil {
			return "", err
		}
		to, err := factTime(res, "k_closed")
		if err != nil {
			return "", err
		}
		var got []logLine
		for _, l := range within(in, from, to.Add(500*time.Millisecond)) {
			if strings.Contains(l.Msg, msgDisconnected) {
				got = append(got, l)
			}
		}
		if len(got) != 1 || !strings.Contains(got[0].Msg, msgStale) {
			return "", fmt.Errorf("want one 'disconnected from NATS (stale connection (no PONG))' line between %s and %s, got %v",
				from.Format("15:04:05.000"), to.Format("15:04:05.000"), got)
		}
		return fmt.Sprintf("stale drop logged at %s, %s after the server went silent", got[0].At.Format("15:04:05.000"), got[0].At.Sub(from).Round(time.Second)), nil
	}
	// y: y1's bye logged as sent on its connection, y2's as sent on a new
	// connection; between y3's trigger and its end the EA was re-initialised
	// (an OnInit line) and logged no bye at all.
	logChecks["y"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		for _, c := range []struct{ fact, how string }{{"y1_session", ""}, {"y2_session", " on a new connection"}} {
			sess := res.Facts[c.fact]
			if sess == "" {
				return "", fmt.Errorf("results.json has no %q fact", c.fact)
			}
			l, sm, ok := byeLine(in, sess)
			if !ok {
				return "", fmt.Errorf("no bye line for %s %s", c.fact, sess)
			}
			if sm[1] != "sent" || sm[2] != c.how {
				return "", fmt.Errorf("%s: want 'bye sent%s', got: %s", c.fact, c.how, l)
			}
		}
		from, err := factTime(res, "y3_trigger")
		if err != nil {
			return "", err
		}
		to, err := factTime(res, "y3_end")
		if err != nil {
			return "", err
		}
		inits := 0
		for _, l := range within(in, from, to) {
			if reBye.MatchString(l.Msg) {
				return "", fmt.Errorf("y3: a bye line although no session was announced: %s", l)
			}
			if strings.Contains(l.Msg, msgInit) {
				inits++
			}
		}
		if inits == 0 {
			return "", fmt.Errorf("y3: no OnInit line between %s and %s: the EA was not re-initialised, so the guard was not exercised",
				from.Format("15:04:05.000"), to.Format("15:04:05.000"))
		}
		return "y1 bye sent, y2 bye sent on a new connection, y3 re-initialised without a bye", nil
	}
	// z: the shutdown bye is logged as sent, on the path the server saw.
	logChecks["z"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		sess := res.Facts["z_session"]
		l, sm, ok := byeLine(in, sess)
		if !ok {
			return "", fmt.Errorf("no bye line for session %s", sess)
		}
		how, path := "", res.Facts["z_path"]
		switch path {
		case "":
			return "", fmt.Errorf("the server saw no bye; the EA logged: %s", l)
		case "new":
			how = " on a new connection"
		}
		if sm[1] != "sent" || sm[2] != how {
			return "", fmt.Errorf("want 'bye sent%s' (the server saw it on the %s connection), got: %s", how, path, l)
		}
		return "shutdown bye logged: " + l.Msg, nil
	}
	// w: no WebSocket attempt or fallback logged; every connection nats-tcp.
	logChecks["w"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		n := 0
		for _, l := range in {
			if strings.Contains(strings.ToLower(l.Msg), msgWebSocket) {
				return "", fmt.Errorf("a WebSocket attempt logged with InpNatsWsPort=0: %s", l)
			}
			if sm := reConnected.FindStringSubmatch(l.Msg); sm != nil {
				if sm[1] != "nats-tcp" {
					return "", fmt.Errorf("connected via %s with InpNatsWsPort=0: %s", sm[1], l)
				}
				n++
			}
		}
		return fmt.Sprintf("%d connections via nats-tcp, no WebSocket line", n), nil
	}
	// n: connected as node 'default', no node change.
	logChecks["n"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		n := 0
		for _, l := range in {
			if strings.Contains(l.Msg, msgNodeChange) {
				return "", fmt.Errorf("node changed: %s", l)
			}
			if sm := reConnected.FindStringSubmatch(l.Msg); sm != nil {
				if sm[2] != "default" {
					return "", fmt.Errorf("connected as node %q, want 'default': %s", sm[2], l)
				}
				n++
			}
		}
		if n == 0 {
			return "", fmt.Errorf("no 'connected to NATS' line")
		}
		return fmt.Sprintf("%d connections as node 'default', no node change", n), nil
	}
	// v: the refusal names the value; the EA never started connecting. The
	// refused input is InpNode, or InpHeartbeatMs when the run gave
	// -v-heartbeat-ms.
	logChecks["v"] = func(res result, in []logLine, _ checkCfg) (string, error) {
		var what, value, want string
		var re *regexp.Regexp
		if beat, ok := res.Facts["heartbeat_ms"]; ok {
			what, value, re = "InpHeartbeatMs "+beat, beat, reBadBeat
			want = fmt.Sprintf(`no "InpHeartbeatMs %s is below 100" or "... is above 600000" line`, beat)
		} else {
			value = res.Facts["node"]
			what, re = fmt.Sprintf("InpNode %q", value), reBadNode
			want = fmt.Sprintf(`no "InpNode '%s' is not a single subject token" or "... is reserved" line`, value)
		}
		var refused logLine
		for _, l := range in {
			if sm := re.FindStringSubmatch(l.Msg); sm != nil && sm[1] == value {
				refused = l
			}
			if strings.Contains(l.Msg, msgInit) || reConnected.MatchString(l.Msg) {
				return "", fmt.Errorf("%s was accepted: %s", what, l)
			}
		}
		if refused.At.IsZero() {
			return "", fmt.Errorf("%s (did the EA start?)", want)
		}
		return "refusal logged: " + refused.Msg, nil
	}
}

func find(in []logLine, sub string) (logLine, bool) {
	for _, l := range in {
		if strings.Contains(l.Msg, sub) {
			return l, true
		}
	}
	return logLine{}, false
}

// checklog compares the EA's Experts log with results.json: every session the
// fake server accepted must be logged as a connection with the same transport,
// the log must hold no runtime error and no EA-side protocol complaint, and
// some scenarios leave specific lines (fallback reason, auth failures and
// their spacing, the max_payload refusal).
func checklog(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("checklog", flag.ContinueOnError)
	resultsPath := fs.String("results", "", "results.json written by fakenats run")
	reconnect := fs.Duration("reconnect", 2*time.Second, "the EA's InpReconnectMs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *resultsPath == "" || fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: fakenats checklog -results results.json LOG...")
		return 2
	}
	raw, err := os.ReadFile(*resultsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakenats:", err)
		return 2
	}
	var results []result
	if err := json.Unmarshal(raw, &results); err != nil {
		fmt.Fprintln(os.Stderr, "fakenats: results:", err)
		return 2
	}
	if len(results) == 0 {
		fmt.Fprintln(stdout, "FAIL log: results.json lists no scenario")
		return 1
	}
	var lines []logLine
	for _, p := range fs.Args() {
		ls, err := readLog(p, results[0].Start)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fakenats:", err)
			return 2
		}
		lines = append(lines, ls...)
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].At.Before(lines[j].At) })
	return checkLines(results, lines, checkCfg{reconnect: *reconnect}, stdout)
}

func checkLines(results []result, lines []logLine, cfg checkCfg, stdout io.Writer) int {
	fails := 0
	report := func(id string, note string, err error) {
		if err != nil {
			fails++
			fmt.Fprintf(stdout, "FAIL log-%s: %v\n", id, err)
			return
		}
		fmt.Fprintf(stdout, "ok   log-%s: %s\n", id, note)
	}
	var ea []logLine
	for _, l := range lines {
		if strings.HasPrefix(l.Source, "GoBridge") {
			ea = append(ea, l)
		}
	}
	if len(ea) == 0 {
		report("all", "", fmt.Errorf("no GoBridge line in %d log lines", len(lines)))
		return 1
	}
	first, last := results[0].Start, results[len(results)-1].End
	var bad []string
	for _, l := range ea {
		if l.At.Before(first.Add(-time.Second)) || l.At.After(last.Add(5*time.Second)) {
			continue
		}
		if reRuntime.MatchString(l.Msg) || reParseBug.MatchString(l.Msg) {
			bad = append(bad, l.String())
		}
	}
	if len(bad) > 0 {
		report("all", "", fmt.Errorf("%d EA error line(s), first: %s", len(bad), bad[0]))
	} else {
		report("all", fmt.Sprintf("%d GoBridge lines, no runtime error, no protocol complaint", len(ea)), nil)
	}
	// Connections the EA logged, by session.
	logged := map[string]string{}
	for _, l := range ea {
		if sm := reConnected.FindStringSubmatch(l.Msg); sm != nil {
			logged[sm[3]] = sm[1]
		}
	}
	for _, res := range results {
		var in []logLine
		for _, l := range ea {
			// The terminal's clock has millisecond resolution; allow for the
			// EA logging just before the server records the event.
			if !l.At.Before(res.Start.Add(-500*time.Millisecond)) && !l.At.After(res.End.Add(500*time.Millisecond)) {
				in = append(in, l)
			}
		}
		var missing []string
		for _, st := range res.Sessions {
			sess, tr, _ := strings.Cut(st, " ")
			if got, ok := logged[sess]; !ok || got != tr {
				missing = append(missing, fmt.Sprintf("%s via %s (logged: %q)", sess[:8], tr, got))
			}
		}
		var err error
		note := fmt.Sprintf("%d sessions logged with their transport", len(res.Sessions))
		if len(missing) > 0 {
			err = fmt.Errorf("sessions the server accepted but the EA did not log: %s", strings.Join(missing, ", "))
		} else if chk := logChecks[res.ID]; chk != nil {
			var extra string
			extra, err = chk(res, in, cfg)
			note += "; " + extra
		}
		report(res.ID, note, err)
	}
	if fails > 0 {
		fmt.Fprintf(stdout, "fakenats: %d log check(s) FAILED\n", fails)
		return 1
	}
	fmt.Fprintln(stdout, "fakenats: EA log consistent with the server's view")
	return 0
}
