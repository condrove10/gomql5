package natsbridge_test

// Source parity: the InpHeartbeatMs range GoBridge.mq5 refuses at NatsInit
// must be the range Go takes as a usable heartbeat_ms
// (natsbridge.MinHeartbeatMs..MaxHeartbeatMs). A value the EA accepts above
// MaxHeartbeatMs makes Go fall back to the 6 s default timeout, and the node
// flaps; a value the EA refuses that Go would take is a needless refusal.

import (
	"os"
	"regexp"
	"strconv"
	"testing"

	"github.com/condrove10/gomql5/mt5/natsbridge"
)

func TestEAHeartbeatBoundsMatchGo(t *testing.T) {
	src, err := os.ReadFile("../../mql5/Experts/GoBridge/GoBridge.mq5")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		re   *regexp.Regexp
		want int
	}{
		{"lower bound (refused below)", regexp.MustCompile(`if\(InpHeartbeatMs<(\d+)\)`), natsbridge.MinHeartbeatMs},
		{"upper bound (refused above)", regexp.MustCompile(`if\(InpHeartbeatMs>(\d+)\)`), natsbridge.MaxHeartbeatMs},
	} {
		sm := c.re.FindSubmatch(src)
		if sm == nil {
			t.Errorf("%s: GoBridge.mq5 NatsInit has no %s", c.name, c.re)
			continue
		}
		got, _ := strconv.Atoi(string(sm[1]))
		if got != c.want {
			t.Errorf("%s: GoBridge.mq5 refuses at %s, Go's range is natsbridge %d", c.name, sm[0], c.want)
		}
	}
}
