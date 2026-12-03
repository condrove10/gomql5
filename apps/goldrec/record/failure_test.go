package record

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/condrove10/gomql5/mt5"
)

func TestMandatoryStoreFailuresStopRecorder(t *testing.T) {
	for _, path := range []string{"events.jsonl", "status.json"} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, path), 0o755); err != nil {
				t.Fatal(err)
			}
			st, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			r, err := New(Config{Store: st, Log: quiet(), Source: &Replay{Files: []string{fixtures + "synthetic-outlook-ok.json"}}, SourceMode: "replay", Interval: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := r.Run(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("want storage failure before deadline, got %v", err)
			}
		})
	}
}

func TestQualityEventFailurePropagatesFromPoll(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "events.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r, err := New(Config{Store: st, Log: quiet(), Source: &Replay{Files: []string{fixtures + "synthetic-outlook-ok.json"}}, SourceMode: "replay", ProviderSymbol: "ABSENT", Interval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PollOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "event quality") {
		t.Fatalf("quality event failure lost: %v", err)
	}
}

func TestHealthEventFailureStopsRecorder(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "tok", Logger: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	r, err := New(Config{Store: st, Log: quiet(), Server: srv, HealthEvery: 10 * time.Millisecond, FlushEvery: time.Hour, StatusEvery: time.Hour, ResyncQuiet: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	f := &fakeAccount{}
	f.set(7, "Broker-Live", true)
	ea, sub := f.dial(t, srv)
	defer ea.Close()
	recvOrFail(t, sub)
	// The initial events succeeded. Break only the event stream, then provoke
	// a new account event in the background health goroutine.
	st.mu.Lock()
	err = st.f["events"].f.Close()
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	f.set(8, "Broker-Live", true)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "event account") || ctx.Err() != nil {
			t.Fatalf("background health failure lost: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("health event failure did not stop Run")
	}
}
