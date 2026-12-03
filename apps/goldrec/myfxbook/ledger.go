package myfxbook

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrBudget means sending another request would exceed the 24 h allowance.
var ErrBudget = errors.New("myfxbook: request budget for the last 24h is used up")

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
	sent []time.Time // ascending
	now  func() time.Time
	err  error // write/sync failure makes the journal unsafe until reopened
}

// OpenLedger loads (or creates) the ledger file at path. An empty path keeps
// the ledger in memory only (tests, replay).
func OpenLedger(path string, budget int) (*Ledger, error) {
	l := &Ledger{Budget: budget, Window: 24 * time.Hour, path: path, now: time.Now}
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
	if err := l.load(f, path); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	l.f = f
	return l, nil
}

// load fails closed on read errors and malformed completed records. Only an
// unterminated final record can be recovered. An ambiguous timestamp costs one
// request at recovery time, so a crash never restores request allowance.
func (l *Ledger) load(f *os.File, path string) error {
	r := bufio.NewReader(f)
	var offset int64
	for lineNo := 1; ; lineNo++ {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("myfxbook: ledger read: %w", err)
		}
		if line == "" && err == io.EOF {
			return nil
		}
		fields := strings.Fields(line)
		var t time.Time
		var parseErr error
		if len(fields) > 0 {
			t, parseErr = time.Parse(time.RFC3339Nano, fields[0])
		} else if err == io.EOF {
			parseErr = fmt.Errorf("blank unterminated ledger record")
		}
		if err == io.EOF {
			replacement := line + "\n"
			if parseErr != nil {
				t = l.now().UTC()
				replacement = t.Format(time.RFC3339Nano) + " recovered\n"
			}
			if err := repairLedgerTail(f, path, offset, line, replacement, parseErr != nil); err != nil {
				return err
			}
		} else if parseErr != nil {
			return fmt.Errorf("myfxbook: invalid completed ledger record at line %d: %w", lineNo, parseErr)
		}
		if len(fields) > 0 || parseErr != nil {
			l.sent = append(l.sent, t)
		}
		if err == io.EOF {
			return nil
		}
		offset += int64(len(line))
	}
}

// Preserve damaged bytes (data and directory entry) before touching the
// journal. Write and sync the replacement before truncating: an interrupted
// repair may over-count, but cannot remove a request from the intact prefix.
func repairLedgerTail(f *os.File, path string, offset int64, tail, replacement string, damaged bool) error {
	if damaged {
		backup, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".torn-*")
		if err != nil {
			return fmt.Errorf("myfxbook: preserve torn ledger tail: %w", err)
		}
		_, writeErr := io.WriteString(backup, tail)
		if writeErr == nil {
			writeErr = backup.Sync()
		}
		closeErr := backup.Close()
		if writeErr != nil {
			return fmt.Errorf("myfxbook: preserve torn ledger tail: %w", writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("myfxbook: preserve torn ledger tail: %w", closeErr)
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return fmt.Errorf("myfxbook: preserve torn ledger tail: sync directory: %w", err)
		}
	}
	if _, err := f.WriteAt([]byte(replacement), offset); err != nil {
		return fmt.Errorf("myfxbook: repair ledger tail: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("myfxbook: sync repaired ledger tail: %w", err)
	}
	if err := f.Truncate(offset + int64(len(replacement))); err != nil {
		return fmt.Errorf("myfxbook: truncate ledger tail: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("myfxbook: sync truncated ledger tail: %w", err)
	}
	return nil
}

func (l *Ledger) prune(now time.Time) {
	cut := now.Add(-l.Window)
	i := 0
	for i < len(l.sent) && !l.sent[i].After(cut) {
		i++
	}
	l.sent = l.sent[i:]
}

// Reserve records a request about to be sent, or returns ErrBudget. The entry
// is written and fsynced before returning, so a crash cannot under-count.
func (l *Ledger) Reserve(kind string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return l.err
	}
	now := l.now().UTC()
	l.prune(now)
	if l.Budget > 0 && len(l.sent) >= l.Budget {
		return ErrBudget
	}
	if l.f != nil {
		if _, err := fmt.Fprintf(l.f, "%s %s\n", now.Format(time.RFC3339Nano), kind); err != nil {
			l.err = fmt.Errorf("myfxbook: ledger write: %w", err)
			return l.err
		}
		if err := l.f.Sync(); err != nil {
			l.err = fmt.Errorf("myfxbook: ledger sync: %w", err)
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

// syncDir makes new directory entries (the torn-tail backup) durable. Directory
// fsync is unsupported on Windows. A variable so tests can observe the call
// and inject a failure.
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
