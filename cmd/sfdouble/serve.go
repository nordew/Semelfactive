package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nordew/semelfactive/internal/ledger"
)

const shutdownTimeout = 15 * time.Second

type config struct {
	dsn         string
	serviceAddr string
	controlAddr string
	double      ledger.Config
}

func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{
		dsn:         cmp.Or(getenv("SF_LEDGER_DSN"), "postgres://ledger:ledger-local-only@127.0.0.1:55441/ledger"),
		serviceAddr: cmp.Or(getenv("SF_SERVICE_ADDR"), "127.0.0.1:8080"),
		controlAddr: cmp.Or(getenv("SF_CONTROL_ADDR"), "127.0.0.1:8081"),
		double:      ledger.Config{Reads: map[string]ledger.ReadPath{}},
	}
	if v := getenv("SF_MAX_HOLD"); v != "" {
		hold, err := time.ParseDuration(v)
		if err != nil || hold <= 0 {
			return config{}, fmt.Errorf("SF_MAX_HOLD must be a positive duration, got %q", v)
		}
		cfg.double.MaxHold = hold
	}
	for _, name := range []string{"billing", "mail", "deploy"} {
		key := "SF_READ_" + strings.ToUpper(name)
		path, err := ledger.ParseReadPath(cmp.Or(getenv(key), string(ledger.ReadImmediate)))
		if err != nil {
			return config{}, fmt.Errorf("%s: %w", key, err)
		}
		cfg.double.Reads[name] = path
	}
	return cfg, nil
}

func listenAndServe(ctx context.Context, getenv func(string) string) error {
	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	service, err := net.Listen("tcp", cfg.serviceAddr)
	if err != nil {
		return fmt.Errorf("listen for services: %w", err)
	}
	control, err := net.Listen("tcp", cfg.controlAddr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen for control: %w", err), service.Close())
	}
	cfg.double.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	return serve(ctx, cfg, service, control)
}

// serve runs until ctx ends or a server fails. It closes both listeners.
func serve(ctx context.Context, cfg config, service, control net.Listener) error {
	// a second close after Shutdown returns an error that means nothing
	defer func() { _, _ = service.Close(), control.Close() }()

	pool, err := pgxpool.New(ctx, cfg.dsn)
	if err != nil {
		return fmt.Errorf("open ledger: %w", err)
	}
	defer pool.Close()
	store := ledger.NewStore(pool)
	if err := store.ApplySchema(ctx); err != nil {
		return err
	}
	// only one double writes to a ledger, so what is pending now was abandoned
	if _, err := store.SettleAll(ctx); err != nil {
		return err
	}

	double := ledger.NewDouble(store, cfg.double)
	// no write timeout on the service port: a held response is the point
	serviceSrv := newServer(double.ServiceHandler(), 0)
	controlSrv := newServer(double.ControlHandler(), ledger.MaxBarrierWait+30*time.Second)

	failed := make(chan error, 2)
	go func() { failed <- serviceSrv.Serve(service) }()
	go func() { failed <- controlSrv.Serve(control) }()

	var errs []error
	running := 2
	select {
	case <-ctx.Done():
	case err := <-failed:
		errs = append(errs, err)
		running--
	}
	double.Close()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	errs = append(errs, serviceSrv.Shutdown(shutdownCtx), controlSrv.Shutdown(shutdownCtx))
	for range running {
		if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func newServer(h http.Handler, writeTimeout time.Duration) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       time.Minute,
	}
}

// health fails unless the control API answers from the ledger
func health(ctx context.Context, getenv func(string) string) error {
	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(cfg.controlAddr)
	if err != nil {
		return fmt.Errorf("control address: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	url := "http://" + net.JoinHostPort(cmp.Or(host, "127.0.0.1"), port) + "/control/pending?run_id=health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	// each probe is its own connection, so none is left open behind it
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }() // only the status is used
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("control API answered %s", res.Status)
	}
	return nil
}
