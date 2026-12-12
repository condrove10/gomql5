package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func goldrecProcess(t *testing.T, args ...string) ([]byte, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	// These cases deliberately require no vendor access, regardless of the
	// environment inherited by the test runner.
	cmd.Env = append(os.Environ(), "GOLDREC_TEST_RUN_MAIN=1", "MYFXBOOK_EMAIL=", "MYFXBOOK_PASSWORD=")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return out, 0
}

func TestInvalidPollInterval(t *testing.T) {
	for _, source := range []string{"api", "replay"} {
		for _, interval := range []string{"0", "-1s"} {
			t.Run(source+"/"+interval, func(t *testing.T) {
				args := []string{"-source=" + source, "-interval=" + interval, "-transport=direct", "-listen=", "-out=" + t.TempDir()}
				if source == "replay" {
					// A real fixture, so the only reason to exit 1 is the interval.
					args = append(args, "-replay=myfxbook/testdata/synthetic-outlook-ok.json")
				}
				out, rc := goldrecProcess(t, args...)
				if rc != 1 || !strings.Contains(string(out), "-interval must be positive") || strings.Contains(string(out), "panic:") {
					t.Fatalf("rc=%d output=%s", rc, out)
				}
			})
		}
	}
}

// The fatal error must reach the structured stdout log, so an operator who
// keeps only stdout still sees why goldrec exited.
func TestFatalErrorOnStdoutLog(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-source=replay", "-replay=myfxbook/testdata/synthetic-outlook-ok.json", "-interval=0", "-transport=direct", "-listen=", "-out="+t.TempDir())
	cmd.Env = append(os.Environ(), "GOLDREC_TEST_RUN_MAIN=1")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("err=%v, want exit 1", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, `msg="goldrec failed"`) ||
		!strings.Contains(out, "-interval must be positive") {
		t.Fatalf("fatal error missing from stdout log\nstdout=%s\nstderr=%s", out, stderr.String())
	}
}

func TestOnceRequiresValidObservation(t *testing.T) {
	for _, c := range []struct {
		name   string
		args   []string
		rc     int
		status string
	}{
		{"no credentials", []string{"-source=api"}, 1, "no_credentials"},
		{"replay succeeds", []string{"-source=replay", "-replay=myfxbook/testdata/synthetic-outlook-ok.json"}, 0, "ok"},
		{"symbol absent", []string{"-source=replay", "-replay=myfxbook/testdata/synthetic-outlook-ok.json", "-provider-symbol=ABSENT"}, 1, "ok"},
		{"quarantined", []string{"-source=replay", "-replay=myfxbook/testdata/synthetic-outlook-quirks.json"}, 1, "ok"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			args := append([]string{"-once", "-transport=direct", "-listen=", "-out=" + dir}, c.args...)
			out, rc := goldrecProcess(t, args...)
			if rc != c.rc || !strings.Contains(string(out), "probe:") {
				t.Fatalf("rc=%d want=%d output=%s", rc, c.rc, out)
			}
			b, err := os.ReadFile(filepath.Join(dir, "attempts.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var a map[string]any
			if err := json.Unmarshal(b, &a); err != nil {
				t.Fatalf("attempt did not flush: %v", err)
			}
			if a["status"] != c.status {
				t.Fatalf("attempt=%v", a)
			}
		})
	}
}

// The test binary stands in for goldrec, so the flags and exit codes the e2e
// script relies on are tested as a process.
func TestMain(m *testing.M) {
	if os.Getenv("GOLDREC_TEST_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestCheckLiveFlag(t *testing.T) {
	const events = `{"kind":"run_start","run_id":"r","at":"2026-11-05T12:00:00Z"}
{"kind":"account","run_id":"r","conn":1,"at":"2026-11-05T12:00:00Z","login":%d,"server":"Broker-Live","company":"C"}
{"kind":"terminal_info","run_id":"r","conn":1,"at":"2026-11-05T12:00:00Z","trade_server_connected":true}
`
	const price = `{"run_id":"r","conn":1,"login":777001,"broker_server":"Broker-Live","trade_server_connected":true,` +
		`"provider_time_msc":17622684%02d000,"received_at":"2026-11-05T12:00:%02dZ","server_time":17622684%02d}` + "\n"
	write := func(t *testing.T, login, records int) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(fmt.Sprintf(events, login)), 0o644); err != nil {
			t.Fatal(err)
		}
		var p strings.Builder
		for i := 1; i <= records; i++ {
			fmt.Fprintf(&p, price, i, i, i)
		}
		if err := os.WriteFile(filepath.Join(dir, "prices.jsonl"), []byte(p.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	for _, c := range []struct {
		name   string
		dir    string
		reason string
		rc     int
	}{
		{"pass", write(t, 777001, 4), "ok", 0},
		{"not enough yet", write(t, 777001, 3), "pending", 64},
		{"another account", write(t, 42, 4), "wrong_account", 25},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-check-live", "-out", c.dir, "-expect-login", "777001",
				"-expect-server", "Broker-Live", "-min-fresh", "3", "-conn", "1")
			cmd.Env = append(os.Environ(), "GOLDREC_TEST_RUN_MAIN=1")
			out, err := cmd.Output()
			rc := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				rc = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "reason="+c.reason+" ") || rc != c.rc {
				t.Fatalf("rc %d, output %q; want rc %d, one reason=%s line", rc, out, c.rc, c.reason)
			}
		})
	}
}

// A damaged ledger line no longer stops goldrec: the repair is logged once,
// with its archive, and the next start finds a clean ledger.
func TestLedgerRepairLoggedOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.log")
	now := time.Now().UTC()
	merged := now.Add(-2 * time.Minute).Format(time.RFC3339Nano)[:15] + now.Add(-time.Minute).Format(time.RFC3339Nano) + " login\n"
	in := now.Add(-3*time.Minute).Format(time.RFC3339Nano) + " login\n" + merged + now.Add(-30*time.Second).Format(time.RFC3339Nano) + " login\n"
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-source=api", "-once", "-transport=direct", "-listen=", "-out=" + dir}
	out, rc := goldrecProcess(t, args...)
	archives, _ := filepath.Glob(path + ".corrupt-*")
	if rc != 1 || strings.Contains(string(out), "open ledger") || len(archives) != 1 ||
		strings.Count(string(out), `level=WARN msg="ledger repaired`) != 1 ||
		!strings.Contains(string(out), "kind=damaged_line line=2 bytes="+fmt.Sprint(len(merged))) ||
		!strings.Contains(string(out), "archive="+archives[0]) {
		t.Fatalf("first start: rc=%d archives=%v output=%s", rc, archives, out)
	}
	out, rc = goldrecProcess(t, args...)
	if rc != 1 || strings.Contains(string(out), "ledger repaired") {
		t.Fatalf("second start: rc=%d output=%s", rc, out)
	}
}
