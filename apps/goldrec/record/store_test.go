package record

import (
	"errors"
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

func TestStoreSyncsTornTailArchiveDirectoryBeforeTruncating(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	const content = "{\"old\":1}\n{\"new\":"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	var synced []string
	syncDir = func(d string) error {
		synced = append(synced, d)
		archives, _ := filepath.Glob(path + ".torn-*")
		b, _ := os.ReadFile(path)
		if len(archives) != 1 || string(b) != content {
			t.Errorf("directory sync after the stream changed: archives=%v stream=%q", archives, b)
		}
		return orig(d)
	}
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendSync("events", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("synced dirs=%v, want [%s]", synced, dir)
	}

	// A failed directory sync stops the recovery with the stream untouched.
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("dir sync failed")
	syncDir = func(string) error { return boom }
	st, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AppendSync("events", map[string]int{"n": 2}); !errors.Is(err, boom) {
		t.Fatalf("AppendSync err=%v, want %v", err, boom)
	}
	if b, _ := os.ReadFile(path); string(b) != content {
		t.Fatalf("stream changed after failed directory sync: %q", b)
	}
}
