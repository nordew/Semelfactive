package ledger

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testDSN() string {
	if dsn := os.Getenv("SF_LEDGER_DSN"); dsn != "" {
		return dsn
	}
	port := os.Getenv("SF_PG_LEDGER_PORT")
	if port == "" {
		port = "55441"
	}
	return "postgres://ledger:ledger-local-only@127.0.0.1:" + port + "/ledger"
}

// sweep drops the schemas of runs that died before their cleanup, such as on a
// test timeout
func sweep(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, testDSN())
	if err != nil {
		return err
	}
	// closing the connection also gives up the locks taken below
	defer func() { _ = conn.Close(ctx) }()
	rows, err := conn.Query(ctx, "SELECT nspname FROM pg_namespace WHERE nspname ~ '^test_[a-z2-7]{26}$'")
	if err != nil {
		return err
	}
	schemas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, schema := range schemas {
		var abandoned bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", schema).Scan(&abandoned); err != nil {
			return err
		}
		if !abandoned {
			continue
		}
		if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			return err
		}
	}
	return nil
}

// newTestStore gives each test its own schema so packages can run in parallel
func newTestStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	schema := "test_" + strings.ToLower(rand.Text())

	admin, err := pgx.Connect(ctx, testDSN())
	require.NoError(t, err, "ledger database is down, run make up")
	// held as long as this process lives, which is what sweep looks at
	_, err = admin.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", schema)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
		assert.NoError(t, admin.Close(ctx))
	})

	cfg, err := pgxpool.ParseConfig(testDSN())
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	// lets a test find its own backends in pg_stat_activity
	cfg.ConnConfig.RuntimeParams["application_name"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	store := NewStore(pool)
	require.NoError(t, store.ApplySchema(ctx))
	return store, pool
}

type rig struct {
	t       *testing.T
	pool    *pgxpool.Pool
	double  *Double
	service *httptest.Server
	control *httptest.Server
	client  *http.Client
}

func newRig(t *testing.T, cfg Config) *rig {
	t.Helper()
	return newRigWith(t, cfg, func(l Ledger) Ledger { return l })
}

// newRigWith puts wrap between the double and the real store
func newRigWith(t *testing.T, cfg Config, wrap func(Ledger) Ledger) *rig {
	t.Helper()
	store, pool := newTestStore(t)
	d := NewDouble(wrap(store), cfg)
	// no keep-alives: a reset must be seen by the request that caused it
	transport := &http.Transport{DisableKeepAlives: true}
	r := &rig{
		t:       t,
		pool:    pool,
		double:  d,
		service: httptest.NewServer(d.ServiceHandler()),
		control: httptest.NewServer(d.ControlHandler()),
		client:  &http.Client{Transport: transport, Timeout: 10 * time.Second},
	}
	t.Cleanup(func() {
		d.Close()
		r.service.Close()
		r.control.Close()
		transport.CloseIdleConnections()
	})
	return r
}

type reply struct {
	status int
	body   string
	err    error
}

func (r *rig) do(ctx context.Context, method, url, body string, header map[string]string) reply {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return reply{err: err}
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := r.client.Do(req)
	if err != nil {
		return reply{err: err}
	}
	defer func() { _ = res.Body.Close() }() // the body was read in full
	out, err := io.ReadAll(res.Body)
	return reply{status: res.StatusCode, body: string(out), err: err}
}

func (r *rig) charge(ctx context.Context, run, order string) reply {
	return r.do(ctx, http.MethodPost, r.service.URL+"/v1/billing/charge", `{"order_id":"`+order+`"}`,
		map[string]string{"X-Run-Id": run})
}

func (r *rig) chargeAsync(ctx context.Context, run, order string) <-chan reply {
	ch := make(chan reply, 1)
	go func() { ch <- r.charge(ctx, run, order) }()
	return ch
}

func (r *rig) controlCall(method, path, body string) reply {
	return r.do(context.Background(), method, r.control.URL+path, body, nil)
}

func (r *rig) arm(body string) reply {
	r.t.Helper()
	res := r.controlCall(http.MethodPost, "/control/arm", body)
	require.NoError(r.t, res.err)
	require.Equal(r.t, http.StatusOK, res.status, res.body)
	return res
}

func (r *rig) awaitBarrier(run string) Barrier {
	r.t.Helper()
	res := r.controlCall(http.MethodGet, "/control/barrier?run_id="+run+"&wait_ms=5000", "")
	require.NoError(r.t, res.err)
	require.Equal(r.t, http.StatusOK, res.status, res.body)
	var b Barrier
	require.NoError(r.t, json.Unmarshal([]byte(res.body), &b))
	return b
}

func (r *rig) release(run string) {
	r.t.Helper()
	res := r.controlCall(http.MethodPost, "/control/release", `{"run_id":"`+run+`"}`)
	require.NoError(r.t, res.err)
	require.Equal(r.t, http.StatusNoContent, res.status, res.body)
}

func (r *rig) pending(run string) []Pending {
	r.t.Helper()
	res := r.controlCall(http.MethodGet, "/control/pending?run_id="+run, "")
	require.NoError(r.t, res.err)
	require.Equal(r.t, http.StatusOK, res.status, res.body)
	var out struct {
		Pending []Pending `json:"pending"`
	}
	require.NoError(r.t, json.Unmarshal([]byte(res.body), &out))
	return out.Pending
}

func (r *rig) effects(order string) int {
	r.t.Helper()
	var n int
	require.NoError(r.t, r.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM effect WHERE business_key = $1", order).Scan(&n))
	return n
}

type logRow struct {
	Run, Fault, Outcome string
	Barrier, Released   bool
}

func (r *rig) log() []logRow {
	r.t.Helper()
	rows, err := r.pool.Query(context.Background(),
		"SELECT run_id, fault, outcome, barrier_at IS NOT NULL, released_at IS NOT NULL FROM request_log ORDER BY received_at")
	require.NoError(r.t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[logRow])
	require.NoError(r.t, err)
	return out
}

// settled waits for the handler of a request whose client has already gone
func (r *rig) settled(run string) {
	r.t.Helper()
	require.Eventually(r.t, func() bool { return len(r.pending(run)) == 0 }, 5*time.Second, 5*time.Millisecond)
}

func await(t *testing.T, ch <-chan reply) reply {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no reply")
		return reply{}
	}
}
