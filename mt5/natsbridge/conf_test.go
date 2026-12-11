package natsbridge_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/condrove10/gomql5/mt5/natsbridge"
)

// Test configs: docker/nats/nats.conf as shipped, with a users.conf written
// by natsbridge.UsersConf (what tools/natsusers writes) for the nodes a test
// logs in as. docker/nats/users.conf itself (node "default") is checked
// against UsersConf by TestNATSConfMatchesContract.
const natsConf = "../../docker/nats/nats.conf"

// confNodes are the nodes the wire tests' config has users for.
var confNodes = []string{node, "victim", "rogue", "spy", "refused", "handshake"}

// eaPassFor is node's password in the test configs: one per node, so one
// node's password does not log in as another.
func eaPassFor(node string) string { return "ea-pass-" + node }

// testConf loads nats.conf with a users.conf for nodes, the passwords
// (eaPassFor, goPass) taken from the environment as in the container.
func testConf(t *testing.T, nodes ...string) *server.Options {
	t.Helper()
	dir := t.TempDir()
	conf, err := os.ReadFile(natsConf)
	if err != nil {
		t.Fatal(err)
	}
	users, err := natsbridge.UsersConf(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nats.conf"), conf, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "users.conf"), []byte(users), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		t.Setenv(natsbridge.EAPassVar(n), eaPassFor(n))
	}
	t.Setenv("NATS_GO_PASS", goPass)
	opts, err := server.ProcessConfigFile(filepath.Join(dir, "nats.conf"))
	if err != nil {
		t.Fatal(err)
	}
	return opts
}
