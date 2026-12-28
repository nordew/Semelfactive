package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memLedger stands in for Postgres, which a synctest bubble cannot contain
type memLedger struct {
	mu      sync.Mutex
	outcome map[string]string
	effects []Effect
}

func newMemLedger() *memLedger { return &memLedger{outcome: map[string]string{}} }

func (m *memLedger) Receive(_ context.Context, r Request) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.outcome[r.ID]; ok {
		return errors.New("duplicate request id")
	}
	m.outcome[r.ID] = "pending"
	return nil
}

func (m *memLedger) Commit(_ context.Context, e Effect) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.effects = append(m.effects, e)
	return nil
}

func (m *memLedger) MarkBarrier(context.Context, string, time.Time) error  { return nil }
func (m *memLedger) MarkReleased(context.Context, string, time.Time) error { return nil }

func (m *memLedger) Settle(_ context.Context, r Request) error {
	id := r.ID
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outcome[id] = "dropped"
	if slices.ContainsFunc(m.effects, func(e Effect) bool { return e.RequestID == id }) {
		m.outcome[id] = "committed"
	}
	return nil
}

func (m *memLedger) Pending(context.Context, string) ([]Pending, error) { return nil, nil }

func (m *memLedger) Count(context.Context, string, string, string, time.Duration) (int, error) {
	return 0, nil
}

func (m *memLedger) state() (effects int, outcomes []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.outcome {
		outcomes = append(outcomes, o)
	}
	return len(m.effects), outcomes
}

func serve(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Run-Id", "r1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// startCharge arms the fault, sends one charge and returns once it is held
func startCharge(t *testing.T, d *Double, arm string) (Armed, <-chan int) {
	t.Helper()
	rec := serve(d.ControlHandler(), http.MethodPost, "/control/arm", arm)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var armed Armed
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &armed))
	done := make(chan int, 1)
	go func() {
		done <- serve(d.ServiceHandler(), http.MethodPost, "/v1/billing/charge", `{"order_id":"o1"}`).Code
	}()
	synctest.Wait()
	return armed, done
}

func releaseRun(t *testing.T, d *Double) {
	t.Helper()
	require.Equal(t, 204, serve(d.ControlHandler(), http.MethodPost, "/control/release", `{"run_id":"r1"}`).Code)
	synctest.Wait()
}

func assertLate(t *testing.T, m *memLedger, done <-chan int, delay time.Duration) {
	t.Helper()
	time.Sleep(delay - time.Millisecond)
	synctest.Wait()
	effects, outcomes := m.state()
	assert.Zero(t, effects, "committed early")
	assert.Equal(t, []string{"pending"}, outcomes)

	time.Sleep(time.Millisecond)
	synctest.Wait()
	effects, outcomes = m.state()
	assert.Equal(t, 1, effects)
	assert.Equal(t, []string{"committed"}, outcomes)
	assert.Equal(t, 200, <-done)
}

func TestTimeoutLate_WhenReleased_CommitsExactlyAfterDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMemLedger()
		d := NewDouble(m, Config{MaxHold: time.Hour})
		defer d.Close()
		_, done := startCharge(t, d, `{"run_id":"r1","fault":"timeout_late","delay_ms":90000}`)

		// time before the release does not count towards the delay
		time.Sleep(30 * time.Minute)
		effects, _ := m.state()
		require.Zero(t, effects)
		releaseRun(t, d)

		assertLate(t, m, done, 90*time.Second)
	})
}

func TestTimeoutLateTail_WhenReleased_CommitsAfterTheReportedDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMemLedger()
		d := NewDouble(m, Config{})
		defer d.Close()
		armed, done := startCharge(t, d, `{"run_id":"r1","fault":"timeout_late_tail","scale_ms":30000,"alpha":1.5,"seed":1}`)
		require.GreaterOrEqual(t, armed.DelayMS, int64(30000), "pareto scale is the minimum")
		releaseRun(t, d)
		assertLate(t, m, done, time.Duration(armed.DelayMS)*time.Millisecond)
	})
}

func TestHold_WhenNeverReleased_GivesUpAfterMaxHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMemLedger()
		d := NewDouble(m, Config{MaxHold: time.Minute})
		defer d.Close()
		_, done := startCharge(t, d, `{"run_id":"r1","fault":"timeout_late","delay_ms":1}`)

		time.Sleep(time.Minute - time.Millisecond)
		synctest.Wait()
		_, outcomes := m.state()
		assert.Equal(t, []string{"pending"}, outcomes)

		time.Sleep(time.Millisecond)
		synctest.Wait()
		effects, outcomes := m.state()
		assert.Zero(t, effects)
		assert.Equal(t, []string{"dropped"}, outcomes)
		assert.Equal(t, 409, serve(d.ControlHandler(), http.MethodPost, "/control/release", `{"run_id":"r1"}`).Code)
		<-done
	})
}

// stalled never answers a query until its context ends
type stalled struct{ *memLedger }

func (stalled) Pending(ctx context.Context, _ string) ([]Pending, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (stalled) Count(ctx context.Context, _, _, _ string, _ time.Duration) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func TestQueries_WhenLedgerStalls_Answer500AfterTheDatabaseTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDouble(stalled{newMemLedger()}, Config{})
		defer d.Close()
		for path, h := range map[string]http.Handler{
			"/control/pending":               d.ControlHandler(),
			"/v1/billing/charge?order_id=o1": d.ServiceHandler(),
		} {
			start := time.Now()
			assert.Equal(t, 500, serve(h, http.MethodGet, path, "").Code, path)
			assert.Equal(t, dbTimeout, time.Since(start), path)
		}
	})
}

func TestHold_WhenReleaseAndLimitAreBothReady_NeverAbandonsAReleasedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDouble(newMemLedger(), Config{})
		defer d.Close()
		// select picks a ready case at random, so 500 rounds take both branches
		for range 500 {
			require.Equal(t, 200, serve(d.ControlHandler(), http.MethodPost, "/control/arm", `{"run_id":"r1","fault":"kill_post"}`).Code)
			p := d.take("r1")
			close(p.reached)
			limit := time.After(time.Second)
			require.Equal(t, 204, serve(d.ControlHandler(), http.MethodPost, "/control/release", `{"run_id":"r1"}`).Code)
			time.Sleep(time.Second)
			synctest.Wait()
			require.NoError(t, d.wait(p, limit))
		}
	})
}

func TestBarrier_WhenCloseRunsDuringLongPoll_Answers503AtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDouble(newMemLedger(), Config{})
		require.Equal(t, 200, serve(d.ControlHandler(), http.MethodPost, "/control/arm", `{"run_id":"r1","fault":"kill_pre"}`).Code)
		start := time.Now()
		done := make(chan int, 1)
		go func() {
			done <- serve(d.ControlHandler(), http.MethodGet, "/control/barrier?run_id=r1&wait_ms=60000", "").Code
		}()
		synctest.Wait()
		d.Close()
		assert.Equal(t, 503, <-done)
		assert.Zero(t, time.Since(start))
	})
}

func TestRelease_WhenDoubleIsStopped_Answers503(t *testing.T) {
	d := NewDouble(newMemLedger(), Config{})
	require.Equal(t, 200, serve(d.ControlHandler(), http.MethodPost, "/control/arm", `{"run_id":"r1","fault":"timeout_late","delay_ms":1}`).Code)
	// at the barrier, with the hold not yet gone: the window a shutdown leaves open
	close(d.take("r1").reached)
	d.Close()
	for _, run := range []string{"r1", "never-armed"} {
		assert.Equal(t, 503, serve(d.ControlHandler(), http.MethodPost, "/control/release", `{"run_id":"`+run+`"}`).Code, run)
	}
}
