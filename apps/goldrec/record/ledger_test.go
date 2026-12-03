package record

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/condrove10/gomql5/apps/goldrec/myfxbook"
)

// scriptedSource returns one scripted round per poll (a list of attempt
// statuses); after the script it repeats the last round.
type scriptedSource struct{ rounds [][]string }

func (s *scriptedSource) Fetch(context.Context) ([]myfxbook.Attempt, *myfxbook.Response) {
	round := s.rounds[0]
	if len(s.rounds) > 1 {
		s.rounds = s.rounds[1:]
	}
	now := time.Now().UTC()
	var atts []myfxbook.Attempt
	for _, st := range round {
		a := myfxbook.Attempt{Method: "outlook", Start: now, End: now, Status: st}
		if st == myfxbook.StatusLedger {
			a.Message = "myfxbook: ledger write: write ledger.log: file too large"
		}
		atts = append(atts, a)
	}
	return atts, nil
}

func ledgerKinds(t *testing.T, dir string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range readLines(t, filepath.Join(dir, "events.jsonl")) {
		if k := e["kind"].(string); strings.HasPrefix(k, "ledger_") {
			out = append(out, e)
		}
	}
	return out
}

func kindsOf(evs []map[string]any) string {
	var k []string
	for _, e := range evs {
		k = append(k, e["kind"].(string))
	}
	return strings.Join(k, ",")
}

// newLedgerRecorder returns a recorder on rounds whose clock advances by step
// on every poll.
func newLedgerRecorder(t *testing.T, step time.Duration, rounds ...[]string) (*Recorder, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	r, err := New(Config{Store: st, Log: quiet(), Source: &scriptedSource{rounds}, Interval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC).Add(-step)
	r.now = func() time.Time { clock = clock.Add(step); return clock }
	return r, dir
}

func statusFile(t *testing.T, r *Recorder, dir string) map[string]any {
	t.Helper()
	if err := r.writeStatus(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

var (
	ledgerFail = []string{myfxbook.StatusLedger}
	throttled  = []string{myfxbook.StatusLoginThrottled}
	reached    = []string{myfxbook.StatusHTTP}
	loginOK    = []string{myfxbook.StatusOK, myfxbook.StatusLedger} // login sent, outlook refused
)

// A transient ledger fault: one ledger_error event, status.json shows it until
// a poll reaches the ledger again, then one ledger_recovered event. Attempts
// that never reach the ledger change nothing.
func TestLedgerErrorRecoversWithoutStopping(t *testing.T) {
	r, dir := newLedgerRecorder(t, time.Minute, ledgerFail, loginOK, throttled, reached, reached)
	for i := 1; i <= 3; i++ {
		if err := r.PollOnce(context.Background()); err != nil {
			t.Fatalf("poll %d: %v", i, err)
		}
		if s := statusFile(t, r, dir); !strings.Contains(fmt.Sprint(s["ledger_error"]), "file too large") {
			t.Fatalf("poll %d: status.json ledger_error = %v", i, s["ledger_error"])
		}
	}
	for i := 4; i <= 5; i++ {
		if err := r.PollOnce(context.Background()); err != nil {
			t.Fatalf("poll %d: %v", i, err)
		}
	}
	if s := statusFile(t, r, dir); s["ledger_error"] != nil {
		t.Fatalf("ledger_error not cleared: %v", s["ledger_error"])
	}
	evs := ledgerKinds(t, dir)
	if kindsOf(evs) != "ledger_error,ledger_recovered" {
		t.Fatalf("events %s", kindsOf(evs))
	}
	if !strings.Contains(evs[0]["message"].(string), "file too large") || evs[1]["failed_polls"] != 2.0 ||
		evs[1]["since"] != "2026-12-03T12:00:00Z" {
		t.Fatalf("event fields: %v / %v", evs[0], evs[1])
	}
}

// Escalation: the recorder stops on the 3rd consecutive refused poll, well
// within 5 minutes.
func TestLedgerErrorStopsAfterThreePolls(t *testing.T) {
	r, dir := newLedgerRecorder(t, time.Second, ledgerFail)
	for i := 1; i <= maxLedgerFailedPolls; i++ {
		err := r.PollOnce(context.Background())
		if (err != nil) != (i == maxLedgerFailedPolls) {
			t.Fatalf("poll %d: err=%v", i, err)
		}
		if err != nil && !strings.Contains(err.Error(), "request ledger unusable for 3 polls over 2s: myfxbook: ledger write") {
			t.Fatalf("poll %d: %v", i, err)
		}
	}
	if got := kindsOf(ledgerKinds(t, dir)); got != "ledger_error" {
		t.Fatalf("events %s", got)
	}
}

// Escalation: with a long interval, the recorder stops once the ledger has
// been unusable for 5 minutes, before the 3rd poll.
func TestLedgerErrorStopsAfterFiveMinutes(t *testing.T) {
	r, _ := newLedgerRecorder(t, maxLedgerOutage-time.Second, ledgerFail)
	if err := r.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.PollOnce(context.Background()); err != nil {
		t.Fatalf("stopped after 4m59s: %v", err)
	}
	r, _ = newLedgerRecorder(t, maxLedgerOutage, ledgerFail)
	if err := r.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := r.PollOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "request ledger unusable for 2 polls over 5m0s") {
		t.Fatalf("2nd poll 5 min after the first failure: %v", err)
	}
}

// A poll that reaches the ledger resets both counts.
func TestLedgerRecoveryResetsEscalation(t *testing.T) {
	r, dir := newLedgerRecorder(t, 2*time.Minute, ledgerFail, ledgerFail, reached, ledgerFail, ledgerFail)
	for i := 1; i <= 5; i++ {
		if err := r.PollOnce(context.Background()); err != nil {
			t.Fatalf("poll %d: %v", i, err)
		}
	}
	if got := kindsOf(ledgerKinds(t, dir)); got != "ledger_error,ledger_recovered,ledger_error" {
		t.Fatalf("events %s", got)
	}
}

// The escalation stops Run with the error (goldrec exits 1 on it), recorded
// in run_stop.
func TestPersistentLedgerErrorStopsRun(t *testing.T) {
	r, dir := newLedgerRecorder(t, time.Millisecond, ledgerFail)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := r.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "request ledger unusable for 3 polls") {
		t.Fatalf("Run: %v", err)
	}
	evs := readLines(t, filepath.Join(dir, "events.jsonl"))
	last := evs[len(evs)-1]
	if last["kind"] != "run_stop" || !strings.Contains(last["error"].(string), "request ledger unusable") {
		t.Fatalf("last event %v", last)
	}
	if n := len(readLines(t, filepath.Join(dir, "attempts.jsonl"))); n != maxLedgerFailedPolls {
		t.Fatalf("attempts recorded: %d", n)
	}
}
