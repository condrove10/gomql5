//go:build linux

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A ledger that stays unusable stops goldrec with exit 1 (so a supervisor
// restarts it) after maxLedgerFailedPolls polls, and nothing reaches the
// vendor. The fault is real: the child inherits an RLIMIT_FSIZE just above
// the ledger's size, so its first append is torn and every repair fails.
func TestPersistentLedgerFaultExitsOne(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte(`{"error":false,"message":"","session":"S123"}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.log")
	var b strings.Builder
	start := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 200; i++ { // larger than everything else the child writes
		b.WriteString(start.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano) + " outlook\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-source=api", "-api-base="+srv.URL+"/api", "-interval=50ms", "-budget=1000",
		"-transport=direct", "-listen=", "-duration=10s", "-out="+dir)
	cmd.Env = append(os.Environ(), "GOLDREC_TEST_RUN_MAIN=1", "MYFXBOOK_EMAIL=e@example.invalid", "MYFXBOOK_PASSWORD=pw")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skipf("cannot read RLIMIT_FSIZE: %v", err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: uint64(b.Len()) + 12, Max: old.Max}); err != nil {
		t.Skipf("cannot lower RLIMIT_FSIZE: %v", err)
	}
	err := cmd.Start()
	if rerr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("err=%v, want exit 1\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "request ledger unusable for 3 polls") || !strings.Contains(out.String(), "file too large") ||
		strings.Count(out.String(), "status=ledger_error") != 3 || requests.Load() != 0 {
		t.Fatalf("requests=%d output:\n%s", requests.Load(), out.String())
	}
	events, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events), `"kind":"ledger_error"`) {
		t.Fatalf("no ledger_error event:\n%s", events)
	}
}
