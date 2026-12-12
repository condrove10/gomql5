package natsfake

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Event kinds. NATS client operations use their protocol names; the others
// are WebSocket control frames and connection state.
const (
	KindConnect = "CONNECT"
	KindPing    = "PING"
	KindPong    = "PONG"
	KindSub     = "SUB"
	KindUnsub   = "UNSUB"
	KindPub     = "PUB"
	KindWSPing  = "WS_PING"
	KindWSPong  = "WS_PONG"
	KindWSClose = "WS_CLOSE"
	KindError   = "ERROR"  // the client broke the protocol; Err says how
	KindClosed  = "CLOSED" // the connection ended; Err says why (io.EOF = the client closed it)
)

var passRe = regexp.MustCompile(`"pass":"(?:[^"\\]|\\.)*"`)

// MaxControlLine is nats-server's default max_control_line.
const MaxControlLine = 4096

// Event is one thing the client did, in arrival order.
type Event struct {
	Kind    string
	At      time.Time
	Subject string // SUB, PUB
	Reply   string // PUB
	Sid     string // SUB, UNSUB
	Size    int    // PUB: the size declared in the PUB line
	Data    []byte // PUB payload, CONNECT JSON, WS control payload
	Code    int    // WS_CLOSE status code (0 = none)
	Err     string
}

func (e Event) String() string {
	switch e.Kind {
	case KindPub:
		return fmt.Sprintf("PUB %s %q %d %.120q", e.Subject, e.Reply, e.Size, e.Data)
	case KindSub:
		return fmt.Sprintf("SUB %s %s", e.Subject, e.Sid)
	case KindConnect:
		return "CONNECT " + passRe.ReplaceAllString(string(e.Data), `"pass":"[REDACTED]"`)
	case KindWSClose:
		return fmt.Sprintf("WS_CLOSE %d %q", e.Code, e.Data)
	case KindError, KindClosed:
		return e.Kind + " " + e.Err
	}
	return e.Kind
}

// Parser turns the client's byte stream into events. It accepts input in
// any split, the way a NATS server does.
type Parser struct {
	buf []byte
	// MaxPayload is the max_payload the server announced. A PUB above it is
	// reported (with its payload) and also flagged with Err, so a scenario
	// can tell an oversized publish from a protocol error.
	MaxPayload int
}

// Feed appends b and returns every complete operation. An error means the
// stream is not valid NATS client protocol; the parser should not be fed again.
func (p *Parser) Feed(b []byte, now time.Time) ([]Event, error) {
	p.buf = append(p.buf, b...)
	var out []Event
	for {
		eol := bytes.Index(p.buf, []byte("\r\n"))
		if eol < 0 {
			if len(p.buf) > MaxControlLine {
				return out, fmt.Errorf("control line longer than %d bytes", MaxControlLine)
			}
			return out, nil
		}
		if eol > MaxControlLine {
			return out, fmt.Errorf("control line longer than %d bytes", MaxControlLine)
		}
		line := string(p.buf[:eol])
		op, args, _ := strings.Cut(line, " ")
		fields := strings.Fields(args)
		ev := Event{At: now}
		consumed := eol + 2
		switch strings.ToUpper(op) {
		case "CONNECT":
			ev.Kind, ev.Data = KindConnect, []byte(strings.TrimSpace(args))
		case "PING":
			ev.Kind = KindPing
		case "PONG":
			ev.Kind = KindPong
		case "SUB":
			if len(fields) != 2 && len(fields) != 3 {
				return out, fmt.Errorf("bad SUB line %q", line)
			}
			ev.Kind, ev.Subject, ev.Sid = KindSub, fields[0], fields[len(fields)-1]
		case "UNSUB":
			if len(fields) != 1 && len(fields) != 2 {
				return out, fmt.Errorf("bad UNSUB line %q", line)
			}
			ev.Kind, ev.Sid = KindUnsub, fields[0]
		case "PUB":
			if len(fields) != 2 && len(fields) != 3 {
				return out, fmt.Errorf("bad PUB line %q", line)
			}
			n, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil || n < 0 {
				return out, fmt.Errorf("bad PUB size in %q", line)
			}
			if len(p.buf) < eol+2+n+2 {
				return out, nil // wait for the payload
			}
			if p.buf[eol+2+n] != '\r' || p.buf[eol+2+n+1] != '\n' {
				return out, fmt.Errorf("PUB payload of %d bytes not followed by CRLF (%q)", n, line)
			}
			ev.Kind, ev.Subject, ev.Size = KindPub, fields[0], n
			if len(fields) == 3 {
				ev.Reply = fields[1]
			}
			ev.Data = append([]byte(nil), p.buf[eol+2:eol+2+n]...)
			if p.MaxPayload > 0 && n > p.MaxPayload {
				ev.Err = fmt.Sprintf("PUB of %d bytes exceeds max_payload %d", n, p.MaxPayload)
			}
			consumed = eol + 2 + n + 2
		default:
			return out, fmt.Errorf("unknown operation %q", truncate(line, 80))
		}
		out = append(out, ev)
		p.buf = p.buf[consumed:]
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// Msg is the server-to-client MSG operation for one message; reply may be empty.
func Msg(subject, sid, reply string, payload []byte) []byte {
	b := fmt.Appendf(nil, "MSG %s %s ", subject, sid)
	if reply != "" {
		b = append(b, reply...)
		b = append(b, ' ')
	}
	b = fmt.Appendf(b, "%d\r\n", len(payload))
	b = append(b, payload...)
	return append(b, "\r\n"...)
}

// Info is an INFO line announcing max_payload and whether auth is required.
func Info(maxPayload int, authRequired bool) []byte {
	return fmt.Appendf(nil, "INFO {\"server_id\":\"T3FAKE\",\"version\":\"2.15.3\",\"proto\":1,\"headers\":true,\"auth_required\":%t,\"max_payload\":%d}\r\n",
		authRequired, maxPayload)
}

// InfoShort is a minimal INFO line (about 60 bytes), for trickling it byte by
// byte within the EA's 5 s INFO deadline.
func InfoShort(maxPayload int) []byte {
	return fmt.Appendf(nil, "INFO {\"server_id\":\"T3\",\"proto\":1,\"max_payload\":%d}\r\n", maxPayload)
}
