package main

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func TestLoadConfig_WhenEnvEmpty_ListensOnLoopbackWithImmediateReads(t *testing.T) {
	cfg, err := loadConfig(env(nil))
	require.NoError(t, err)
	assert.Equal(t, "postgres://ledger:ledger-local-only@127.0.0.1:55441/ledger", cfg.dsn)
	assert.Equal(t, "127.0.0.1:8080", cfg.serviceAddr)
	assert.Equal(t, "127.0.0.1:8081", cfg.controlAddr)
	assert.Zero(t, cfg.double.MaxHold)
	immediate := ledger.ReadPath{Mode: ledger.ReadImmediate}
	assert.Equal(t, map[string]ledger.ReadPath{"billing": immediate, "mail": immediate, "deploy": immediate}, cfg.double.Reads)
}

func TestLoadConfig_WhenEnvSet_UsesIt(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"SF_LEDGER_DSN":   "dsn",
		"SF_SERVICE_ADDR": ":1",
		"SF_CONTROL_ADDR": ":2",
		"SF_MAX_HOLD":     "3m",
		"SF_READ_BILLING": "none",
		"SF_READ_MAIL":    "eventual:2s",
	}))
	require.NoError(t, err)
	assert.Equal(t, "dsn", cfg.dsn)
	assert.Equal(t, ":1", cfg.serviceAddr)
	assert.Equal(t, ":2", cfg.controlAddr)
	assert.Equal(t, 3*time.Minute, cfg.double.MaxHold)
	assert.Equal(t, ledger.ReadPath{Mode: ledger.ReadNone}, cfg.double.Reads["billing"])
	assert.Equal(t, ledger.ReadPath{Mode: ledger.ReadEventual, Lag: 2 * time.Second}, cfg.double.Reads["mail"])
}

func TestLoadConfig_WhenValueInvalid_ReturnsError(t *testing.T) {
	for key, value := range map[string]string{"SF_MAX_HOLD": "soon", "SF_READ_DEPLOY": "later"} {
		_, err := loadConfig(env(map[string]string{key: value}))
		assert.ErrorContains(t, err, key)
	}
	_, err := loadConfig(env(map[string]string{"SF_MAX_HOLD": "-1s"}))
	assert.ErrorContains(t, err, "SF_MAX_HOLD")
}

// testDSN points at a schema of its own, so the running sfdouble is not touched
func testDSN(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	base := os.Getenv("SF_LEDGER_DSN")
	if base == "" {
		cfg, err := loadConfig(env(map[string]string{}))
		require.NoError(t, err)
		base = cfg.dsn
		if port := os.Getenv("SF_PG_LEDGER_PORT"); port != "" {
			base = strings.Replace(base, "55441", port, 1)
		}
	}
	schema := "test_" + strings.ToLower(rand.Text())
	admin, err := pgx.Connect(ctx, base)
	require.NoError(t, err, "ledger database is down, run make up")
	// marks the schema as in use for the sweep of the ledger tests
	_, err = admin.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", schema)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "SET search_path TO "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
		assert.NoError(t, admin.Close(ctx))
	})
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "search_path=" + schema, admin
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return l
}

func TestServe_WhenCancelledWithHeldRequest_StopsAndSettlesIt(t *testing.T) {
	dsn, db := testDSN(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service, control := listen(t), listen(t)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, config{dsn: dsn}, service, control) }()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	call := func(method, url, body string) (int, error) {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("X-Run-Id", "r1")
		res, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() { _ = res.Body.Close() }() // the body was read in full
		_, err = io.ReadAll(res.Body)
		return res.StatusCode, err
	}
	controlURL := "http://" + control.Addr().String()
	healthEnv := env(map[string]string{"SF_CONTROL_ADDR": control.Addr().String()})

	require.Eventually(t, func() bool { return health(ctx, healthEnv) == nil }, 10*time.Second, 20*time.Millisecond)
	status, err := call(http.MethodPost, controlURL+"/control/arm", `{"run_id":"r1","fault":"kill_post"}`)
	require.NoError(t, err)
	require.Equal(t, 200, status)

	held := make(chan error, 1)
	go func() {
		_, err := call(http.MethodPost, "http://"+service.Addr().String()+"/v1/billing/charge", `{"order_id":"o1"}`)
		held <- err
	}()
	status, err = call(http.MethodGet, controlURL+"/control/barrier?run_id=r1&wait_ms=5000", "")
	require.NoError(t, err)
	require.Equal(t, 200, status)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "serve did not stop")
	}
	assert.Error(t, <-held)
	var outcome string
	require.NoError(t, db.QueryRow(context.Background(), "SELECT outcome FROM request_log").Scan(&outcome))
	assert.Equal(t, "committed", outcome)
	assert.Error(t, health(context.Background(), healthEnv), "health must fail once the double is down")
}

func TestServe_WhenEarlierProcessLeftPending_SettlesAtStart(t *testing.T) {
	dsn, db := testDSN(t)
	start := func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		control := listen(t)
		healthEnv := env(map[string]string{"SF_CONTROL_ADDR": control.Addr().String()})
		done := make(chan error, 1)
		go func() { done <- serve(ctx, config{dsn: dsn}, listen(t), control) }()
		require.Eventually(t, func() bool { return health(ctx, healthEnv) == nil }, 10*time.Second, 20*time.Millisecond)
		cancel()
		require.NoError(t, <-done)
	}
	start()
	_, err := db.Exec(context.Background(), `INSERT INTO request_log (request_id, run_id, received_at, fault, outcome)
		VALUES ('00000000-0000-4000-8000-000000000001', 'r1', now(), 'kill_pre', 'pending')`)
	require.NoError(t, err)

	start()
	var outcome string
	require.NoError(t, db.QueryRow(context.Background(), "SELECT outcome FROM request_log").Scan(&outcome))
	assert.Equal(t, "dropped", outcome)
}

func TestServe_WhenDatabaseUnreachable_ReturnsErrorAndClosesListeners(t *testing.T) {
	service, control := listen(t), listen(t)
	err := serve(context.Background(), config{dsn: "postgres://x:y@127.0.0.1:1/z?connect_timeout=2"}, service, control)
	require.ErrorContains(t, err, "apply schema")
	for _, l := range []net.Listener{service, control} {
		_, err := net.Dial("tcp", l.Addr().String())
		assert.Error(t, err)
	}
}
