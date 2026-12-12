// Command goldrec records Myfxbook XAUUSD aggregate positioning and broker
// gold ticks (from a GoBridge EA) side by side, as append-only JSON Lines.
// It does not trade and has no order code path.
//
// The EA reaches goldrec over NATS by default (both connect to -nats-url);
// -transport direct, where the EA dials -listen, stays supported as an
// opt-in.
//
//	MYFXBOOK_EMAIL=… MYFXBOOK_PASSWORD=… NATS_GO_PASS=… \
//	  go run ./apps/goldrec -source api -interval 60s -budget 2880 -nats-url nats://127.0.0.1:4222
//
//	# no vendor access: labelled replay of synthetic fixtures + live broker ticks
//	NATS_GO_PASS=… go run ./apps/goldrec -source replay -interval 15s
//
//	# direct opt-in
//	GOBRIDGE_TOKEN=… go run ./apps/goldrec -transport direct -listen :7788
//
// See docs/goldrec.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/apps/goldrec/myfxbook"
	"github.com/condrove10/gomql5/apps/goldrec/record"
	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/natsbridge"
)

func main() {
	// One stdout log for the run and for its fatal error, so a reader of
	// stdout alone sees why goldrec exited.
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(log); err != nil {
		log.Error("goldrec failed", "err", err)
		os.Exit(1)
	}
}

// run returns before main exits so storage and ledger cleanup also run on errors.
func run(log *slog.Logger) (runErr error) {
	out := flag.String("out", "goldrec-data", "data directory")
	source := flag.String("source", "api", "positioning source: api | replay | none")
	replay := flag.String("replay", "apps/goldrec/myfxbook/testdata/synthetic-outlook-ok.json,apps/goldrec/myfxbook/testdata/synthetic-outlook-changed.json",
		"comma-separated response files for -source replay (synthetic fixtures by default)")
	interval := flag.Duration("interval", 60*time.Second, "positioning poll interval")
	budget := flag.Int("budget", 100, "vendor requests allowed per rolling 24h (100 free / 2880 paid per the docs; verify)")
	ledger := flag.String("ledger", "", "request ledger file (default <out>/ledger.log)")
	entitlement := flag.String("entitlement", "unknown", "declared entitlement written on records (unknown|free|paid)")
	providerSym := flag.String("provider-symbol", "XAUUSD", "symbol name in the Myfxbook response")
	transport := flag.String("transport", "nats", "how the GoBridge EA reaches goldrec: nats (default: both connect to -nats-url) or direct (opt-in: the EA dials -listen with GOBRIDGE_TOKEN). "+
		"With nats, run one controlling Go process per NATS server: another one starting clears goldrec's tick subscriptions on every node")
	natsURL := flag.String("nats-url", nats.DefaultURL, "with -transport nats: NATS server (user NATS_GO_USER, default go, password NATS_GO_PASS; empty: no prices)")
	listen := flag.String("listen", ":7788", "with -transport direct only: address the GoBridge EA dials (empty: no prices); setting it with -transport nats is a usage error")
	brokerSym := flag.String("broker-symbol", "XAUUSD", "broker symbol to record (gold: XAUUSD, GOLD, XAUUSD.r; any symbol works, e.g. BTCUSD)")
	once := flag.Bool("once", false, "one positioning round, then exit (probe)")
	duration := flag.Duration("duration", 0, "stop after this long (0 = until SIGINT/SIGTERM)")
	resyncQuiet := flag.Duration("resync-quiet", 10*time.Second, "re-select and re-subscribe the broker symbol after this long without ticks while connected")
	apiBase := flag.String("api-base", myfxbook.DefaultBaseURL, "vendor API root")
	checkLive := flag.Bool("check-live", false, "record nothing: judge the data in -out against the live rules, print one reason= line and exit with its code (0 ok, 64 pending)")
	expectLogin := flag.Int64("expect-login", 0, "with -check-live: the login the terminal must be on")
	expectServer := flag.String("expect-server", "", "with -check-live: the trade server the terminal must be on")
	minFresh := flag.Int("min-fresh", 3, "with -check-live: fresh ticks required, not counting the connection's first")
	conn := flag.Uint64("conn", 0, "with -check-live: the connection to judge, from 1, within the latest run")
	maxLag := flag.Duration("max-lag", 60*time.Second, "with -check-live: how far behind the broker clock the newest fresh tick may arrive (L7, rc 32 lagging)")
	flag.Parse()

	if *checkLive {
		res := record.CheckLive(record.LiveCheck{Dir: *out, ExpectLogin: *expectLogin, ExpectServer: *expectServer, MinFresh: *minFresh, Conn: *conn, MaxLag: *maxLag})
		fmt.Println(res)
		os.Exit(res.RC)
	}

	listenSet := false
	flag.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
	switch *transport {
	case "nats":
		if listenSet {
			return fmt.Errorf("-listen is for -transport direct; with -transport nats the EA reaches goldrec through -nats-url")
		}
	case "direct":
	default:
		return fmt.Errorf("-transport %q: want nats or direct", *transport)
	}

	if (*source == "api" || *source == "replay") && *interval <= 0 {
		return fmt.Errorf("-interval must be positive with -source %s", *source)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var c context.CancelFunc
		ctx, c = context.WithTimeout(ctx, *duration)
		defer c()
	}

	st, err := record.Open(*out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, st.Close()) }()

	cfg := record.Config{Store: st, Log: log, Interval: *interval, Entitlement: *entitlement,
		ProviderSymbol: *providerSym, BrokerSymbol: *brokerSym, SourceMode: *source, ResyncQuiet: *resyncQuiet}

	switch *source {
	case "api":
		lp := *ledger
		if lp == "" {
			lp = filepath.Join(*out, "ledger.log")
		}
		l, err := myfxbook.OpenLedger(lp, *budget)
		if err != nil {
			return fmt.Errorf("open ledger: %w", err)
		}
		defer func() { runErr = errors.Join(runErr, l.Close()) }()
		for _, r := range l.Repairs() {
			log.Warn("ledger repaired: damaged bytes archived and charged conservatively", "path", lp, "kind", r.Kind, "line", r.Line,
				"bytes", r.Bytes, "charged", r.Charged, "charged_at", r.At.Format(time.RFC3339Nano), "archive", r.Archive)
		}
		perDay := int(24 * time.Hour / *interval)
		used, left := l.Used()
		log.Info("request budget", "budget_24h", *budget, "used_24h", used, "remaining", left,
			"interval", interval.String(), "polls_per_24h_at_interval", perDay)
		if *budget > 0 && perDay > *budget {
			log.Warn("interval needs more requests than the budget allows; polls will be refused (status budget_exhausted) once it is spent",
				"needed", perDay, "budget", *budget)
		}
		cfg.Source = &myfxbook.Client{BaseURL: *apiBase, HTTP: &http.Client{Timeout: 30 * time.Second},
			Email: os.Getenv("MYFXBOOK_EMAIL"), Password: os.Getenv("MYFXBOOK_PASSWORD"), Ledger: l}
		if os.Getenv("MYFXBOOK_EMAIL") == "" {
			log.Warn("MYFXBOOK_EMAIL/MYFXBOOK_PASSWORD not set: attempts will be recorded as no_credentials")
		}
	case "replay":
		files := strings.Split(*replay, ",")
		for _, f := range files {
			if _, err := os.Stat(f); err != nil {
				return fmt.Errorf("replay file: %w", err)
			}
		}
		log.Warn("REPLAY MODE: positioning records come from files, not from Myfxbook", "files", files)
		cfg.Source = &record.Replay{Files: files}
	case "none":
		cfg.SourceMode = ""
	default:
		return fmt.Errorf("unknown -source %q", *source)
	}

	if !*once {
		addr := *natsURL
		if *transport == "direct" {
			addr = *listen
		}
		srv, closeSrv, err := openPrices(*transport, addr, log)
		if err != nil {
			return err
		}
		defer closeSrv()
		if srv != nil {
			cfg.Server = srv
		}
	}
	rec, err := record.New(cfg)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log.Info("goldrec started", "run_id", rec.RunID(), "out", st.Dir(), "source", *source, "adapter", record.AdapterVersion)
	if *once {
		if cfg.Source == nil {
			return fmt.Errorf("-once needs a positioning source")
		}
		if err := rec.PollOnce(ctx); err != nil {
			return fmt.Errorf("poll: %w", err)
		}
		s := rec.Snapshot()
		fmt.Printf("probe: attempts=%v observations=%d quarantined=%d budget_used=%d\n", s.AttemptsByStatus, s.Observations, s.Quarantined, s.BudgetUsed24h)
		if s.Observations == 0 {
			return fmt.Errorf("probe collected no valid matching observation (attempts=%v quarantined=%d)", s.AttemptsByStatus, s.Quarantined)
		}
		return nil
	}
	if err := rec.Run(ctx); err != nil {
		return fmt.Errorf("recorder stopped: %w", err)
	}
	log.Info("goldrec stopped", "status", fmt.Sprintf("%+v", rec.Snapshot()))
	return nil
}

// openPrices opens the transport the EA reaches goldrec through. An empty
// addr disables prices: it returns a nil Acceptor and a no-op close.
func openPrices(transport, addr string, log *slog.Logger) (record.Acceptor, func(), error) {
	if addr == "" {
		log.Info("prices disabled: empty address", "transport", transport)
		return nil, func() {}, nil
	}
	if transport == "direct" {
		srv, err := mt5.Listen(addr, mt5.Config{Token: os.Getenv("GOBRIDGE_TOKEN"), Logger: log})
		if err != nil {
			return nil, nil, fmt.Errorf("listen for EA: %w", err)
		}
		log.Info("waiting for GoBridge EA", "transport", transport, "addr", srv.Addr().String())
		return srv, func() { srv.Close() }, nil
	}
	user := os.Getenv("NATS_GO_USER")
	if user == "" {
		user = "go"
	}
	nc, err := nats.Connect(addr, nats.Name("goldrec"), nats.UserInfo(user, os.Getenv("NATS_GO_PASS")),
		nats.MaxReconnects(-1), nats.ReconnectWait(time.Second))
	if err != nil {
		return nil, nil, fmt.Errorf("connect to NATS: %w", err)
	}
	srv, err := natsbridge.NewServer(nc, natsbridge.Config{Config: mt5.Config{Logger: log}})
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("NATS bridge: %w", err)
	}
	log.Info("waiting for GoBridge EA", "transport", transport, "nats", nc.ConnectedUrlRedacted())
	return srv, func() { srv.Close(); nc.Close() }, nil
}
