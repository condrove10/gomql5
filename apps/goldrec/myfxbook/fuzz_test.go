package myfxbook

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzParseNormalize: arbitrary bodies never panic, and every value that
// Normalize reports as supplied is finite decimal text that occurs in the
// body (it is never invented, rounded or zero-filled). A record with a
// missing/null/invalid flag is quarantined.
func FuzzParseNormalize(f *testing.F) {
	for _, n := range []string{"synthetic-outlook-ok.json", "synthetic-outlook-quirks.json", "synthetic-outlook-changed.json",
		"captured-2026-11-04-outlook-invalid-session.json"} {
		b, err := os.ReadFile(filepath.Join("testdata", n))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(`{"error":false,"symbols":[{"name":"XAUUSD","longVolume":"Infinity","shortVolume":"-0","longPositions":1e300}]}`))
	f.Add([]byte(`{"error":null}`))
	f.Add([]byte(`{"error":false} garbage`))
	f.Add([]byte(`{"error":false,"symbols":[{"name":"XAUUSD","longPercentage":1e308,"shortPercentage":1e308,"longVolume":1e308,"shortVolume":1e308,"longPositions":1e-1000000000}]}`))
	// Forms strconv.ParseFloat accepts but a JSON decimal does not.
	for _, v := range []string{`"+5"`, `".5"`, `"0x1p3"`, `"1_0"`} {
		f.Add([]byte(`{"error":false,"symbols":[{"name":"XAUUSD","longVolume":` + v + `}]}`))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		r, err := Parse(body)
		if err != nil {
			return
		}
		for _, s := range r.Symbols {
			n := Normalize(s)
			if _, err := json.Marshal(n); err != nil {
				t.Fatalf("normalized record cannot be persisted: %v", err)
			}
			check := func(field string, v *string) {
				if v == nil {
					return
				}
				x, err := strconv.ParseFloat(*v, 64)
				if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || !json.Valid([]byte(*v)) {
					t.Fatalf("%s: non-finite/non-decimal value %q accepted", field, *v)
				}
				if !strings.Contains(string(body), *v) && !strings.Contains(string(s.Fields[field]), *v) {
					t.Fatalf("%s: value %q not present in the input", field, *v)
				}
			}
			for _, fld := range append(append([]string{}, decimalFields...), countFields...) {
				check(fld, *n.Supplied.slot(fld))
			}
			for _, q := range n.Quality {
				if (strings.HasPrefix(q, "missing:") || strings.HasPrefix(q, "null:") || strings.HasPrefix(q, "invalid:")) && !n.Quarantined {
					t.Fatalf("flag %s without quarantine", q)
				}
			}
			for _, d := range []*float64{n.Derived.LongVolumeShare, n.Derived.LongCountShare} {
				if d != nil && (math.IsNaN(*d) || math.IsInf(*d, 0)) {
					t.Fatalf("derived share %v", *d)
				}
			}
		}
	})
}

// FuzzLedgerFile: a corrupted ledger never panics, and OpenLedger either
// fails closed or repairs the file without losing a request:
//   - it fails exactly when a completed (newline-terminated) record does not
//     start with an RFC 3339 timestamp, and then leaves the file byte-identical;
//   - on success it counts every non-blank completed record plus a non-empty
//     unterminated tail (a damaged tail is charged as one "recovered" entry
//     and preserved in a .torn-* backup), keeps the completed prefix intact,
//     and leaves the file empty or ending in a newline;
//   - the repair is idempotent: reopening counts the same, changes no byte
//     and creates no new backup.
func FuzzLedgerFile(f *testing.F) {
	f.Add([]byte("2026-11-04T10:00:00Z outlook\n2026-11-04T10:01:00Z login\n"))
	f.Add([]byte("garbage\n\n   \n2026-11-0"))
	f.Add([]byte{0xff, 0xfe, '\n'})
	f.Add([]byte(""))
	f.Add([]byte("2026-11-04T10:00:00Z outlook\n2026-11-04T10:01:00Z login")) // valid tail
	f.Add([]byte("2026-11-04T10:00:00Z outlook\n\n2026-11-04T10:01"))         // torn tail
	f.Add([]byte("2026-11-04T10:00:00Z outlook\n \t"))                        // blank tail
	f.Add([]byte("2026-11-04T10:00:00Z outlook\r\n\v\n2026-11-04T10:01:00Z")) // CRLF, blank line
	f.Add([]byte("2026-11-04T10:00:00Z outlook\nbad\n2026-11-04T10:01:00Z x\n"))
	f.Fuzz(func(t *testing.T, content []byte) {
		dir := t.TempDir()
		p := filepath.Join(dir, "ledger.log")
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatal(err)
		}
		lines := strings.SplitAfter(string(content), "\n")
		tail := lines[len(lines)-1] // "" when content ends in a newline
		prefix := string(content[:len(content)-len(tail)])
		want, invalid := 0, false
		for _, line := range lines[:len(lines)-1] {
			if fields := strings.Fields(line); len(fields) > 0 {
				want++
				if _, err := time.Parse(time.RFC3339Nano, fields[0]); err != nil {
					invalid = true
				}
			}
		}
		tailValid := false
		if fields := strings.Fields(tail); len(fields) > 0 {
			_, err := time.Parse(time.RFC3339Nano, fields[0])
			tailValid = err == nil
		}
		if tail != "" {
			want++ // a damaged tail is charged as one recovered request
		}
		backups := func() int {
			m, err := filepath.Glob(p + ".torn-*")
			if err != nil {
				t.Fatal(err)
			}
			return len(m)
		}
		// open returns the number of entries loaded (before any window pruning)
		// and the file bytes after OpenLedger.
		open := func() (int, []byte, error) {
			l, err := OpenLedger(p, 10)
			n := 0
			if err == nil {
				n = len(l.sent)
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
			}
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Fatal(rerr)
			}
			return n, b, err
		}

		n, after, err := open()
		if invalid {
			if err == nil {
				t.Fatalf("invalid completed record loaded (%d entries)", n)
			}
			if string(after) != string(content) || backups() != 0 {
				t.Fatalf("failed open modified the ledger: %q -> %q", content, after)
			}
			return
		}
		if err != nil {
			t.Fatalf("valid completed records rejected: %v", err)
		}
		if n != want {
			t.Fatalf("loaded %d entries, want %d", n, want)
		}
		if len(after) > 0 && after[len(after)-1] != '\n' {
			t.Fatalf("repaired ledger does not end in a newline: %q", after)
		}
		if !strings.HasPrefix(string(after), prefix) {
			t.Fatalf("repair changed the completed prefix: %q -> %q", content, after)
		}
		// A valid tail is finished in place; a damaged one is replaced by one
		// recovered entry, with its bytes preserved in a backup.
		rest := string(after[len(prefix):])
		torn, err := filepath.Glob(p + ".torn-*")
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case tail == "":
			if rest != "" || len(torn) != 0 {
				t.Fatalf("complete ledger changed: %q -> %q, backups %v", content, after, torn)
			}
		case tailValid:
			if rest != tail+"\n" || len(torn) != 0 {
				t.Fatalf("valid tail %q repaired as %q, backups %v", tail, rest, torn)
			}
		default:
			fields := strings.Fields(rest)
			if len(fields) != 2 || fields[1] != "recovered" || !strings.HasSuffix(rest, " recovered\n") || strings.Count(rest, "\n") != 1 {
				t.Fatalf("damaged tail %q repaired as %q", tail, rest)
			}
			if _, err := time.Parse(time.RFC3339Nano, fields[0]); err != nil {
				t.Fatalf("recovered entry has no timestamp: %q", rest)
			}
			if len(torn) != 1 {
				t.Fatalf("damaged tail %q: want one backup, got %v", tail, torn)
			}
			if b, err := os.ReadFile(torn[0]); err != nil || string(b) != tail {
				t.Fatalf("backup holds %q, want %q (%v)", b, tail, err)
			}
		}
		nb := len(torn)

		n2, again, err := open()
		if err != nil {
			t.Fatalf("reopening a repaired ledger: %v", err)
		}
		if n2 != n || string(again) != string(after) || backups() != nb {
			t.Fatalf("repair not idempotent: %d -> %d entries, %d -> %d backups, %q -> %q", n, n2, nb, backups(), after, again)
		}
	})
}
