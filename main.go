package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
	"kiro-anthropic-proxy/internal/server"
)

func main() {
	defaultListen := os.Getenv("LISTEN_ADDR")
	if defaultListen == "" {
		defaultListen = "127.0.0.1:18789"
	}
	listenAddr := flag.String("listen", defaultListen, "HTTP listen address")
	apiKey := flag.String("api-key", os.Getenv("KIRO_PROXY_API_KEY"), "Optional local API key required on /v1/* endpoints")
	sqlitePath := flag.String("kiro-sqlite", os.Getenv("KIRO_SQLITE_PATH"), "Path to kiro-cli data.sqlite3 (auto-detected if empty)")
	flag.Parse()

	authMgr := auth.NewManager(auth.Options{
		SQLitePath: *sqlitePath,
	})
	client := kiro.NewClient(authMgr)

	// Warm credentials and model catalog at startup (non-fatal if offline).
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if cred, err := authMgr.Get(ctx); err != nil {
		log.Printf("[startup] warning: failed to load local kiro credentials: %v", err)
	} else {
		log.Printf("[startup] loaded kiro credentials source=%s region=%s profile=%s expires=%s",
			cred.Source, cred.Region, cred.ProfileARN, cred.ExpiresAt.UTC().Format(time.RFC3339))
		if models, merr := client.ListModels(ctx, true); merr != nil {
			log.Printf("[startup] warning: ListAvailableModels failed: %v", merr)
		} else {
			log.Printf("[startup] discovered %d Kiro models", len(models))
		}
	}
	cancel()

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           server.New(authMgr, client, *apiKey),
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("[startup] kiro-anthropic-proxy listening on http://%s (Anthropic Messages API)", *listenAddr)
		errCh <- srv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("[shutdown] received %s, shutting down...", sig)
		shCtx, shCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shCancel()
		_ = srv.Shutdown(shCtx)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[fatal] server error: %v", err)
		}
	}
}
