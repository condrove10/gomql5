package myfxbook

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrBudget means sending another request would exceed the 24 h allowance.
var ErrBudget = errors.New("myfxbook: request budget for the last 24h is used up")

// ErrLedger means the ledger could not durably record a reservation: a
// write, sync or in-process repair failed, so nothing may be sent. Every
// reservation error other than ErrBudget matches it (errors.Is).
var ErrLedger = errors.New("myfxbook: request ledger unusable")

// ledgerFault keeps the cause's text and matches both ErrLedger and the cause.
type ledgerFault struct{ err error }

func (e ledgerFault) Error() string   { return e.err.Error() }
func (e ledgerFault) Unwrap() []error { return []error{ErrLedger, e.err} }

// Ledger counts every request sent to the vendor (login, outlook, logout, and
// failed ones) over a rolling 24 h window and persists them, so a restart
// does not reset the count. A rolling window is the conservative reading:
// whether the vendor uses a fixed or rolling window is unverified.
type Ledger struct {
	Budget int // requests allowed per rolling 24h; <=0 means unlimited
	Window time.Duration

	mu   sync.Mutex
	path string
	f    *os.File
	// sent is in file order. prune drops only an expired prefix, so entries
	// out of time order (a clock step, a repair charged at now) can hold
	// others longer, never shorter.
	sent []time.Time
	now  func() time.Time
	err  error // write/sync failure: nothing is appended until reopen repairs the file

	repairs []Repair
	rewrite *pendingRewrite // planned by load, performed by openLedger
}

// OpenLedger loads (or creates) the ledger file at path. An empty path keeps
// the ledger in memory only (tests, replay). Damage found while loading is
// repaired conservatively and reported by Repairs.
func OpenLedger(path string, budget int) (*Ledger, error) {
	return openLedger(path, budget, time.Now)
}

func openLedger(path string, budget int, now func() time.Time) (*Ledger, error) {
	l := &Ledger{Budget: budget, Window: 24 * time.Hour, path: path, now: now}
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := l.attach(f); err != nil {
		return nil, err
	}
	return l, nil
}

// attach loads the ledger from f (read-write; attach closes it), repairing
// damage as load and rewriteLedger do, syncs the ledger's directory, then
// opens l.path for appending. It is
// the whole startup path after the file exists, and reopen runs it again.
func (l *Ledger) attach(f *os.File) error {
	if err := l.load(f, l.path); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if rw := l.rewrite; rw != nil { // after Close: Windows cannot rename over an open file
		l.rewrite = nil
		archive, err := rewriteLedger(l.path, rw.found, rw.repaired)
		if err != nil {
			return err
		}
		for i := range l.repairs {
			if l.repairs[i].Kind == RepairDamagedLine {
				l.repairs[i].Archive = archive
			}
		}
	}
	// The ledger's directory entry is durable before anything is appended: a
	// fresh O_CREATE, or a rename whose directory sync failed on an earlier
	// open, leaves a clean file whose name a crash could still drop together
	// with every reservation fsynced into it.
	if err := syncDir(filepath.Dir(l.path)); err != nil {
		return fmt.Errorf("myfxbook: ledger: sync directory: %w", err)
	}
	af, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	l.f = af
	return nil
}

// reopen rebuilds the ledger from its file after a write or sync failure,
// exactly as a restart would (attach): a torn tail is archived and charged at
// the current time, damaged lines are charged and rewritten.
// The file is not created if it is missing, so a reopen can never restore
// allowance. The reloaded count replaces the in-memory one only on success;
// on failure nothing is appended and l.err stays set.
func (l *Ledger) reopen() error {
	if l.path == "" {
		return errors.New("in-memory ledger")
	}
	if l.f != nil {
		l.f.Close() // it already failed; the cause is in l.err
		l.f = nil
	}
	f, err := os.OpenFile(l.path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	fresh := &Ledger{Window: l.Window, path: l.path, now: l.now}
	if err := fresh.attach(f); err != nil {
		return err
	}
	l.f, l.sent, l.err = fresh.f, fresh.sent, nil
	l.repairs = append(l.repairs, fresh.repairs...)
	return nil
}

// Repair is one damaged ledger line that OpenLedger charged conservatively.
type Repair struct {
	Kind    string    // RepairTornTail or RepairDamagedLine
	Line    int       // 1-based line number in the file as found
	Bytes   int       // damaged bytes (a completed line includes its newline)
	Charged int       // reservations counted in its place
	At      time.Time // their time; a time older than the window costs nothing now
	Archive string    // byte-for-byte copy: the tail (.torn-*) or the file as found (.corrupt-*)
}

// Repair kinds.
const (
	RepairTornTail    = "torn_tail"    // unterminated last line that is not a record
	RepairDamagedLine = "damaged_line" // completed line that is not exactly one record
)

// Repairs reports what OpenLedger repaired, for the caller to log, followed by
// what later in-process reopens repaired (see Reserve). A repaired file is
// clean, so the next open reports nothing.
func (l *Ledger) Repairs() []Repair {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Repair(nil), l.repairs...)
}

// pendingRewrite is a repair of completed lines that load planned and
// openLedger performs once the read handle is closed.
type pendingRewrite struct {
	found    string // the file as found, archived byte for byte
	repaired string // the ledger to install atomically
}

// load fails closed on read errors and on any failure to preserve evidence.
// A damaged unterminated tail is archived and replaced in place by
// hiddenRecords reservations at the current time (repairLedgerTail): a torn
// append costs one or two, and disk damage that also lost the final newline
// costs as much as on a completed line. Damaged completed lines are charged
// by chargeDamaged, and their rewrite is left in l.rewrite for openLedger.
func (l *Ledger) load(f *os.File, path string) error {
	r := bufio.NewReader(f)
	var (
		offset int64
		found  strings.Builder
		lines  []string // completed lines, then the finished or recovered tail lines
	)
	for lineNo := 1; ; lineNo++ {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("myfxbook: ledger read: %w", err)
		}
		if line == "" && err == io.EOF {
			break
		}
		found.WriteString(line)
		if err == io.EOF {
			rec, n := line+"\n", 1
			_, ok := parseRecord(line)
			var at time.Time
			if !ok {
				at, n = l.now().UTC(), hiddenRecords(line)
				rec = at.Format(time.RFC3339Nano) + " recovered\n"
			}
			backup, err := repairLedgerTail(f, path, offset, line, strings.Repeat(rec, n), !ok)
			if err != nil {
				return err
			}
			if !ok {
				l.repairs = append(l.repairs, Repair{Kind: RepairTornTail, Line: lineNo, Bytes: len(line), Charged: n, At: at, Archive: backup})
			}
			for range n {
				lines = append(lines, rec)
			}
			break
		}
		lines = append(lines, line)
		offset += int64(len(line))
	}
	repaired, sent, repairs := chargeDamaged(lines, l.now().UTC())
	l.sent = sent
	if len(repairs) > 0 {
		l.repairs = append(l.repairs, repairs...)
		l.rewrite = &pendingRewrite{found: found.String(), repaired: repaired}
	}
	return nil
}

// minRecordLen is the shortest line Reserve writes: a whole-second UTC
// timestamp, the shortest kind and the newline. A damaged line of b bytes
// therefore hides at most ceil(b/minRecordLen) records.
const minRecordLen = len("2006-01-02T15:04:05Z login\n")

// hiddenRecords is the charge for a damaged, non-blank line or tail s:
// max(ceil(len(s)/minRecordLen), embedded timestamps), so a merged line counts
// both requests. It is at least 1 for any non-empty s.
func hiddenRecords(s string) int {
	return max((len(s)+minRecordLen-1)/minRecordLen, len(embeddedTS.FindAllString(s, -1)))
}

var (
	ledgerKinds = map[string]bool{"login": true, "outlook": true, "logout": true, "recovered": true}
	embeddedTS  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
)

// parseRecord accepts exactly "<RFC 3339 time> <kind>" with a kind Reserve
// writes. A merged line such as "<t2> lo<t3> login" (a torn record that an
// older binary appended onto) has a valid first field but is damaged.
func parseRecord(line string) (time.Time, bool) {
	fields := strings.Fields(line)
	if len(fields) != 2 || !ledgerKinds[fields[1]] {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, fields[0])
	return t, err == nil
}

// chargeDamaged returns the ledger with every damaged completed line replaced
// by "<at> recovered" lines, the reservations in file order and one Repair
// per damaged line. Valid and blank lines are kept byte for byte; blank lines
// cost nothing, as before.
//
// A damaged line of b bytes with k embedded timestamps is charged
// max(ceil(b/minRecordLen), k) times, so a merged line counts both requests.
// It is charged at the latest of the next valid record (append order bounds
// every request the line hid) and its embedded timestamps. It is charged at
// now instead when nothing bounds it: no valid record follows, the previous
// valid record is later than the next one (the clock stepped back), or the
// time would be in the future. A request is thus never counted earlier than it
// was sent, and damage older than the window costs nothing now.
func chargeDamaged(lines []string, now time.Time) (string, []time.Time, []Repair) {
	times := make([]time.Time, len(lines))
	valid := make([]bool, len(lines))
	for i, s := range lines {
		times[i], valid[i] = parseRecord(s)
	}
	var (
		out     strings.Builder
		sent    []time.Time
		repairs []Repair
	)
	for i, s := range lines {
		if valid[i] {
			out.WriteString(s)
			sent = append(sent, times[i])
			continue
		}
		if strings.TrimSpace(s) == "" {
			out.WriteString(s)
			continue
		}
		at := now
		if next, ok := nearestValid(times, valid, i, 1); ok {
			if prev, ok := nearestValid(times, valid, i, -1); !ok || !prev.After(next) {
				at = next
			}
		}
		for _, m := range embeddedTS.FindAllString(s, -1) {
			if t, err := time.Parse(time.RFC3339Nano, m); err == nil && t.After(at) {
				at = t
			}
		}
		if at.After(now) {
			at = now
		}
		at = at.UTC()
		n := hiddenRecords(s)
		for k := 0; k < n; k++ {
			out.WriteString(at.Format(time.RFC3339Nano) + " recovered\n")
			sent = append(sent, at)
		}
		repairs = append(repairs, Repair{Kind: RepairDamagedLine, Line: i + 1, Bytes: len(s), Charged: n, At: at})
	}
	return out.String(), sent, repairs
}

// nearestValid returns the time of the closest valid record from i in
// direction dir (+1 forward, -1 backward).
func nearestValid(times []time.Time, valid []bool, i, dir int) (time.Time, bool) {
	for j := i + dir; j >= 0 && j < len(valid); j += dir {
		if valid[j] {
			return times[j], true
		}
	}
	return time.Time{}, false
}

// rewriteLedger preserves the file as found in a .corrupt-* archive (file and
// directory entry synced), then replaces the ledger with repaired through a
// synced temporary file with the ledger's mode, a rename and a directory sync.
// Every failure before the rename leaves the ledger as found (a crash may leave
// a stray .rewrite-* file); after it, either version may survive a crash, and
// both charge every request.
func rewriteLedger(path, found, repaired string) (string, error) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("myfxbook: repair ledger: %w", err)
	}
	archive, err := writeSynced(dir, base+".corrupt-*", found, 0o600)
	if err != nil {
		return "", fmt.Errorf("myfxbook: preserve damaged ledger: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return "", fmt.Errorf("myfxbook: preserve damaged ledger: sync directory: %w", err)
	}
	tmp, err := writeSynced(dir, base+".rewrite-*", repaired, fi.Mode().Perm())
	if err != nil {
		return "", fmt.Errorf("myfxbook: rewrite ledger: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("myfxbook: rewrite ledger: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return "", fmt.Errorf("myfxbook: rewrite ledger: sync directory: %w", err)
	}
	return archive, nil
}

// writeSynced writes content to a new file in dir with the given mode and
// syncs it. On failure the file is removed.
func writeSynced(dir, pattern, content string, perm os.FileMode) (string, error) {
	t, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	werr := t.Chmod(perm)
	if werr == nil {
		_, werr = io.WriteString(t, content)
	}
	if werr == nil {
		werr = t.Sync()
	}
	if err := errors.Join(werr, t.Close()); err != nil {
		os.Remove(t.Name())
		return "", err
	}
	return t.Name(), nil
}

// Preserve damaged bytes (data and directory entry) before touching the
// journal. Write and sync the replacement before truncating: an interrupted
// repair may over-count, but cannot remove a request from the intact prefix.
// It returns the backup's path ("" when the tail was not damaged).
func repairLedgerTail(f *os.File, path string, offset int64, tail, replacement string, damaged bool) (string, error) {
	var name string
	if damaged {
		backup, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".torn-*")
		if err != nil {
			return "", fmt.Errorf("myfxbook: preserve torn ledger tail: %w", err)
		}
		name = backup.Name()
		_, writeErr := io.WriteString(backup, tail)
		if writeErr == nil {
			writeErr = backup.Sync()
		}
		closeErr := backup.Close()
		if writeErr != nil {
			return "", fmt.Errorf("myfxbook: preserve torn ledger tail: %w", writeErr)
		}
		if closeErr != nil {
			return "", fmt.Errorf("myfxbook: preserve torn ledger tail: %w", closeErr)
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return "", fmt.Errorf("myfxbook: preserve torn ledger tail: sync directory: %w", err)
		}
	}
	if _, err := f.WriteAt([]byte(replacement), offset); err != nil {
		return "", fmt.Errorf("myfxbook: repair ledger tail: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("myfxbook: sync repaired ledger tail: %w", err)
	}
	if err := f.Truncate(offset + int64(len(replacement))); err != nil {
		return "", fmt.Errorf("myfxbook: truncate ledger tail: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("myfxbook: sync truncated ledger tail: %w", err)
	}
	return name, nil
}

func (l *Ledger) prune(now time.Time) {
	cut := now.Add(-l.Window)
	i := 0
	for i < len(l.sent) && !l.sent[i].After(cut) {
		i++
	}
	l.sent = l.sent[i:]
}

// Reserve records a request about to be sent. It returns ErrBudget when the
// allowance is used up, and an error matching ErrLedger when the entry could
// not be written and fsynced; only a nil return allows sending, so a crash
// cannot under-count. After a write or sync failure no later entry is
// appended until reopen has repaired the file: a failed write may have left a
// partial record, and appending to it would merge two lines. Every Reserve
// retries that repair, so the ledger heals once the fault clears.
func (l *Ledger) Reserve(kind string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		if err := l.reopen(); err != nil {
			return fmt.Errorf("%w (reopen: %v)", l.err, err) // l.err matches ErrLedger
		}
	}
	now := l.now().UTC()
	l.prune(now)
	if l.Budget > 0 && len(l.sent) >= l.Budget {
		return ErrBudget
	}
	if l.f != nil {
		if _, err := fmt.Fprintf(l.f, "%s %s\n", now.Format(time.RFC3339Nano), kind); err != nil {
			l.err = ledgerFault{fmt.Errorf("myfxbook: ledger write: %w", err)}
			return l.err
		}
		if err := l.f.Sync(); err != nil {
			l.err = ledgerFault{fmt.Errorf("myfxbook: ledger sync: %w", err)}
			return l.err
		}
	}
	l.sent = append(l.sent, now)
	return nil
}

// Used returns the requests counted in the current window and the remainder
// (-1 when unlimited).
func (l *Ledger) Used() (used, remaining int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(l.now().UTC())
	if l.Budget <= 0 {
		return len(l.sent), -1
	}
	return len(l.sent), l.Budget - len(l.sent)
}

// Close closes the file.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// syncDir makes new directory entries (the torn-tail backup, the damaged-line
// archive, the rewritten or newly created ledger) durable. Directory fsync is unsupported on
// Windows. A variable so tests can observe the call and inject a failure.
var syncDir = func(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
