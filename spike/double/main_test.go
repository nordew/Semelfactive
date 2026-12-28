package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func post(t *testing.T, url, body string) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func state(t *testing.T, url string) snapshot {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	var s snapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&s))
	return s
}

// Commit counts come from plan 6.2 and 6.3: kill_pre holds before the commit,
// kill_post holds after it, and only the next write is faulted.
func TestDouble_WhenArmed_HoldsAtThePlannedCommitPoint(t *testing.T) {
	cases := []struct {
		mode          string
		atBarrier     int
		afterRetry    int
		heldCommitted bool
	}{
		{mode: "kill_pre", atBarrier: 0, afterRetry: 1, heldCommitted: false},
		{mode: "kill_post", atBarrier: 1, afterRetry: 2, heldCommitted: true},
	}
	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			d := newDouble()
			srv := httptest.NewServer(d.routes())
			defer srv.Close()
			defer d.close()
			require.Equal(t, http.StatusNoContent, post(t, srv.URL+"/control/arm", `{"run":"r1","mode":"`+c.mode+`"}`))

			ctx, kill := context.WithCancel(t.Context())
			defer kill()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/tool", strings.NewReader(`{"amount":42}`))
			require.NoError(t, err)
			req.Header.Set("X-Run", "r1")
			req.Header.Set("Sf-Step", "step-1")
			done := make(chan error, 1)
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err == nil {
					err = resp.Body.Close()
				}
				done <- err
			}()

			held := state(t, srv.URL+"/control/barrier?run=r1&wait_ms=5000")
			require.Len(t, held.Requests, 1)
			assert.Equal(t, c.atBarrier, held.Commits)
			assert.Equal(t, c.heldCommitted, held.Requests[0].Committed)
			assert.Equal(t, "step-1", held.Requests[0].Headers["Sf-Step"])
			assert.JSONEq(t, `{"amount":42}`, string(held.Requests[0].Body))
			select {
			case err := <-done:
				t.Fatalf("response before release: %v", err)
			case <-time.After(100 * time.Millisecond):
			}

			kill()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Eventually(t, func() bool {
				return state(t, srv.URL+"/control/records?run=r1").Requests[0].ClientGoneAt != nil
			}, 5*time.Second, 10*time.Millisecond)

			require.Equal(t, http.StatusNoContent, post(t, srv.URL+"/control/release?run=r1", ""))
			assert.Equal(t, c.atBarrier, state(t, srv.URL+"/control/records?run=r1").Commits)

			retry, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/tool", strings.NewReader(`{"amount":42}`))
			require.NoError(t, err)
			retry.Header.Set("X-Run", "r1")
			resp, err := http.DefaultClient.Do(retry)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			after := state(t, srv.URL+"/control/records?run=r1")
			assert.Len(t, after.Requests, 2)
			assert.Equal(t, c.afterRetry, after.Commits)
		})
	}
}

func TestDouble_WhenNoRequestArrives_BarrierTimesOut(t *testing.T) {
	d := newDouble()
	srv := httptest.NewServer(d.routes())
	defer srv.Close()
	require.Equal(t, http.StatusNoContent, post(t, srv.URL+"/control/arm", `{"run":"r1","mode":"kill_post"}`))

	resp, err := http.Get(srv.URL + "/control/barrier?run=r1&wait_ms=50")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
}

func TestDouble_WhenArmModeIsUnknown_Rejects(t *testing.T) {
	d := newDouble()
	srv := httptest.NewServer(d.routes())
	defer srv.Close()
	assert.Equal(t, http.StatusBadRequest, post(t, srv.URL+"/control/arm", `{"run":"r1","mode":"kill_maybe"}`))
}

// Plan 6.2: the double "executes the plan up to a barrier ... and blocks", then
// the harness releases it. A caller that is still alive is answered only then.
func TestDouble_WhenReleased_AnswersALiveCaller(t *testing.T) {
	d := newDouble()
	srv := httptest.NewServer(d.routes())
	defer srv.Close()
	defer d.close()
	require.Equal(t, http.StatusNoContent, post(t, srv.URL+"/control/arm", `{"run":"r1","mode":"kill_post"}`))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/tool", strings.NewReader(`{"amount":42}`))
	require.NoError(t, err)
	req.Header.Set("X-Run", "r1")
	type answer struct {
		status int
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- answer{err: err}
			return
		}
		done <- answer{status: resp.StatusCode, err: resp.Body.Close()}
	}()

	require.Len(t, state(t, srv.URL+"/control/barrier?run=r1&wait_ms=5000").Requests, 1)
	select {
	case a := <-done:
		t.Fatalf("answered before release: %d %v", a.status, a.err)
	case <-time.After(100 * time.Millisecond):
	}

	require.Equal(t, http.StatusNoContent, post(t, srv.URL+"/control/release?run=r1", ""))
	a := <-done
	require.NoError(t, a.err)
	assert.Equal(t, http.StatusOK, a.status)
}

func TestDouble_WhenRequestIsInvalid_Returns400(t *testing.T) {
	d := newDouble()
	srv := httptest.NewServer(d.routes())
	defer srv.Close()
	defer d.close()
	require.Equal(t, http.StatusNoContent, post(t, srv.URL+"/control/arm", `{"run":"armed","mode":"kill_post"}`))

	cases := []struct {
		name, method, path, body string
	}{
		{"tool body is not json", http.MethodPost, "/tool", `{"amount":`},
		{"tool body is empty", http.MethodPost, "/tool", ""},
		{"barrier on an unarmed run", http.MethodGet, "/control/barrier?run=other&wait_ms=10", ""},
		{"barrier without wait_ms", http.MethodGet, "/control/barrier?run=armed", ""},
		{"release on an unarmed run", http.MethodPost, "/control/release?run=other", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, c.method, srv.URL+c.path, strings.NewReader(c.body))
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}
