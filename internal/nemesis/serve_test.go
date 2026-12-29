package nemesis

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServeHop_WhenTheContextEnds_ServesUntilThenAndReturns(t *testing.T) {
	up := httptest.NewServer(&upstream{})
	defer up.Close()
	target, err := url.Parse(up.URL)
	require.NoError(t, err)
	data, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctl, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeHop(ctx, target, data, ctl) }()

	var status HopStatus
	require.NoError(t, call(context.Background(), newControlClient(), http.MethodGet, "http://"+ctl.Addr().String()+"/hop/status?run_id=r", nil, &status))
	require.NoError(t, call(context.Background(), newControlClient(), http.MethodPost, "http://"+data.Addr().String()+"/v1/x", map[string]string{}, nil))

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "ServeHop did not return")
	}
	_, err = net.Dial("tcp", data.Addr().String())
	assert.Error(t, err, "listener closed")
}
