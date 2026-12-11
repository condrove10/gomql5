package natsbridge_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/condrove10/gomql5/mt5/natsbridge"
)

// UsersConf refuses what nats.conf cannot hold safely: no node, a node that
// is not one subject token (it would widen or break the permissions), and
// two nodes whose password variables coincide.
func TestUsersConfRefuses(t *testing.T) {
	for _, c := range []struct {
		nodes []string
		want  string
	}{
		{nil, "no nodes"},
		{[]string{"a.b"}, `"a.b" is not a single subject token`},
		{[]string{"*"}, `"*" is not a single subject token`},
		{[]string{">"}, `">" is not a single subject token`},
		{[]string{""}, `"" is not a single subject token`},
		{[]string{"a-b", "a_b"}, "share the password variable NATS_EA_PASS_a_b"},
		{[]string{"x", "x"}, "share the password variable NATS_EA_PASS_x"},
	} {
		if _, err := natsbridge.UsersConf(c.nodes); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("UsersConf(%q) err = %v, want %q", c.nodes, err, c.want)
		}
	}
	if got := natsbridge.ParseNodes(" default,424242  777001,\n"); !slices.Equal(got, []string{"default", "424242", "777001"}) {
		t.Errorf("ParseNodes = %q", got)
	}
	if v := natsbridge.EAPassVar("my-node_1"); v != "NATS_EA_PASS_my_node_1" {
		t.Errorf("EAPassVar = %s", v)
	}
}
