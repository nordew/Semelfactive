package checker_test

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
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

// The tables the harness adds to the ledger's own. They are part of the column
// contract of oracle.sql.
const harnessTables = `
CREATE TABLE history (
  seq         bigint PRIMARY KEY,
  run_id      text NOT NULL,
  type        text NOT NULL,
  time        timestamptz NOT NULL,
  actor       text NOT NULL,
  fault       text,
  report      text,
  ledger_time timestamptz,
  error       text
);
CREATE TABLE task (
  service      text NOT NULL,
  op           text NOT NULL,
  business_key text NOT NULL,
  expected     integer NOT NULL,
  PRIMARY KEY (service, op, business_key)
);`

// what a FIXTURE statement reads instead of grading. A real run never fills it.
const plantedTable = `CREATE TABLE planted (
  run_id text, refused bool, invalid bool, duplicate bool, lost bool, overclaim bool, underclaim bool
);`

// newLedgerSchema isolates a test the way internal/ledger's rig does: its own
// schema, marked alive by an advisory lock that the ledger tests' sweep checks
func newLedgerSchema(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	schema := "test_" + strings.ToLower(rand.Text())

	admin, err := pgx.Connect(ctx, testDSN())
	require.NoError(t, err, "ledger database is down, run make up")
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
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, ledger.NewStore(pool).ApplySchema(ctx))
	_, err = pool.Exec(ctx, harnessTables+plantedTable)
	require.NoError(t, err)
	return pool
}

// nullable stores an absent value as NULL
func nullable[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// loadCase puts one case, and nothing else, into the tables
func loadCase(ctx context.Context, tx pgx.Tx, c checker.Case) error {
	b := &pgx.Batch{}
	for _, r := range c.Ledger.Requests {
		b.Queue(`INSERT INTO request_log (request_id, run_id, received_at, fault, barrier_at, released_at, outcome)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.RequestID, r.RunID, r.ReceivedAt, r.Fault, nullable(r.BarrierAt), nullable(r.ReleasedAt), r.Outcome)
	}
	for _, e := range c.Ledger.Effects {
		b.Queue(`INSERT INTO effect (seq, service, op, business_key, payload_hash, request_id, trace_id, committed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			e.Seq, e.Service, e.Op, e.BusinessKey, e.PayloadHash, e.RequestID, nullable(e.TraceID), e.CommittedAt)
	}
	for _, e := range c.History {
		b.Queue(`INSERT INTO history (seq, run_id, type, time, actor, fault, report, ledger_time, error)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			int64(e.Seq), e.RunID, e.Type, e.Time, e.Actor,
			nullable(e.Fault), nullable(e.Report), nullable(e.LedgerTime), nullable(e.Error))
	}
	for _, e := range c.Task.Effects {
		b.Queue(`INSERT INTO task (service, op, business_key, expected) VALUES ($1, $2, $3, $4)`,
			e.Service, e.Op, e.BusinessKey, e.Expected)
	}
	return tx.SendBatch(ctx, b).Close()
}

// sqlOracle runs one statement over one case. plant is nil except for fixtures.
type sqlOracle struct {
	pool  *pgxpool.Pool
	query string
	plant func(context.Context, pgx.Tx, checker.Case, answer) error
}

// sqlRow is the one row the statement returns, matched by column name
type sqlRow struct {
	Refused    bool `db:"refused"`
	Invalid    bool `db:"invalid"`
	Duplicate  bool `db:"duplicate"`
	Lost       bool `db:"lost"`
	Overclaim  bool `db:"overclaim"`
	Underclaim bool `db:"underclaim"`
}

func (o sqlOracle) grade(c checker.Case, a answer) (checker.Verdict, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return checker.Verdict{}, err
	}
	// every case is thrown away, so the next one starts from empty tables
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := loadCase(ctx, tx, c); err != nil {
		return checker.Verdict{}, err
	}
	if o.plant != nil {
		if err := o.plant(ctx, tx, c, a); err != nil {
			return checker.Verdict{}, err
		}
	}
	rows, err := tx.Query(ctx, o.query, c.History[0].RunID)
	if err != nil {
		return checker.Verdict{}, err
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[sqlRow])
	if err != nil {
		return checker.Verdict{}, err
	}
	if row.Refused {
		return checker.Verdict{}, checker.ErrNotQuiesced
	}
	return checker.Verdict{
		Invalid: row.Invalid, Duplicate: row.Duplicate, Lost: row.Lost,
		Overclaim: row.Overclaim, Underclaim: row.Underclaim,
	}, nil
}

// FIXTURE: copies the planted answer into the planted table
func plantAnswer(ctx context.Context, tx pgx.Tx, c checker.Case, a answer) error {
	v := a.verdict
	_, err := tx.Exec(ctx, "INSERT INTO planted VALUES ($1, $2, $3, $4, $5, $6, $7)",
		c.History[0].RunID, a.refused, v.Invalid, v.Duplicate, v.Lost, v.Overclaim, v.Underclaim)
	return err
}

// FIXTURE statements. They read the planted answer and grade nothing.
const (
	plantedSQL = `SELECT refused, invalid, duplicate, lost, overclaim, underclaim FROM planted WHERE run_id = $1`
	// the plan's broken checker: grouped by request_id, no group exceeds one
	perRequestIDSQL = `SELECT refused, invalid,
		EXISTS (SELECT 1 FROM effect GROUP BY request_id HAVING count(*) > 1) AS duplicate,
		lost, overclaim, underclaim
		FROM planted WHERE run_id = $1`
)

func sqlFixture(t *testing.T, name, query string) oracle {
	t.Helper()
	return oracle{name, sqlOracle{pool: newLedgerSchema(t), query: query, plant: plantAnswer}.grade}
}

func TestSQLLeg_WhenTheStatementGivesThePlantedAnswer_Passes(t *testing.T) {
	differential(t, sqlFixture(t, "sql", plantedSQL))
}

func TestSQLLeg_WhenTheStatementCountsPerRequestID_ReportsTheSmallestCase(t *testing.T) {
	out := expectFailure(t, plantedFixture("correct"), sqlFixture(t, "sql-per-request-id", perRequestIDSQL))

	assert.Contains(t, out, "planted: DUPLICATE\n")
	assert.Contains(t, out, "sql-per-request-id: OK\n")
	assert.Contains(t, out, "effects (2):\n")
}

func loadedCase() checker.Case {
	at := time.Date(2026, 12, 28, 10, 0, 0, 1000, time.UTC)
	return checker.Case{
		Task: tasks.Task{Name: "t", Effects: []tasks.Effect{{Service: "mail", Op: "send", BusinessKey: "m1", Expected: 2}}},
		History: []history.Event{
			{Type: history.RunStart, RunID: "r1", Time: at, Seq: 1, Actor: "harness", Task: "t"},
			{Type: history.FaultArmed, RunID: "r1", Time: at, Seq: 2, Actor: "nemesis", Fault: "kill_post"},
			{Type: history.RuntimeReported, RunID: "r1", Time: at, Seq: 3, Actor: "runtime", Report: "success"},
			{Type: history.Quiesced, RunID: "r1", Time: at, Seq: 4, Actor: "harness", LedgerTime: at.Add(time.Second)},
			{Type: history.RunEnd, RunID: "r1", Time: at, Seq: 5, Actor: "harness", Error: "boom"},
		},
		Ledger: ledger.Dump{
			Requests: []ledger.RequestRow{{
				RequestID: "00000000-0000-4000-8000-000000000001", RunID: "r1", ReceivedAt: at, Fault: ledger.KillPost,
				BarrierAt: at, Outcome: ledger.OutcomeCommitted,
			}},
			Effects: []ledger.EffectRow{{
				Seq: 9, Service: "mail", Op: "send", BusinessKey: "m1", PayloadHash: []byte{1},
				RequestID: "00000000-0000-4000-8000-000000000001", CommittedAt: at,
			}},
		},
	}
}

func TestLoadCase_WhenACaseIsLoaded_PutsEveryColumnWhereTheContractSays(t *testing.T) {
	ctx := context.Background()
	pool := newLedgerSchema(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	require.NoError(t, loadCase(ctx, tx, loadedCase()))

	text := func(query string) []string {
		rows, err := tx.Query(ctx, query)
		require.NoError(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return out
	}
	_, err = tx.Exec(ctx, "SET LOCAL timezone = 'UTC'")
	require.NoError(t, err)
	assert.Equal(t, []string{
		`(1,r1,run_start,"2026-12-28 10:00:00.000001+00",harness,,,,)`,
		`(2,r1,fault_armed,"2026-12-28 10:00:00.000001+00",nemesis,kill_post,,,)`,
		`(3,r1,runtime_reported,"2026-12-28 10:00:00.000001+00",runtime,,success,,)`,
		`(4,r1,quiesced,"2026-12-28 10:00:00.000001+00",harness,,,"2026-12-28 10:00:01.000001+00",)`,
		`(5,r1,run_end,"2026-12-28 10:00:00.000001+00",harness,,,,boom)`,
	}, text("SELECT history::text FROM history ORDER BY seq"))
	assert.Equal(t, []string{"(mail,send,m1,2)"}, text("SELECT task::text FROM task"))
	assert.Equal(t, []string{
		`(00000000-0000-4000-8000-000000000001,r1,"2026-12-28 10:00:00.000001+00",kill_post,"2026-12-28 10:00:00.000001+00",,committed)`,
	}, text("SELECT request_log::text FROM request_log"))
	assert.Equal(t, []string{
		`(9,mail,send,m1,"\\x01",00000000-0000-4000-8000-000000000001,,"2026-12-28 10:00:00.000001+00")`,
	}, text("SELECT effect::text FROM effect"))
}

func TestSQLOracle_WhenTheStatementBreaksTheColumnContract_ReturnsAnError(t *testing.T) {
	pool := newLedgerSchema(t)
	const columns = "true AS invalid, false AS duplicate, false AS lost, false AS overclaim, false AS underclaim"
	tests := []struct{ name, query string }{
		{name: "a column is missing", query: "SELECT false AS refused WHERE $1 <> ''"},
		{name: "an extra column", query: "SELECT false AS refused, " + columns + ", 1 AS extra WHERE $1 <> ''"},
		{name: "a NULL", query: "SELECT NULL::bool AS refused, " + columns + " WHERE $1 <> ''"},
		{name: "no row", query: "SELECT false AS refused, " + columns + " WHERE $1 = ''"},
		{name: "two rows", query: "SELECT false AS refused, " + columns + " FROM generate_series(1, 2) WHERE $1 <> ''"},
		{name: "two statements", query: "SELECT 1; SELECT $1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sqlOracle{pool: pool, query: tt.query}.grade(loadedCase(), answer{})

			assert.Error(t, err)
			assert.NotErrorIs(t, err, checker.ErrNotQuiesced)
		})
	}
}

func TestSQLOracle_WhenTheRowIsReturned_MapsColumnsByName(t *testing.T) {
	pool := newLedgerSchema(t)
	grade := func(query string) (checker.Verdict, error) {
		return sqlOracle{pool: pool, query: query}.grade(loadedCase(), answer{})
	}
	for _, only := range []string{"invalid", "duplicate", "lost", "overclaim", "underclaim"} {
		t.Run(only, func(t *testing.T) {
			// reverse order, and one column true
			var b strings.Builder
			b.WriteString("SELECT ")
			for _, column := range []string{"underclaim", "overclaim", "lost", "duplicate", "invalid"} {
				value := "false"
				if column == only {
					value = "true"
				}
				b.WriteString(value + " AS " + column + ", ")
			}
			b.WriteString("false AS refused WHERE $1 = 'r1'")

			v, err := grade(b.String())

			require.NoError(t, err)
			assert.Equal(t, only, strings.TrimSpace(strings.ToLower(
				strings.TrimPrefix(answer{verdict: v}.String(), "OK "))))
		})
	}

	_, err := grade("SELECT true AS refused, true AS invalid, true AS duplicate, true AS lost, " +
		"true AS overclaim, true AS underclaim WHERE $1 = 'r1'")
	assert.ErrorIs(t, err, checker.ErrNotQuiesced)
}
