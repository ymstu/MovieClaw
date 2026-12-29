// Command amby runs the M0 compatibility probe server.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/amby/amby/server/internal/config"
	"github.com/amby/amby/server/internal/httpapi"
	"github.com/amby/amby/server/internal/resetpassword"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "reset-password" {
		os.Exit(resetpassword.Run(os.Args[2:], resetpassword.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}))
	}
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

	var pprofSrv *http.Server
	if cfg.PprofAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		pprofSrv = &http.Server{Addr: cfg.PprofAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			log.Printf("pprof listening on %s", cfg.PprofAddr)
			if err := pprofSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("pprof: %v", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("amby M0 probe listening on %s", addr)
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
	if pprofSrv != nil {
		_ = pprofSrv.Shutdown(shutdownCtx)
	}
	closeApp()
	if restore && app.Update != nil {
		app.Update.ExecutePendingRestore()
	}
	return exitCode
}
