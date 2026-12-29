package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/nordew/semelfactive/internal/nemesis"
)

var errHopUsage = errors.New("usage: sf hop <serve|health>, with SF_HOP_UPSTREAM set")

// hopAddrs are the data and control addresses. Loopback unless told otherwise,
// so that a hop started by hand is not open to the network.
func hopAddrs(getenv func(string) string) (data, control string) {
	return cmp.Or(getenv("SF_HOP_ADDR"), "127.0.0.1:8090"), cmp.Or(getenv("SF_HOP_CONTROL_ADDR"), "127.0.0.1:8091")
}

// hopCommand runs inside the hop container of a harness stack
func hopCommand(ctx context.Context, what string, getenv func(string) string) error {
	addr, controlAddr := hopAddrs(getenv)
	switch what {
	case "serve":
		upstream, err := url.Parse(getenv("SF_HOP_UPSTREAM"))
		if err != nil || upstream.Host == "" {
			return errHopUsage
		}
		data, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		control, err := net.Listen("tcp", controlAddr)
		if err != nil {
			return errors.Join(fmt.Errorf("listen for control: %w", err), data.Close())
		}
		return nemesis.ServeHop(ctx, upstream, data, control)
	case "health":
		host, port, err := net.SplitHostPort(controlAddr)
		if err != nil {
			return fmt.Errorf("control address: %w", err)
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		target := "http://" + net.JoinHostPort(cmp.Or(host, "127.0.0.1"), port) + "/hop/status"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }() // only the status is used
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("hop answered %s", res.Status)
		}
		return nil
	default:
		return errHopUsage
	}
}
