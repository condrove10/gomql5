package mt5test

import (
	"regexp"
	"strconv"
	"testing"

	"github.com/condrove10/gomql5/protocol"
)

// FakeEA's direct-mode answer to a response over MAX_FRAME matches
// GoBridge.mq5 HandleMessage: E_FAIL with DirectTooLarge, instead of nothing.
func TestFakeEAMatchesMQL5Source(t *testing.T) {
	ea := readSrc(t, "../../mql5/Experts/GoBridge/GoBridge.mq5")
	one := func(what, src, re string) []string {
		t.Helper()
		ms := regexp.MustCompile(re).FindAllStringSubmatch(src, -1)
		if len(ms) != 1 {
			t.Fatalf("%s: %d matches for %s, want 1", what, len(ms), re)
		}
		return ms[0]
	}
	hm := one("HandleMessage", ea, `(?s)\nvoid HandleMessage\(const string msg\)\s*\{(.*?)\n  \}`)[1]
	// The response goes through SendFrameN, and only a refusal for its size
	// (n over MAX_FRAME) is answered: a lost connection gets nothing.
	one("HandleMessage guard", hm, `if\(SendFrameN\(Respond\(msg,id\),n\) \|\| n<=MAX_FRAME\)\s*return;`)
	if f := one("HandleMessage error", hm, `\bSendFrame\(ErrorJson\(id,E_FAIL,StringFormat\("([^"]*)",n\)\)\);`)[1]; f != DirectTooLarge {
		t.Errorf("EA oversize message format %q, FakeEA DirectTooLarge %q", f, DirectTooLarge)
	}
	sf := one("SendFrameN", ea, `(?s)\nbool SendFrameN\(const string json,int &n\)\s*\{(.*?)\n  \}`)[1]
	// The whole refusal block: it keeps n (HandleMessage answers with it)
	// and the connection (the error reply goes out on it).
	one("SendFrameN refusal", sf, `if\(n<=0 \|\| n>MAX_FRAME\)\s*\{\s*PrintFormat\("GoBridge: refusing to send frame of %d bytes",n\);\s*return false;\s*\}`)
	if v := one("MAX_FRAME", ea, `#define MAX_FRAME\s+(\d+)`)[1]; v != strconv.Itoa(protocol.DefaultMaxFrame) {
		t.Errorf("EA MAX_FRAME %s, FakeEA default protocol.DefaultMaxFrame %d", v, protocol.DefaultMaxFrame)
	}
	if v := one("E_FAIL", ea, `#define E_FAIL\s+(-?\d+)`)[1]; v != strconv.Itoa(protocol.ErrCodeFail) {
		t.Errorf("EA E_FAIL %s, protocol.ErrCodeFail %d", v, protocol.ErrCodeFail)
	}
}
