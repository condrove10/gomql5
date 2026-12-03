package myfxbook

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Damaged completed ledger lines (R6). The examples are the ledgers from the
// R6 write-up: ex1/ex3 merged lines written by a pre-Session-6 binary after a
// torn record, ex4 disk damage to a completed line, ex5 a merged line whose
// first field still parses.

var r6Now = time.Date(2026, 12, 2, 23, 0, 0, 0, time.UTC)

// openDamaged writes content as a 0640 ledger and opens it at a fixed now.
func openDamaged(t *testing.T, content string, now time.Time) (*Ledger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.log")
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
	l, err := openLedger(path, 100, func() time.Time { return now })
	if err != nil {
		t.Fatalf("damaged ledger must be repaired, not refused: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l, path
}

func glob(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

// ex1: "<t2 fragment><t3> login" after a torn record. Both requests are
// charged at the next record, the file as found is archived, the ledger is
// rewritten once (mode kept), and the next open is clean.
func TestLedgerRepairsMergedLine(t *testing.T) {
	const t4 = "2026-12-02T22:20:17.231103327Z"
	in := "2026-12-02T22:20:11.096273136Z login\n" +
		"2026-12-02T22:22026-12-02T22:20:17.204857321Z login\n" +
		t4 + " login\n"
	l, path := openDamaged(t, in, r6Now)
	if used, _ := l.Used(); used != 4 {
		t.Fatalf("used=%d, want 4 (1 + 2 charged + 1)", used)
	}
	rs := l.Repairs()
	if len(rs) != 1 || rs[0].Kind != RepairDamagedLine || rs[0].Line != 2 || rs[0].Bytes != 52 || rs[0].Charged != 2 || !rs[0].At.Equal(ts(t4)) {
		t.Fatalf("repairs=%+v", rs)
	}
	if archives := glob(t, path+".corrupt-*"); len(archives) != 1 || archives[0] != rs[0].Archive {
		t.Fatalf("archives=%v, repair names %q", archives, rs[0].Archive)
	}
	if b, err := os.ReadFile(rs[0].Archive); err != nil || string(b) != in {
		t.Fatalf("archive is not the file as found: %q %v", b, err)
	}
	want := "2026-12-02T22:20:11.096273136Z login\n" + strings.Repeat(t4+" recovered\n", 2) + t4 + " login\n"
	if b, _ := os.ReadFile(path); string(b) != want {
		t.Fatalf("rewritten:\n%s\nwant:\n%s", b, want)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("rewrite changed the ledger mode: %v %v", fi.Mode(), err)
	}
	if stray := glob(t, path+".rewrite-*"); len(stray) != 0 {
		t.Fatalf("temporary rewrite left behind: %v", stray)
	}
	// The ledger is usable: the next request appends after the repair.
	if err := l.Reserve("outlook"); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l2, err := openLedger(path, 100, func() time.Time { return r6Now })
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if used, _ := l2.Used(); used != 5 || len(l2.Repairs()) != 0 {
		t.Fatalf("second open used=%d repairs=%+v, want 5 and none", used, l2.Repairs())
	}
	if archives := glob(t, path+".corrupt-*"); len(archives) != 1 {
		t.Fatalf("a clean ledger was archived again: %v", archives)
	}
}

// ex3: the same merged line from October is outside the window, so the
// repair keeps its time and costs nothing today.
func TestLedgerOldDamageCostsNothingNow(t *testing.T) {
	l, _ := openDamaged(t, "2026-10-01T22:20:11Z login\n2026-10-01T22:22026-10-01T22:20:17Z login\n"+
		"2026-10-01T22:20:18Z login\n2026-12-02T22:00:00Z login\n", r6Now)
	if used, _ := l.Used(); used != 1 {
		t.Fatalf("used=%d, want 1 (only today's record)", used)
	}
	if rs := l.Repairs(); len(rs) != 1 || rs[0].Charged != 2 || !rs[0].At.Equal(ts("2026-10-01T22:20:18Z")) {
		t.Fatalf("repairs=%+v, want 2 charged at the next October record", rs)
	}
}

// ex4: a completed line damaged on disk was a sent request. It is charged
// ceil(bytes/27) times at the next record.
func TestLedgerRepairsCorruptMiddleLine(t *testing.T) {
	const (
		l1 = "2026-12-02T22:20:46.362607659Z login\n"
		l3 = "2026-12-02T22:20:46.863482832Z login\n"
		l4 = "2026-12-02T22:20:46.994644438Z login\n"
	)
	for _, c := range []struct {
		name    string
		line    string
		charged int
	}{
		{"flipped byte", "2026-q2-02T22:20:46.73187342Z login\n", 2},
		{"zeroed line", strings.Repeat("\x00", 35) + "\n", 2},
		{"zeroed 4 KiB block", strings.Repeat("\x00", 4095) + "\n", (4096 + minRecordLen - 1) / minRecordLen},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, path := openDamaged(t, l1+c.line+l3+l4, r6Now)
			if used, _ := l.Used(); used != 3+c.charged {
				t.Fatalf("used=%d, want %d", used, 3+c.charged)
			}
			rs := l.Repairs()
			if len(rs) != 1 || rs[0].Line != 2 || rs[0].Bytes != len(c.line) || rs[0].Charged != c.charged || !rs[0].At.Equal(ts(l3[:30])) {
				t.Fatalf("repairs=%+v", rs)
			}
			want := l1 + strings.Repeat(l3[:30]+" recovered\n", c.charged) + l3 + l4
			if b, _ := os.ReadFile(path); string(b) != want {
				t.Fatalf("rewritten ledger:\n%q", b)
			}
		})
	}
}

// ex5: "<t2> lo<t3> login" parses as a record dated t2 if only the first
// field is checked, so t3 expires early. Torn at 10:00, merged at 14:00:
// the next day at 12:00 the vendor still counts t3 and t4.
func TestLedgerMergedLineNotDatedByItsTornPrefix(t *testing.T) {
	in := "2026-12-01T10:00:00Z login\n" +
		"2026-12-01T10:00:01Z lo2026-12-01T14:00:00Z login\n" +
		"2026-12-01T14:00:05Z login\n"
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	l, _ := openDamaged(t, in, now)
	if used, _ := l.Used(); used < 2 {
		t.Fatalf("used=%d: under-counts the vendor's 2 (t3, t4)", used)
	}
	if rs := l.Repairs(); len(rs) != 1 || rs[0].Charged != 2 || rs[0].At.Before(ts("2026-12-01T14:00:00Z")) {
		t.Fatalf("repairs=%+v, want 2 charged no earlier than t3", rs)
	}
}

// Nothing bounds the lost requests: charge them now.
func TestLedgerUnboundedDamageChargedNow(t *testing.T) {
	for name, in := range map[string]string{
		"last completed line":   "2026-12-02T22:21:01Z login\n2026-12-02T22:21:01.7Z lo2026-12-02T22:21:02Z login\n",
		"clock stepped back":    "2026-12-02T22:00:00Z login\ngarbage\n2026-12-01T10:00:00Z login\n",
		"future next record":    "garbage\n2036-01-01T00:00:00Z login\n",
		"future embedded stamp": "x2036-01-01T00:00:00Z login\n2026-12-02T22:00:00Z login\n",
	} {
		t.Run(name, func(t *testing.T) {
			l, _ := openDamaged(t, in, r6Now)
			if rs := l.Repairs(); len(rs) != 1 || rs[0].Charged < 1 || !rs[0].At.Equal(r6Now) {
				t.Fatalf("repairs=%+v, want one charged at now", rs)
			}
		})
	}
}

// A torn tail is reported too (it used to be silent), and a damaged line
// before it is charged no earlier than the recovered tail.
func TestLedgerReportsTornTailWithDamagedLine(t *testing.T) {
	const l1 = "2026-12-02T22:00:00Z login\n"
	in := l1 + "garbage\n" + "2026-11-0"
	l, path := openDamaged(t, in, r6Now)
	rs := l.Repairs()
	if len(rs) != 2 || rs[0].Kind != RepairTornTail || rs[0].Line != 3 || rs[0].Charged != 1 || !rs[0].At.Equal(r6Now) ||
		rs[1].Kind != RepairDamagedLine || rs[1].Line != 2 || !rs[1].At.Equal(r6Now) {
		t.Fatalf("repairs=%+v", rs)
	}
	if b, err := os.ReadFile(rs[0].Archive); err != nil || string(b) != "2026-11-0" || !strings.HasPrefix(rs[0].Archive, path+".torn-") {
		t.Fatalf("torn archive %q holds %q (%v)", rs[0].Archive, b, err)
	}
	if b, err := os.ReadFile(rs[1].Archive); err != nil || string(b) != in || !strings.HasPrefix(rs[1].Archive, path+".corrupt-") {
		t.Fatalf("corrupt archive %q holds %q (%v)", rs[1].Archive, b, err)
	}
	if used, _ := l.Used(); used != 3 {
		t.Fatalf("used=%d, want 3", used)
	}
}

// The archive and its directory entry are durable before the ledger is
// replaced; a failure there leaves the ledger as found and stops startup.
func TestLedgerDamageArchivedBeforeRewrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.log")
	in := "2026-12-02T22:00:00Z login\ngarbage\n2026-12-02T22:10:00Z login\n"
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	var states []string
	syncDir = func(d string) error {
		b, _ := os.ReadFile(path)
		archived := ""
		if a := glob(t, path+".corrupt-*"); len(a) == 1 {
			ab, _ := os.ReadFile(a[0])
			archived = string(ab)
		}
		states = append(states, "ledger="+string(b)+"|archive="+archived)
		return orig(d)
	}
	l, err := openLedger(path, 10, func() time.Time { return r6Now })
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	repaired := "2026-12-02T22:00:00Z login\n2026-12-02T22:10:00Z recovered\n2026-12-02T22:10:00Z login\n"
	// archive, rename, then attach's sync before the append handle opens
	if len(states) != 3 || states[0] != "ledger="+in+"|archive="+in || states[1] != "ledger="+repaired+"|archive="+in ||
		states[2] != states[1] {
		t.Fatalf("directory syncs saw %q", states)
	}

	// A failed archive directory sync leaves the ledger untouched.
	for _, a := range glob(t, path+".corrupt-*") {
		os.Remove(a)
	}
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("dir sync failed")
	syncDir = func(string) error { return boom }
	if l, err := openLedger(path, 10, func() time.Time { return r6Now }); !errors.Is(err, boom) {
		if l != nil {
			l.Close()
		}
		t.Fatalf("err=%v, want %v", err, boom)
	}
	if b, _ := os.ReadFile(path); string(b) != in {
		t.Fatalf("ledger changed after the archive could not be made durable: %q", b)
	}
	if stray := glob(t, path+".rewrite-*"); len(stray) != 0 {
		t.Fatalf("rewrite started before the archive was durable: %v", stray)
	}
}

// Each embedded timestamp starts a request, even where the byte bound alone
// would allow fewer (timestamps packed without their kinds).
func TestLedgerChargesEveryEmbeddedTimestamp(t *testing.T) {
	line := strings.Repeat("2026-12-02T22:00:00Z", 5) + "\n" // 101 bytes: ceil(101/27) = 4
	l, _ := openDamaged(t, line+"2026-12-02T22:10:00Z login\n", r6Now)
	if rs := l.Repairs(); len(rs) != 1 || rs[0].Charged != 5 {
		t.Fatalf("repairs=%+v, want 5 charged", rs)
	}
	if used, _ := l.Used(); used != 6 {
		t.Fatalf("used=%d, want 6", used)
	}
}

// A damaged unterminated tail can be the same disk damage as a completed
// line, only with the final newline lost too: it is charged by the same
// bound, at now. Here the last two of three sent records are zeroed through
// the end of the file (54 bytes, ceil(54/27) = 2).
func TestLedgerChargesDamagedTailLikeACompletedLine(t *testing.T) {
	const rec = "2026-12-02T22:50:00Z login\n" // 27 bytes, the shortest record
	for _, c := range []struct {
		name    string
		tail    string
		charged int
	}{
		{"short torn record", "2026-12-0", 1},
		{"two zeroed records", strings.Repeat("\x00", 2*len(rec)), 2},
		{"zeroed 4 KiB block", strings.Repeat("\x00", 4096), (4096 + minRecordLen - 1) / minRecordLen},
		{"packed timestamps", strings.Repeat("2026-12-02T22:00:00Z", 5), 5}, // 100 bytes: ceil = 4
	} {
		t.Run(c.name, func(t *testing.T) {
			l, path := openDamaged(t, rec+c.tail, r6Now)
			if used, _ := l.Used(); used != 1+c.charged {
				t.Fatalf("used=%d, want %d (1 + %d charged)", used, 1+c.charged, c.charged)
			}
			rs := l.Repairs()
			if len(rs) != 1 || rs[0].Kind != RepairTornTail || rs[0].Line != 2 || rs[0].Bytes != len(c.tail) ||
				rs[0].Charged != c.charged || !rs[0].At.Equal(r6Now) {
				t.Fatalf("repairs=%+v", rs)
			}
			want := rec + strings.Repeat(r6Now.Format(time.RFC3339Nano)+" recovered\n", c.charged)
			if b, _ := os.ReadFile(path); string(b) != want {
				t.Fatalf("repaired ledger:\n%q\nwant\n%q", b, want)
			}
			if b, err := os.ReadFile(rs[0].Archive); err != nil || string(b) != c.tail {
				t.Fatalf("torn archive holds %q (%v)", b, err)
			}
		})
	}
}

// The ledger's directory entry is fsynced on every open before anything is
// appended, not only right after a rewrite: a rename whose directory sync
// failed (or a freshly created file) must not take reservations that a crash
// could drop with the entry.
func TestLedgerSyncsDirectoryBeforeAppending(t *testing.T) {
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	boom := errors.New("injected EIO")
	// watch counts directory syncs of dir; each must happen before " outlook"
	// is in the ledger. failCall (1-based) makes that call fail.
	watch := func(t *testing.T, path string, failCall int) *int {
		calls := 0
		syncDir = func(d string) error {
			calls++
			if d != filepath.Dir(path) {
				t.Errorf("synced %q, want %q", d, filepath.Dir(path))
			}
			if b, _ := os.ReadFile(path); strings.Contains(string(b), " outlook") {
				t.Errorf("directory synced after a reservation was appended: %q", b)
			}
			if calls == failCall {
				return boom
			}
			return orig(d)
		}
		return &calls
	}
	const damaged = "2026-12-02T22:00:00Z login\ngarbage\n2026-12-02T22:10:00Z login\n"

	t.Run("fresh file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ledger.log")
		calls := watch(t, path, 0)
		l, err := openLedger(path, 10, func() time.Time { return r6Now })
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if *calls == 0 {
			t.Fatal("new ledger's directory entry was never synced")
		}
		if err := l.Reserve("outlook"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("restart after failed rename sync", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ledger.log")
		if err := os.WriteFile(path, []byte(damaged), 0o644); err != nil {
			t.Fatal(err)
		}
		watch(t, path, 2) // 1: archive, 2: after the rename
		if l, err := openLedger(path, 10, func() time.Time { return r6Now }); !errors.Is(err, boom) {
			if l != nil {
				l.Close()
			}
			t.Fatalf("err=%v, want %v", err, boom)
		}
		if b, _ := os.ReadFile(path); string(b) == damaged {
			t.Fatal("setup: the rename did not happen")
		}
		calls := watch(t, path, 0)
		l, err := openLedger(path, 10, func() time.Time { return r6Now })
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if len(l.Repairs()) != 0 {
			t.Fatalf("setup: renamed ledger is not clean: %+v", l.Repairs())
		}
		if *calls == 0 {
			t.Fatal("clean reload after a failed rename sync never synced the directory")
		}
		if err := l.Reserve("outlook"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("in-process reopen after failed rename sync", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ledger.log")
		watch(t, path, 0)
		l, err := openLedger(path, 10, func() time.Time { return r6Now })
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if err := l.Reserve("login"); err != nil {
			t.Fatal(err)
		}
		failWrite(t, l, "garbage\n")
		watch(t, path, 2) // reopen: 1 archive, 2 after the rename
		if err := l.Reserve("outlook"); !errors.Is(err, ErrLedger) {
			t.Fatalf("err=%v, want ErrLedger", err)
		}
		calls := watch(t, path, 0)
		if err := l.Reserve("outlook"); err != nil {
			t.Fatal(err)
		}
		if *calls == 0 {
			t.Fatal("reopen of the renamed ledger never synced the directory")
		}
	})
}
