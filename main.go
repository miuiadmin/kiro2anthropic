package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
	"kiro-anthropic-proxy/internal/server"
)

// buildVersion is injected at build time with
// -ldflags "-X main.buildVersion=<version>" and defaults to "dev".
var buildVersion = "dev"

func main() {
	defaultListen := os.Getenv("LISTEN_ADDR")
	if defaultListen == "" {
		defaultListen = "127.0.0.1:18789"
	}
	listenAddr := flag.String("listen", defaultListen, "HTTP listen address")
	apiKey := flag.String("api-key", os.Getenv("KIRO_PROXY_API_KEY"), "Optional local API key required on /v1/* endpoints")
	sqlitePath := flag.String("kiro-sqlite", os.Getenv("KIRO_SQLITE_PATH"), "Path to kiro-cli data.sqlite3 (auto-detected if empty)")
	flag.Parse()

	server.LogLine(map[string]any{
		"msg":     "startup",
		"version": buildVersion,
		"listen":  *listenAddr,
	})

	authMgr := auth.NewManager(auth.Options{
		SQLitePath: *sqlitePath,
	})
	client := kiro.NewClient(authMgr)

	// Warm credentials and model catalog at startup (non-fatal if offline).
	modelCount := 0
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if cred, err := authMgr.Get(ctx); err != nil {
		server.LogLine(map[string]any{
			"lvl":   "warn",
			"msg":   "credentials_unavailable",
			"error": err.Error(),
		})
	} else {
		server.LogLine(map[string]any{
			"msg":     "credentials_loaded",
			"source":  cred.Source,
			"region":  cred.Region,
			"expires": cred.ExpiresAt.UTC().Format(time.RFC3339),
		})
		if models, merr := client.ListModels(ctx, true); merr != nil {
			server.LogLine(map[string]any{
				"lvl":   "warn",
				"msg":   "models_discovery_failed",
				"error": merr.Error(),
			})
		} else {
			modelCount = len(models)
			server.LogLine(map[string]any{
				"msg":   "models_discovered",
				"count": modelCount,
			})
		}
	}
	cancel()

	srv := &http.Server{
		Addr: *listenAddr,
		Handler: server.NewWithOptions(authMgr, client, *apiKey, server.Options{
			Version:      buildVersion,
			ModelsCached: modelCount,
		}),
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		server.LogLine(map[string]any{
			"msg":  "listening",
			"addr": *listenAddr,
			"url":  "http://" + *listenAddr,
		})
		errCh <- srv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		server.LogLine(map[string]any{
			"msg":             "shutdown",
			"signal":          sig.String(),
			"timeout_seconds": 30,
		})
		shCtx, shCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shCancel()
		if err := srv.Shutdown(shCtx); err != nil {
			server.LogLine(map[string]any{
				"lvl":   "error",
				"msg":   "shutdown_incomplete",
				"error": err.Error(),
			})
		}
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			server.LogLine(map[string]any{
				"lvl":   "error",
				"msg":   "listen_failed",
				"addr":  *listenAddr,
				"error": err.Error(),
			})
			os.Exit(1)
		}
	}
}
