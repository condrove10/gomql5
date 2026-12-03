//go:build linux

package myfxbook

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// Real write failures: RLIMIT_FSIZE makes the kernel cut a write at the limit
// (a partial write, then EFBIG; Go ignores SIGXFSZ).

// limitFileSize lowers RLIMIT_FSIZE to n bytes and returns a func that lifts
// it (also run at cleanup). The limit is process-wide: no test in this
// package may run in parallel with these.
func limitFileSize(t *testing.T, n uint64) func() {
	t.Helper()
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skipf("cannot read RLIMIT_FSIZE: %v", err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: n, Max: old.Max}); err != nil {
		t.Skipf("cannot lower RLIMIT_FSIZE: %v", err)
	}
	var done bool
	lift := func() {
		if !done {
			done = true
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(lift)
	return lift
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func outlookVendor(t *testing.T, logins, outlooks *atomic.Int64) *httptest.Server {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "synthetic-outlook-ok.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login.json" {
			logins.Add(1)
			w.Write([]byte(`{"error":false,"message":"","session":"S123"}`))
			return
		}
		outlooks.Add(1)
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A real torn append is reported as ledger_error and nothing is sent. Once
// the fault is gone the next reservation repairs the tail like a restart and
// counts it conservatively, and only then appends.
func TestFetchAfterRealLedgerWriteFailure(t *testing.T) {
	var logins, outlooks atomic.Int64
	srv := outlookVendor(t, &logins, &outlooks)
	path := filepath.Join(t.TempDir(), "ledger.log")
	l, err := OpenLedger(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := &Client{BaseURL: srv.URL + "/api", Email: "e@example.invalid", Password: "pw", Ledger: l}
	if atts, _ := c.Fetch(context.Background()); atts[len(atts)-1].Status != StatusOK {
		t.Fatalf("healthy poll: %+v", atts)
	}
	healthy := fileSize(t, path)

	lift := limitFileSize(t, uint64(healthy)+12)
	atts, resp := c.Fetch(context.Background())
	lift()
	a := atts[len(atts)-1]
	if a.Status != StatusLedger || resp != nil {
		t.Fatalf("faulted poll: status %q (want %q), resp %v", a.Status, StatusLedger, resp)
	}
	if !strings.Contains(a.Message, "file too large") {
		t.Fatalf("message %q does not carry the cause", a.Message)
	}
	if outlooks.Load() != 1 {
		t.Fatalf("a request was sent without a durable reservation: outlooks=%d", outlooks.Load())
	}
	if got := fileSize(t, path); got != healthy+12 {
		t.Fatalf("expected a 12-byte torn tail, file grew %d bytes", got-healthy)
	}

	atts, _ = c.Fetch(context.Background())
	if a := atts[len(atts)-1]; a.Status != StatusOK {
		t.Fatalf("poll after the fault cleared: %+v", a)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 4 || !strings.HasSuffix(lines[2], " recovered") || !strings.HasSuffix(lines[3], " outlook") {
		t.Fatalf("ledger after repair:\n%s", b)
	}
	if torn, _ := filepath.Glob(path + ".torn-*"); len(torn) != 1 {
		t.Fatalf("torn tail not archived: %v", torn)
	}
	// Sent: login, outlook, outlook = 3. Counted: 3 + 1 recovered.
	if used, _ := l.Used(); used != 4 || outlooks.Load() != 2 {
		t.Fatalf("used=%d outlooks=%d, want used 4 (never below the 3 sent)", used, outlooks.Load())
	}
}

// While the fault persists every reservation fails with ErrLedger, the count
// never goes down, the intact prefix is untouched and no completed line is
// added after it (no append onto the torn bytes).
func TestLedgerStaysClosedWhileFaultPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.log")
	l, err := OpenLedger(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 2; i++ {
		if err := l.Reserve("outlook"); err != nil {
			t.Fatal(err)
		}
	}
	prefix, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	limitFileSize(t, uint64(len(prefix))+12)
	for i := 0; i < 3; i++ {
		err := l.Reserve("outlook")
		if !errors.Is(err, ErrLedger) || errors.Is(err, ErrBudget) {
			t.Fatalf("reservation %d under the fault: %v", i, err)
		}
		if used, _ := l.Used(); used != 2 {
			t.Fatalf("used=%d after failure %d, want 2", used, i)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(b, prefix) || bytes.Contains(b[len(prefix):], []byte("\n")) {
			t.Fatalf("after failure %d the ledger gained a completed line:\n%q", i, b)
		}
	}
}

// A login refused by the ledger sent nothing, so it must not start the
// MinRelogin wait: the next poll logs in as soon as the ledger works again.
func TestLedgerErrorOnLoginDoesNotThrottleNextLogin(t *testing.T) {
	var logins, outlooks atomic.Int64
	srv := outlookVendor(t, &logins, &outlooks)
	path := filepath.Join(t.TempDir(), "ledger.log")
	l, err := OpenLedger(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := &Client{BaseURL: srv.URL + "/api", Email: "e@example.invalid", Password: "pw", Ledger: l}
	lift := limitFileSize(t, uint64(fileSize(t, path))+5)
	atts, _ := c.Fetch(context.Background())
	lift()
	if len(atts) != 1 || atts[0].Method != "login" || atts[0].Status != StatusLedger || logins.Load() != 0 {
		t.Fatalf("faulted login: %+v logins=%d", atts, logins.Load())
	}
	atts, _ = c.Fetch(context.Background())
	if atts[0].Status != StatusOK || logins.Load() != 1 {
		t.Fatalf("login after recovery: %+v", atts[0])
	}
}
