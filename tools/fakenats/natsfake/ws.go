package natsfake

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strings"
)

// WebSocket opcodes (RFC 6455 section 5.2).
const (
	OpCont   byte = 0x0
	OpText   byte = 0x1
	OpBinary byte = 0x2
	OpClose  byte = 0x8
	OpPing   byte = 0x9
	OpPong   byte = 0xA
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// AcceptKey is the Sec-WebSocket-Accept value for a Sec-WebSocket-Key
// (RFC 6455 section 4.2.2).
func AcceptKey(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// Frame encodes one server-to-client frame. Servers never mask.
func Frame(fin bool, op byte, payload []byte) []byte {
	b0 := op & 0x0F
	if fin {
		b0 |= 0x80
	}
	n := len(payload)
	var hdr []byte
	switch {
	case n <= 125:
		hdr = []byte{b0, byte(n)}
	case n <= 0xFFFF:
		hdr = []byte{b0, 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0], hdr[1] = b0, 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	return append(hdr, payload...)
}

// CloseFrame is a close frame with a status code and a reason.
func CloseFrame(code int, reason string) []byte {
	p := []byte{byte(code >> 8), byte(code)}
	return Frame(true, OpClose, append(p, reason...))
}

// WSFrame is a decoded client frame.
type WSFrame struct {
	Fin     bool
	Op      byte
	RSV     byte // the three reserved bits, shifted down
	Masked  bool
	Payload []byte // unmasked
}

// ReadFrame reads one frame. Client frames must be masked; the caller checks
// Masked. max bounds the payload length.
func ReadFrame(r io.Reader, max int) (WSFrame, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return WSFrame{}, err
	}
	f := WSFrame{Fin: h[0]&0x80 != 0, RSV: (h[0] >> 4) & 0x7, Op: h[0] & 0x0F, Masked: h[1]&0x80 != 0}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(r, e[:]); err != nil {
			return f, err
		}
		n = uint64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(r, e[:]); err != nil {
			return f, err
		}
		n = binary.BigEndian.Uint64(e[:])
	}
	if n > uint64(max) {
		return f, fmt.Errorf("ws: frame of %d bytes exceeds %d", n, max)
	}
	var mask [4]byte
	if f.Masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return f, err
		}
	}
	f.Payload = make([]byte, n)
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		return f, err
	}
	if f.Masked {
		for i := range f.Payload {
			f.Payload[i] ^= mask[i&3]
		}
	}
	return f, nil
}

// Upgrade is a parsed client opening handshake.
type Upgrade struct {
	Method, Path string
	Header       textproto.MIMEHeader
	Key          string
}

// ReadUpgrade reads an HTTP/1.1 request head and checks it is a valid
// RFC 6455 opening handshake (section 4.2.1). The request is returned even
// when it is invalid, together with the error.
func ReadUpgrade(br *bufio.Reader) (Upgrade, error) {
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		return Upgrade{}, err
	}
	parts := strings.Fields(line)
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "HTTP/1.1") {
		return Upgrade{}, fmt.Errorf("ws: bad request line %q", line)
	}
	u := Upgrade{Method: parts[0], Path: parts[1]}
	if u.Header, err = tp.ReadMIMEHeader(); err != nil {
		return u, err
	}
	u.Key = u.Header.Get("Sec-Websocket-Key")
	var problems []string
	if u.Method != "GET" {
		problems = append(problems, "method "+u.Method)
	}
	if !strings.EqualFold(u.Header.Get("Upgrade"), "websocket") {
		problems = append(problems, "Upgrade header "+u.Header.Get("Upgrade"))
	}
	if !strings.Contains(strings.ToLower(u.Header.Get("Connection")), "upgrade") {
		problems = append(problems, "Connection header "+u.Header.Get("Connection"))
	}
	if u.Header.Get("Sec-Websocket-Version") != "13" {
		problems = append(problems, "version "+u.Header.Get("Sec-Websocket-Version"))
	}
	if k, err := base64.StdEncoding.DecodeString(u.Key); err != nil || len(k) != 16 {
		problems = append(problems, "key "+u.Key)
	}
	if u.Header.Get("Host") == "" {
		problems = append(problems, "no Host header")
	}
	if ext := u.Header.Get("Sec-Websocket-Extensions"); ext != "" {
		problems = append(problems, "extensions offered: "+ext)
	}
	if len(problems) > 0 {
		return u, errors.New("ws: bad opening handshake: " + strings.Join(problems, ", "))
	}
	return u, nil
}

// SwitchingProtocols is the 101 response head for a key.
func SwitchingProtocols(key string) []byte {
	return []byte("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + AcceptKey(key) + "\r\n\r\n")
}

// BadRequest is the response that refuses an upgrade.
var BadRequest = []byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
