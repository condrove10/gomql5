package myfxbook

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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

// FuzzLedgerFile: a corrupted ledger never panics and never stops startup.
// OpenLedger repairs the file without losing a request:
//   - every completed line that is not exactly one record (a damaged line) is
//     charged at least once, and the file as found is preserved byte for byte
//     in a single .corrupt-* archive; a clean ledger gets no archive;
//   - a non-empty unterminated tail is charged at least once: finished in
//     place when it is a record, otherwise replaced by "recovered" entries
//     (charged like a damaged line) and preserved in a .torn-* backup;
//   - afterwards the file holds only records and blank lines, ends in a
//     newline, keeps every valid record in order, and its records are exactly
//     the entries counted; no temporary rewrite file is left;
//   - the count is bounded: a damaged line or tail of b bytes costs at most
//     b/20 + 1 (a timestamp is at least 20 bytes);
//   - the repair is idempotent: reopening counts the same, changes no byte,
//     creates no new backup and reports no repair.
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
	f.Add([]byte("2026-12-02T22:20:11.096273136Z login\n2026-12-02T22:22026-12-02T22:20:17.204857321Z login\n2026-12-02T22:20:17.231103327Z login\n"))
	f.Add([]byte("2026-12-02T22:21:01Z login\n2026-12-02T22:21:01.7Z lo2026-12-02T22:21:02Z login\n"))
	f.Add([]byte("2026-12-02T22:20:46Z login\n" + strings.Repeat("\x00", 35) + "\n2026-12-02T22:20:47Z login\n"))
	f.Add([]byte("2026-12-02T22:20:46Z login\n" + strings.Repeat("\x00", 54))) // zeroed through EOF
	f.Fuzz(func(t *testing.T, content []byte) {
		dir := t.TempDir()
		p := filepath.Join(dir, "ledger.log")
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatal(err)
		}
		lines := strings.SplitAfter(string(content), "\n")
		tail := lines[len(lines)-1] // "" when content ends in a newline
		var validLines []string
		damaged, maxCount := 0, 0
		for _, line := range lines[:len(lines)-1] {
			switch _, ok := parseRecord(line); {
			case ok:
				validLines = append(validLines, line)
				maxCount++
			case strings.TrimSpace(line) != "":
				damaged++
				maxCount += len(line)/20 + 1
			}
		}
		_, tailValid := parseRecord(tail)
		if tail != "" {
			if tailValid {
				maxCount++
				validLines = append(validLines, tail+"\n")
			} else {
				maxCount += len(tail)/20 + 1
			}
		}
		minCount := len(validLines) + damaged
		if tail != "" && !tailValid {
			minCount++
		}
		count := func(pattern string) []string {
			m, err := filepath.Glob(p + pattern)
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		// open returns the number of entries loaded (before any window pruning),
		// the repairs and the file bytes after OpenLedger.
		open := func() (int, []Repair, []byte) {
			l, err := OpenLedger(p, 10)
			if err != nil {
				t.Fatalf("damaged ledger refused: %v", err)
			}
			n, rs := len(l.sent), l.Repairs()
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			return n, rs, b
		}

		n, repairs, after := open()
		if n < minCount || n > maxCount {
			t.Fatalf("loaded %d entries, want %d..%d", n, minCount, maxCount)
		}
		if len(after) > 0 && after[len(after)-1] != '\n' {
			t.Fatalf("repaired ledger does not end in a newline: %q", after)
		}
		records, next := 0, 0
		for _, line := range strings.SplitAfter(string(after), "\n") {
			if line == "" {
				continue
			}
			if _, ok := parseRecord(line); ok {
				records++
				if next < len(validLines) && line == validLines[next] {
					next++
				}
			} else if strings.TrimSpace(line) != "" {
				t.Fatalf("repaired ledger keeps a damaged line %q", line)
			}
		}
		if next != len(validLines) {
			t.Fatalf("repair lost or reordered a valid record: %q -> %q", content, after)
		}
		if records != n {
			t.Fatalf("file holds %d records, %d were counted", records, n)
		}
		if stray := count(".rewrite-*"); len(stray) != 0 {
			t.Fatalf("temporary rewrite left behind: %v", stray)
		}
		corrupt := count(".corrupt-*")
		if damaged == 0 {
			if len(corrupt) != 0 {
				t.Fatalf("clean completed lines archived: %v", corrupt)
			}
		} else if len(corrupt) != 1 {
			t.Fatalf("%d damaged lines: want one archive, got %v", damaged, corrupt)
		} else if b, err := os.ReadFile(corrupt[0]); err != nil || string(b) != string(content) {
			t.Fatalf("archive holds %q, want the file as found %q (%v)", b, content, err)
		}
		if damaged == 0 && !strings.HasPrefix(string(after), string(content[:len(content)-len(tail)])) {
			t.Fatalf("repair changed the completed prefix: %q -> %q", content, after)
		}
		torn := count(".torn-*")
		if tail != "" && !tailValid {
			if len(torn) != 1 {
				t.Fatalf("damaged tail %q: want one backup, got %v", tail, torn)
			}
			if b, err := os.ReadFile(torn[0]); err != nil || string(b) != tail {
				t.Fatalf("backup holds %q, want %q (%v)", b, tail, err)
			}
		} else if len(torn) != 0 {
			t.Fatalf("tail %q needed no backup, got %v", tail, torn)
		}
		wantRepairs := damaged
		if tail != "" && !tailValid {
			wantRepairs++
		}
		if len(repairs) != wantRepairs {
			t.Fatalf("repairs=%+v, want %d", repairs, wantRepairs)
		}

		n2, repairs2, again := open()
		if n2 != n || string(again) != string(after) || len(repairs2) != 0 ||
			len(count(".torn-*")) != len(torn) || len(count(".corrupt-*")) != len(corrupt) {
			t.Fatalf("repair not idempotent: %d -> %d entries, repairs %+v, %q -> %q", n, n2, repairs2, after, again)
		}
	})
}
