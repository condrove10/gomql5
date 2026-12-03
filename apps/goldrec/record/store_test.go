package record

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreRecoversTornTailBeforeAppending(t *testing.T) {
	for _, c := range []struct {
		name, complete, tail string
		validTail            bool
	}{
		{"first record torn", "", `{"kind":"run_start"`, false},
		{"after complete record", "{\"old\":1}\n", `{"new":`, false},
		{"tail larger than scan block", "{\"old\":1}\n", strings.Repeat("x", 130000), false},
		{"clean file", "{\"old\":1}\n", "", false},
		{"valid unterminated object", "{\"old\":1}\n", `{"kept":true}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "events.jsonl")
			if err := os.WriteFile(path, []byte(c.complete+c.tail), 0o644); err != nil {
				t.Fatal(err)
			}
			st, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.AppendSync("events", map[string]int{"new": 2}); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := c.complete
			if c.validTail {
				want += c.tail + "\n"
			}
			want += "{\"new\":2}\n"
			if string(got) != want {
				t.Fatalf("stream=%q, want %q", got, want)
			}
			files, err := filepath.Glob(filepath.Join(dir, "events.jsonl.torn-*"))
			if err != nil {
				t.Fatal(err)
			}
			if c.tail == "" || c.validTail {
				if len(files) != 0 {
					t.Fatalf("clean stream made tail archives: %v", files)
				}
				return
			}
			if len(files) != 1 {
				t.Fatalf("tail archives=%v", files)
			}
			archived, err := os.ReadFile(files[0])
			if err != nil || string(archived) != c.tail {
				t.Fatalf("tail not preserved: %q, %v", archived, err)
			}
		})
	}
}
