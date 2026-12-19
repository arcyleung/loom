package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/notes"
	"loom/internal/server"
	"loom/internal/settings"
	"loom/internal/trajectory"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := fleet.LoadDotEnv(".env"); err != nil {
		fmt.Fprintf(os.Stderr, "dotenv error: %v\n", err)
		os.Exit(2)
	}
	configPath := flag.String("config", "./hosts.yaml", "path to structured hosts YAML (example: --config ./hosts.yaml)")
	listen := flag.String("listen", "0.0.0.0:4567", "HTTP listen address")
	dataDir := flag.String("data-dir", os.Getenv("LOOM_DATA_DIR"), "directory for the Notes graph and agent log (env LOOM_DATA_DIR; empty keeps them in memory)")
	mcpEnabled := flag.Bool("mcp", envBool("LOOM_MCP", true), "serve the MCP endpoint at /mcp (env LOOM_MCP)")
	ingestEnabled := flag.Bool("ingest", envBool("LOOM_INGEST", true), "tail agent transcripts into runs/turns/steps/effects (env LOOM_INGEST)")
	mcpReadOnly := flag.Bool("mcp-readonly", envBool("MCP_READONLY", true), "MCP clients may only read; set false to allow note edits and sending prompts to agents (env MCP_READONLY)")
	profileInterval := flag.Duration("profile-interval", envInterval("LOOM_PROFILE_INTERVAL", 5*time.Minute), "how often to sample each node's resources; 0 disables (env LOOM_PROFILE_INTERVAL)")
	flag.Parse()
	cfg, err := fleet.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(2)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var srv *server.Server
	manager, err := fleet.NewManager(cfg, fleet.ManagerOptions{ProfileInterval: *profileInterval, OnSample: func(sample fleet.Sample) {
		if srv != nil {
			srv.RecordSample(sample)
		}
	}, OnEvents: func(events []event.Event) {
		if srv != nil {
			srv.RecordEvents(events)
		}
	}})
	if err != nil {
		logger.Error("manager initialization failed", "error", err)
		os.Exit(2)
	}
	srv, err = server.NewServer(manager, logger)
	if err != nil {
		logger.Error("server initialization failed", "error", err)
		os.Exit(2)
	}
	notesPath, eventsPath := "", ""
	if *dataDir != "" {
		notesPath, eventsPath = filepath.Join(*dataDir, "notes.json"), filepath.Join(*dataDir, "events.db")
	} else {
		logger.Warn("no --data-dir / LOOM_DATA_DIR set; the Notes graph and event log are not persisted")
	}
	notes, err := notes.OpenNotesStore(notesPath)
	if err != nil {
		logger.Error("notes store initialization failed", "error", err)
		os.Exit(2)
	}
	srv.Notes = notes
	events, err := trajectory.OpenEventLog(eventsPath)
	if err != nil {
		logger.Error("event log initialization failed", "error", err)
		os.Exit(2)
	}
	defer events.Close()
	srv.Events = events
	srv.SampleRetention = envInterval("LOOM_PROFILE_RETENTION", 30*24*time.Hour)
	srv.MCP = server.MCPOptions{Enabled: *mcpEnabled, ReadOnly: *mcpReadOnly}
	if *mcpEnabled {
		logger.Info("mcp endpoint enabled", "path", srv.HTTPPath("/mcp"), "readonly", *mcpReadOnly)
	}
	logger.Info("loom login token generated", "token", srv.Token, "login", "http://"+*listen+srv.HTTPPath("/login"), "listen", *listen)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	manager.Start(ctx)
	var spool *trajectory.Spool
	if *ingestEnabled {
		spoolDir := ""
		if *dataDir != "" {
			spoolDir = filepath.Join(*dataDir, "raw")
		}
		rawMax := envInt64("LOOM_RAW_MAX_MB", 256) << 20
		if rawMax <= 0 {
			rawMax = -1
		}
		ingestor, err := trajectory.NewIngestor(manager, events, trajectory.IngestOptions{SpoolDir: spoolDir, MaxBytes: envInt64("LOOM_INGEST_MAX_BYTES", 0), RawMaxBytes: rawMax, Redact: envBool("LOOM_REDACT", true), Logger: logger, Notify: srv.NotifyNotes})
		if err != nil {
			logger.Error("ingest initialization failed", "error", err)
			os.Exit(2)
		}
		spool = ingestor.Spool()
		ingestor.Start(ctx)
		defer ingestor.Close()
		logger.Info("transcript ingest enabled", "spool", spoolDir)
	}
	// Stenographer: LOOM_STENOGRAPHER_* are defaults, overridden by the
	// settings saved from the UI ($LOOM_DATA_DIR/settings.json). It runs
	// only while its master switch is on (LOOM_STENOGRAPHER_ENABLED, default
	// false) and reconfigures itself when the settings change.
	stenoEnv, err := settings.StenoEnvFromGetenv(os.Getenv)
	if err != nil {
		logger.Error("stenographer configuration error", "error", err)
		os.Exit(2)
	}
	settingsPath := ""
	if *dataDir != "" {
		settingsPath = filepath.Join(*dataDir, "settings.json")
	}
	settings, err := settings.OpenSettingsStore(settingsPath, stenoEnv)
	if err != nil {
		logger.Error("settings initialization failed", "error", err)
		os.Exit(2)
	}
	srv.Settings = settings
	steno, err := trajectory.NewStenographer(events, trajectory.StenoOptions{Off: true, Spool: spool, Logger: logger, Notify: srv.NotifyNotes})
	if err != nil {
		logger.Error("stenographer initialization failed", "error", err)
		os.Exit(2)
	}
	steno.Reconfigure(settings.StenoConfig())
	settings.OnStenoChange(steno.Reconfigure)
	srv.Steno = steno
	steno.Start(ctx)
	defer steno.Close()
	if st, err := steno.Status(ctx); err == nil {
		logger.Info("stenographer configured", "enabled", st.Enabled, "switch", st.Switch, "reason", st.DisabledReason, "backend", st.Backend, "model", st.Model, "every", st.Every, "every_steps", st.EverySteps, "daily_tokens", st.DailyTokens)
	}
	if envBool("LOOM_PROBES", true) {
		prober := trajectory.NewProber(manager, events, trajectory.ProberOptions{Every: envDuration("LOOM_PROBE_EVERY", 0), Concurrency: int(envInt64("LOOM_PROBE_CONCURRENCY", 0)), Logger: logger, Notify: srv.NotifyNotes})
		srv.Prober = prober
		prober.Start(ctx)
		defer prober.Close()
		logger.Info("read-only probes enabled")
	}
	go srv.Run(ctx)
	httpServer := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		manager.Stop()
	}()
	logger.Info("loom head listening", "address", *listen)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("http server stopped", "error", err)
		os.Exit(1)
	}
}

// envInt64 reads an integer environment variable, falling back to def.
func envInt64(name string, def int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(name)), 10, 64); err == nil {
		return v
	}
	return def
}

// envDuration reads a Go duration (e.g. 5m) from the environment.
func envDuration(name string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(strings.TrimSpace(os.Getenv(name))); err == nil && v > 0 {
		return v
	}
	return def
}

// envBool reads a boolean environment variable, falling back to def when it is
// unset or not a recognised value.
func envBool(name string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

// envInterval is envDuration where 0 is a meaningful value (disabled) and a
// malformed value is an error.
func envInterval(name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		fmt.Fprintf(os.Stderr, "config error: %s must be a duration such as 5m, got %q\n", name, v)
		os.Exit(2)
	}
	return d
}
