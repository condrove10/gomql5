package natsbridge_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/condrove10/gomql5/mt5/natsbridge"
)

// UsersConf refuses what nats.conf cannot hold safely: no node, a node that
// is not one subject token (it would widen or break the permissions), a
// reserved node (its rpc subject is another node's hello or bye subject;
// TestUsersConfNodesDisjoint), and two nodes whose password variables
// coincide.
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
		{[]string{"hello"}, `node "hello" is reserved`},
		{[]string{"rpc", "bye"}, `node "bye" is reserved`},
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

// No EA user of a generated users.conf may publish on a subject another EA
// user subscribes to: with node ids hello and rpc both allowed, ea-rpc's
// hello subject gomql5.hello.rpc is node hello's rpc subject, and a request
// published there with a reply subject ea-rpc reads runs on node hello's EA
// (allow_responses lets it answer). The candidates are node ids that are
// tokens of the subjects themselves, plus ordinary ones; those UsersConf
// accepts are loaded by nats-server and checked pairwise with its own
// SubjectsCollide.
func TestUsersConfNodesDisjoint(t *testing.T) {
	var nodes []string
	for _, n := range []string{"hello", "bye", "rpc", "evt", "discover", "gomql5", "_INBOX", "default", "424242", "a-b"} {
		if _, err := natsbridge.UsersConf([]string{n}); err == nil {
			nodes = append(nodes, n)
		}
	}
	if !slices.Contains(nodes, "rpc") || !slices.Contains(nodes, "evt") || len(nodes) < 8 {
		t.Fatalf("UsersConf accepts only %q of the candidates", nodes)
	}
	opts := testConf(t, nodes...)
	perms := map[string]*server.Permissions{}
	for _, u := range opts.Users {
		if u.Username != natsbridge.GoUser {
			perms[u.Username] = u.Permissions
		}
	}
	if len(perms) != len(nodes) {
		t.Fatalf("%d EA users in users.conf, want %d", len(perms), len(nodes))
	}
	for a, pa := range perms {
		for b, pb := range perms {
			if a == b {
				continue
			}
			for _, pub := range pa.Publish.Allow {
				for _, sub := range pb.Subscribe.Allow {
					if server.SubjectsCollide(pub, sub) {
						t.Errorf("%s may publish %s, which %s receives (subscribe %s)", a, pub, b, sub)
					}
				}
			}
		}
	}
}
