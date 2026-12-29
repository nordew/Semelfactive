package nemesis

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type delivery struct {
	Method, URI, Body string
	Header            http.Header
}

// upstream records what the hop delivers
type upstream struct {
	mu    sync.Mutex
	got   []delivery
	trace []string // "start n" and "end n"
	// per delivery, before it answers
	before func(n int)
	cut    bool
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.got = append(u.got, delivery{r.Method, r.URL.RequestURI(), string(body), r.Header.Clone()})
	n := len(u.got)
	u.trace = append(u.trace, "start "+string(rune('0'+n)))
	before, cut := u.before, u.cut
	u.mu.Unlock()
	if before != nil {
		before(n)
	}
	u.mu.Lock()
	u.trace = append(u.trace, "end "+string(rune('0'+n)))
	u.mu.Unlock()
	if cut {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
		return
	}
	w.Header().Set("X-Delivery", string(rune('0'+n)))
	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, "answer "+string(rune('0'+n)))
}

func (u *upstream) deliveries() []delivery {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]delivery(nil), u.got...)
}

type hopRig struct {
	up   *upstream
	data *httptest.Server
	ctl  hopClient
}

func newHopRig(t *testing.T) *hopRig {
	t.Helper()
	up := &upstream{}
	upSrv := httptest.NewServer(up)
	t.Cleanup(upSrv.Close)
	target, err := url.Parse(upSrv.URL)
	require.NoError(t, err)
	hop := NewHop(target)
	data := httptest.NewServer(hop.Handler())
	control := httptest.NewServer(hop.Control())
	t.Cleanup(func() {
		hop.Close()
		data.Close()
		control.Close()
	})
	return &hopRig{up: up, data: data, ctl: hopClient{client: newControlClient(), base: control.URL}}
}

func (r *hopRig) do(t *testing.T, method, run string) (*http.Response, string, error) {
	t.Helper()
	req, err := http.NewRequest(method, r.data.URL+"/v1/billing/charge?x=1", strings.NewReader(`{"order_id":"o1"}`))
	require.NoError(t, err)
	req.Header.Set("X-Run-Id", run)
	req.Header.Set("Traceparent", "tp")
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return res, string(body), err
}

func (r *hopRig) status(t *testing.T, run string) HopStatus {
	t.Helper()
	s, err := r.ctl.status(context.Background(), run)
	require.NoError(t, err)
	return s
}

func (r *hopRig) idle(t *testing.T, run string) {
	t.Helper()
	require.Eventually(t, func() bool { return r.status(t, run).Outstanding == 0 }, 5*time.Second, 5*time.Millisecond)
}

func TestHop_WhenOff_DeliversOnce(t *testing.T) {
	r := newHopRig(t)

	res, body, err := r.do(t, http.MethodPost, "r1")
	require.NoError(t, err)
	r.idle(t, "r1")

	assert.Equal(t, http.StatusAccepted, res.StatusCode)
	assert.Equal(t, "1", res.Header.Get("X-Delivery"))
	assert.Equal(t, "answer 1", body)
	require.Len(t, r.up.deliveries(), 1)
	got := r.up.deliveries()[0]
	assert.Equal(t, "POST /v1/billing/charge?x=1", got.Method+" "+got.URI)
	assert.Equal(t, `{"order_id":"o1"}`, got.Body)
	assert.Equal(t, "r1", got.Header.Get("X-Run-Id"))
	assert.Equal(t, HopStatus{}, r.status(t, "r1"))
}

func TestHop_WhenOn_DeliversOneIdenticalCopyAfterTheFirstAnswered(t *testing.T) {
	r := newHopRig(t)
	require.NoError(t, r.ctl.duplicate(context.Background(), "r1"))

	res, body, err := r.do(t, http.MethodPost, "r1")
	require.NoError(t, err)
	r.idle(t, "r1")

	assert.Equal(t, http.StatusAccepted, res.StatusCode)
	assert.Equal(t, "answer 1", body, "the caller gets the first response")
	got := r.up.deliveries()
	require.Len(t, got, 2)
	assert.Equal(t, got[0], got[1])
	assert.Equal(t, []string{"start 1", "end 1", "start 2", "end 2"}, r.up.trace)
	assert.Equal(t, HopStatus{Copies: 1}, r.status(t, "r1"))

	// one copy, not one per later write
	_, _, err = r.do(t, http.MethodPost, "r1")
	require.NoError(t, err)
	r.idle(t, "r1")
	assert.Len(t, r.up.deliveries(), 3)
}

func TestHop_WhenSwitchedOnWhileTheWriteIsInFlight_CopiesIt(t *testing.T) {
	r := newHopRig(t)
	r.up.before = func(n int) {
		if n == 1 {
			assert.NoError(t, r.ctl.duplicate(context.Background(), "r1"))
			assert.Equal(t, 1, r.status(t, "r1").Outstanding)
		}
	}

	_, _, err := r.do(t, http.MethodPost, "r1")
	require.NoError(t, err)
	r.idle(t, "r1")

	assert.Len(t, r.up.deliveries(), 2)
}

func TestHop_WhenAnotherRunOrAReadPasses_DoesNotCopy(t *testing.T) {
	r := newHopRig(t)
	require.NoError(t, r.ctl.duplicate(context.Background(), "r1"))

	_, _, err := r.do(t, http.MethodPost, "r2")
	require.NoError(t, err)
	_, _, err = r.do(t, http.MethodGet, "r1")
	require.NoError(t, err)
	r.idle(t, "r1")

	assert.Len(t, r.up.deliveries(), 2)
	assert.Equal(t, HopStatus{Armed: true}, r.status(t, "r1"))
}

func TestHop_WhenReset_ForgetsTheSwitch(t *testing.T) {
	r := newHopRig(t)
	require.NoError(t, r.ctl.duplicate(context.Background(), "r1"))
	require.NoError(t, r.ctl.reset(context.Background()))

	_, _, err := r.do(t, http.MethodPost, "r1")
	require.NoError(t, err)
	// a copy would be sent after the answer
	r.idle(t, "r1")

	assert.Len(t, r.up.deliveries(), 1)
}

// timeout_post must reach the runtime as a lost connection, not as a 502
func TestHop_WhenTheUpstreamCutsTheConnection_CutsTheCallersToo(t *testing.T) {
	r := newHopRig(t)
	r.up.cut = true

	_, _, err := r.do(t, http.MethodPost, "r1")

	require.Error(t, err)
	assert.ErrorIs(t, err, syscall.ECONNRESET)
}

// a client that gives up does not undo a late commit
func TestHop_WhenTheCallerGivesUp_TheDeliveryGoesOn(t *testing.T) {
	r := newHopRig(t)
	release := make(chan struct{})
	finished := make(chan struct{})
	r.up.before = func(int) {
		<-release
		defer close(finished)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.data.URL+"/v1/billing/charge", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("X-Run-Id", "r1")
	done := make(chan error, 1)
	go func() {
		res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return len(r.up.deliveries()) == 1 }, 5*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1, r.status(t, "r1").Outstanding, "still with the upstream")

	close(release)
	<-finished
	r.idle(t, "r1")
}

func TestHop_WhenResetWithARequestInFlight_DoesNotCopyIt(t *testing.T) {
	r := newHopRig(t)
	require.NoError(t, r.ctl.duplicate(context.Background(), "r1"))
	r.up.before = func(n int) {
		if n == 1 {
			assert.NoError(t, r.ctl.reset(context.Background()))
		}
	}

	_, _, err := r.do(t, http.MethodPost, "r1")
	require.NoError(t, err)
	r.idle(t, "r1")

	assert.Len(t, r.up.deliveries(), 1)
	assert.Equal(t, HopStatus{}, r.status(t, "r1"))
}

// hopTo is a hop in front of an upstream of the test's own
func hopTo(t *testing.T, upstream http.HandlerFunc) string {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	target, err := url.Parse(up.URL)
	require.NoError(t, err)
	hop := NewHop(target)
	data := httptest.NewServer(hop.Handler())
	t.Cleanup(func() { hop.Close(); data.Close() })
	return data.URL
}

func TestHop_WhenForwarding_KeepsTheHostAndDropsTheHeadersOfOneConnection(t *testing.T) {
	got := make(chan *http.Request, 1)
	base := hopTo(t, func(_ http.ResponseWriter, r *http.Request) { got <- r.Clone(context.Background()) })
	req, err := http.NewRequest(http.MethodPost, base+"/v1/x", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Host = "billing.example"
	req.Header.Add("Connection", "X-One")
	req.Header.Add("Connection", "X-Two, close")
	for _, name := range []string{"X-One", "X-Two", "Proxy-Authorization", "Proxy-Authenticate", "X-Kept"} {
		req.Header.Set(name, "v")
	}

	res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	r := <-got
	assert.Equal(t, "billing.example", r.Host)
	for _, name := range []string{"X-One", "X-Two", "Proxy-Authorization", "Proxy-Authenticate"} {
		assert.Empty(t, r.Header.Get(name), name)
	}
	assert.Equal(t, "v", r.Header.Get("X-Kept"))
}

func TestHop_WhenTheResponseIsOverTheCap_IsAnErrorNotACutBody(t *testing.T) {
	const limit = 1 << 20
	for size, status := range map[int]int{limit: http.StatusAccepted, limit + 1: http.StatusBadGateway} {
		base := hopTo(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write(make([]byte, size))
		})

		res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get(base)

		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, status, res.StatusCode, "%d bytes", size)
		if status == http.StatusAccepted {
			assert.Len(t, body, limit)
		} else {
			assert.Less(t, len(body), 100)
		}
	}
}

func TestHop_WhenTheStatusOfAnUnknownRunIsRead_RemembersNothing(t *testing.T) {
	hop := NewHop(&url.URL{Scheme: "http", Host: "127.0.0.1:1"})
	defer hop.Close()
	res := httptest.NewRecorder()

	hop.Control().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/hop/status?run_id=nobody", nil))

	require.Equal(t, http.StatusOK, res.Code)
	assert.JSONEq(t, `{"outstanding":0,"copies":0,"armed":false}`, res.Body.String())
	assert.Empty(t, hop.runs)
}

// a transport that cannot hand over its connection, such as HTTP/2
func TestCut_WhenTheConnectionCannotBeTakenOver_Answers502(t *testing.T) {
	res := httptest.NewRecorder()

	require.NotPanics(t, func() { cut(res) })

	assert.Equal(t, http.StatusBadGateway, res.Code)
}
