// Command movieclaw runs the M0 compatibility probe server.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/httpapi"
)

func main() {
	if code := run(); code != 0 {
		os.Exit(code)
	}
}

func run() int {
	cfg, err := config.Load()
	if err != nil {
		log.Printf("config: %v", err)
		return 1
	}
	app, err := httpapi.New(context.Background(), cfg)
	if err != nil {
		log.Printf("startup: %v", err)
		return 1
	}
	closed := false
	closeApp := func() {
		if closed {
			return
		}
		closed = true
		_ = app.Close()
	}
	defer closeApp()

	restartCh := make(chan int, 1)
	app.Restart = func(code int) {
		select {
		case restartCh <- code:
		default:
		}
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           app.Router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("movieclaw M0 probe listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	exitCode := 0
	restore := false
	select {
	case <-ctx.Done():
	case code := <-restartCh:
		exitCode = code
		restore = true
	case err := <-errCh:
		if err != nil {
			log.Printf("listen: %v", err)
			return 1
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	closeApp()
	if restore && app.Update != nil {
		app.Update.ExecutePendingRestore()
	}
	return exitCode
}
