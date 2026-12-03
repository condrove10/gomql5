package myfxbook

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLedgerRecoveryKeepsReservationsAcrossRestarts(t *testing.T) {
	for _, tail := range []string{"2026-11-0", "   "} {
		t.Run(strings.ReplaceAll(tail, " ", "space"), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.log")
			prefix := time.Now().UTC().Format(time.RFC3339Nano) + " outlook\n"
			if err := os.WriteFile(path, []byte(prefix+tail), 0o644); err != nil {
				t.Fatal(err)
			}
			l, err := OpenLedger(path, 3)
			if err != nil {
				t.Fatal(err)
			}
			if used, left := l.Used(); used != 2 || left != 1 {
				t.Fatalf("recovery must conservatively consume one request: used=%d left=%d", used, left)
			}
			if err := l.Reserve("outlook"); err != nil {
				t.Fatal(err)
			}
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			for restart := 0; restart < 2; restart++ {
				l, err = OpenLedger(path, 3)
				if err != nil {
					t.Fatal(err)
				}
				if used, left := l.Used(); used != 3 || left != 0 {
					t.Fatalf("restart %d lost a reservation: used=%d left=%d", restart, used, left)
				}
				if err := l.Reserve("outlook"); !errors.Is(err, ErrBudget) {
					t.Fatalf("restart %d regained quota: %v", restart, err)
				}
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
			}
			backups, err := filepath.Glob(path + ".torn-*")
			if err != nil || len(backups) != 1 {
				t.Fatalf("want exactly one preserved tail, got %v: %v", backups, err)
			}
			b, err := os.ReadFile(backups[0])
			if err != nil || string(b) != tail {
				t.Fatalf("damaged evidence changed: %q, %v", b, err)
			}
		})
	}
}

func TestLedgerFinishesValidUnterminatedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.log")
	entry := time.Now().UTC().Format(time.RFC3339Nano) + " outlook"
	if err := os.WriteFile(path, []byte(entry), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	if used, left := l.Used(); used != 1 || left != 1 {
		t.Fatalf("valid tail charged twice: used=%d left=%d", used, left)
	}
	if err := l.Reserve("outlook"); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLedger(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if used, _ := l.Used(); used != 2 {
		t.Fatalf("valid tail and append merged: used=%d", used)
	}
	backups, err := filepath.Glob(path + ".torn-*")
	if err != nil || len(backups) != 0 {
		t.Fatalf("valid record was treated as damaged: %v %v", backups, err)
	}
}

// Completed corruption is charged conservatively and archived (R6, formerly
// refused at startup); read errors still stop startup.
func TestLedgerChargesCompletedCorruptionAndRejectsReadErrors(t *testing.T) {
	for _, bad := range []string{"bad timestamp\n", strings.Repeat("x", 70<<10) + "\n"} {
		path := filepath.Join(t.TempDir(), "ledger.log")
		content := bad + time.Now().UTC().Format(time.RFC3339Nano) + " outlook\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		l, err := OpenLedger(path, 0)
		if err != nil {
			t.Fatalf("completed corruption must be repaired, not refused: %v", err)
		}
		want := 1 + (len(bad)+minRecordLen-1)/minRecordLen
		used, _ := l.Used()
		l.Close()
		if used != want {
			t.Fatalf("completed corruption restored quota: used=%d, want %d", used, want)
		}
		archives, err := filepath.Glob(path + ".corrupt-*")
		if err != nil || len(archives) != 1 {
			t.Fatalf("want one archive, got %v %v", archives, err)
		}
		if b, err := os.ReadFile(archives[0]); err != nil || string(b) != content {
			t.Fatalf("archive is not the file as found: %v", err)
		}
	}
	path := filepath.Join(t.TempDir(), "closed.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	l := &Ledger{now: time.Now}
	if err := l.load(f, path); err == nil {
		t.Fatal("ledger read error must be returned")
	}
	if got, err := OpenLedger(t.TempDir(), 10); err == nil {
		got.Close()
		t.Fatal("ledger open/read error must be returned")
	}
}

func TestLedgerBackupFailureLeavesTailUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.log")
	original := []byte("2026-11-0")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	blockedDir := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blockedDir, []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = repairLedgerTail(f, filepath.Join(blockedDir, "ledger.log"), 0, string(original), "replacement\n", true)
	if err == nil {
		t.Fatal("sidecar failure must prevent recovery")
	}
	b, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(b, original) {
		t.Fatalf("tail changed before evidence could be preserved: %q %v", b, err)
	}
}

func TestLedgerWriteFailureRemainsClosed(t *testing.T) {
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.log"), 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.f.Close(); err != nil {
		t.Fatal(err)
	}
	first := l.Reserve("outlook")
	if first == nil {
		t.Fatal("expected a write failure")
	}
	// Even if the underlying file handle is replaced, this instance must not
	// send requests after a partial or unsynced journal operation.
	l.f = nil
	if err := l.Reserve("outlook"); err != first {
		t.Fatalf("journal did not stay failed: %v", err)
	}
}

func TestParseRejectsNullAndTrailingEnvelope(t *testing.T) {
	for _, body := range []string{
		`{"error":null}`, `{"error":false,"session":null}`,
		`{"error":false} garbage`, `{"error":false}{"error":true}`,
		`{"error":false} null`,
	} {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("invalid envelope accepted: %s", body)
		}
	}
	for _, body := range []string{"{\"error\":false}\n\t ", `{"error":true}`} {
		if _, err := Parse([]byte(body)); err != nil {
			t.Errorf("valid envelope rejected: %s: %v", body, err)
		}
	}
}

func fmtShare(p *float64) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.FormatFloat(*p, 'g', -1, 64)
}

func TestNormalizeDerivedArithmetic(t *testing.T) {
	normalize := func(changes map[string]string) Normalized {
		t.Helper()
		r, err := Parse(load(t, "synthetic-outlook-ok.json"))
		if err != nil {
			t.Fatal(err)
		}
		s := r.Find("XAUUSD")[0]
		for field, value := range changes {
			s.Fields[field] = json.RawMessage(value)
		}
		n := Normalize(s)
		if _, err := json.Marshal(n); err != nil {
			t.Fatalf("normalized record cannot be persisted: %v", err)
		}
		return n
	}
	t.Run("volume denominator overflow", func(t *testing.T) {
		n := normalize(map[string]string{"longVolume": "1e308", "shortVolume": "1e308"})
		if n.Derived.LongVolumeShare == nil || *n.Derived.LongVolumeShare != 0.5 {
			t.Fatalf("equal finite volumes must have equal shares: %+v", n.Derived)
		}
	})
	t.Run("share rounding", func(t *testing.T) {
		n := normalize(map[string]string{"longPositions": "1", "shortPositions": "5", "longVolume": "1.5e308", "shortVolume": "0.5e308"})
		if p := n.Derived.LongCountShare; p == nil || *p != 1.0/6 {
			t.Fatalf("1 of 6 positions must give the correctly rounded share %v: %v", 1.0/6, fmtShare(p))
		}
		if p := n.Derived.LongVolumeShare; p == nil || *p != 0.75 {
			t.Fatalf("huge volumes must still give their exact share 0.75: %v", fmtShare(p))
		}
		for l := 0.0; l <= 200; l += 1.25 {
			for s := 0.0; s <= 200; s += 1.75 {
				got, ok := safeShare(l, s)
				if l+s > 0 && (!ok || got != l/(l+s)) {
					t.Fatalf("safeShare(%v, %v) = %v, %v; want %v", l, s, got, ok, l/(l+s))
				}
			}
		}
	})
	t.Run("percentage overflow", func(t *testing.T) {
		n := normalize(map[string]string{"longPercentage": "1e308", "shortPercentage": "1e308"})
		if n.Derived.PercentageSum != nil || !hasFlag(n, "overflow:percentage_sum") {
			t.Fatalf("overflow must be unavailable and flagged: %+v %v", n.Derived, n.Quality)
		}
	})
	t.Run("count sum overflow", func(t *testing.T) {
		n := normalize(map[string]string{"longPositions": "9223372036854775807", "shortPositions": "1", "totalPositions": "9223372036854775808"})
		if n.Derived.SumPositions != nil || !hasFlag(n, "overflow:sum_positions") || n.Derived.TotalMatchesCount == nil || !*n.Derived.TotalMatchesCount {
			t.Fatalf("overflowed sum or inexact consistency check: %+v %v", n.Derived, n.Quality)
		}
	})
	t.Run("count precision", func(t *testing.T) {
		n := normalize(map[string]string{"longPositions": "9007199254740993", "shortPositions": "1", "totalPositions": "9007199254740993"})
		if n.Derived.SumPositions == nil || *n.Derived.SumPositions != 9007199254740994 || n.Derived.TotalMatchesCount == nil || *n.Derived.TotalMatchesCount {
			t.Fatalf("count arithmetic lost decimal precision: %+v", n.Derived)
		}
	})
	t.Run("fraction rounded by float64", func(t *testing.T) {
		n := normalize(map[string]string{"longPositions": "9007199254740992.5"})
		if !hasFlag(n, "non_integer:longPositions") || n.Derived.SumPositions != nil {
			t.Fatalf("fractional count was treated as integer: %+v %v", n.Derived, n.Quality)
		}
	})
	t.Run("decimal and exponent integers", func(t *testing.T) {
		n := normalize(map[string]string{"longPositions": "1e2", "shortPositions": "100.0", "totalPositions": "200"})
		if n.Derived.SumPositions == nil || *n.Derived.SumPositions != 200 || n.Derived.TotalMatchesCount == nil || !*n.Derived.TotalMatchesCount {
			t.Fatalf("decimal integers were not recognized exactly: %+v %v", n.Derived, n.Quality)
		}
	})
	t.Run("extreme fractional exponent", func(t *testing.T) {
		n := normalize(map[string]string{"longPositions": "1e-1000000000"})
		if !hasFlag(n, "non_integer:longPositions") || n.Derived.SumPositions != nil {
			t.Fatalf("underflowed fraction was treated as integer: %+v %v", n.Derived, n.Quality)
		}
		if n.Derived.LongCountShare != nil && math.IsNaN(*n.Derived.LongCountShare) {
			t.Fatal("non-finite count share")
		}
	})
}

func TestLedgerRepairSyncsBackupDirectoryBeforeTruncating(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.log")
	prefix := time.Now().UTC().Format(time.RFC3339Nano) + " outlook\n"
	const tail = "2026-11-0"
	if err := os.WriteFile(path, []byte(prefix+tail), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	var synced []string
	syncDir = func(d string) error {
		synced = append(synced, d)
		backups, _ := filepath.Glob(path + ".torn-*")
		b, _ := os.ReadFile(path)
		if len(backups) != 1 || string(b) != prefix+tail {
			t.Errorf("directory sync after the ledger changed: backups=%v ledger=%q", backups, b)
		}
		return orig(d)
	}
	l, err := OpenLedger(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("synced dirs=%v, want [%s]", synced, dir)
	}

	// A failed directory sync stops the repair with the ledger untouched.
	if err := os.WriteFile(path, []byte(prefix+tail), 0o644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("dir sync failed")
	syncDir = func(string) error { return boom }
	if l, err := OpenLedger(path, 10); !errors.Is(err, boom) {
		if l != nil {
			l.Close()
		}
		t.Fatalf("OpenLedger err=%v, want %v", err, boom)
	}
	if b, _ := os.ReadFile(path); string(b) != prefix+tail {
		t.Fatalf("ledger changed after failed directory sync: %q", b)
	}
}
