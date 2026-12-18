package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"loom"
)

func main() {
	if err := loom.LoadDotEnv(".env"); err != nil {
		fmt.Fprintf(os.Stderr, "dotenv error: %v\n", err)
		os.Exit(2)
	}
	configPath := flag.String("config", "./hosts.yaml", "path to structured hosts YAML (example: --config ./hosts.yaml)")
	listen := flag.String("listen", "0.0.0.0:4567", "HTTP listen address")
	dataDir := flag.String("data-dir", os.Getenv("LOOM_DATA_DIR"), "directory for the Notes graph and agent log (env LOOM_DATA_DIR; empty keeps them in memory)")
	flag.Parse()
	cfg, err := loom.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(2)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var server *loom.Server
	manager, err := loom.NewManager(cfg, loom.ManagerOptions{OnEvents: func(events []loom.Event) {
		if server != nil {
			server.RecordEvents(events)
		}
	}})
	if err != nil {
		logger.Error("manager initialization failed", "error", err)
		os.Exit(2)
	}
	server, err = loom.NewServer(manager, logger)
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
	notes, err := loom.OpenNotesStore(notesPath)
	if err != nil {
		logger.Error("notes store initialization failed", "error", err)
		os.Exit(2)
	}
	server.Notes = notes
	events, err := loom.OpenEventLog(eventsPath)
	if err != nil {
		logger.Error("event log initialization failed", "error", err)
		os.Exit(2)
	}
	defer events.Close()
	server.Events = events
	logger.Info("loom login token generated", "token", server.Token, "login", "http://"+*listen+"/login", "listen", *listen)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	manager.Start(ctx)
	go server.Run(ctx)
	httpServer := &http.Server{Addr: *listen, Handler: server.Handler(), ReadHeaderTimeout: 5 * time.Second}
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
