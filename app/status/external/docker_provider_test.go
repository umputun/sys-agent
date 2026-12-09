package external

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDockerProvider_Status(t *testing.T) {
	ts := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1.22/containers/json", r.URL.Path)
				time.Sleep(time.Millisecond * 10)
				w.WriteHeader(http.StatusOK)
				data, err := os.ReadFile("testdata/containers.json")
				assert.NoError(t, err)
				_, e := w.Write(data)
				assert.NoError(t, e)

			},
		),
	)
	defer ts.Close()

	p := DockerProvider{TimeOut: time.Second, APIVersion: "1.22"}
	resp, err := p.Status(Request{Name: "d1", URL: strings.Replace(ts.URL, "http://", "tcp://", 1)})
	require.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Greater(t, resp.ResponseTime, int64(1))
}

func TestDockerProvider_StatusWithRequired(t *testing.T) {
	ts := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1.22/containers/json", r.URL.Path)
				time.Sleep(time.Millisecond * 10)
				w.WriteHeader(http.StatusOK)
				data, err := os.ReadFile("testdata/containers.json")
				assert.NoError(t, err)
				_, e := w.Write(data)
				assert.NoError(t, e)

			},
		),
	)
	defer ts.Close()

	p := DockerProvider{TimeOut: time.Second, APIVersion: "1.22"}

	{
		resp, err := p.Status(
			Request{Name: "d1", URL: strings.Replace(ts.URL, "http://", "tcp://", 1) + "?containers=c1:c2"})
		require.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "failed: c1,c2", resp.Body["required"])
	}

	{
		resp, err := p.Status(
			Request{Name: "d1", URL: strings.Replace(ts.URL, "http://", "tcp://", 1) + "?containers=nginx : weather"})
		require.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "ok", resp.Body["required"])
	}
}

func TestDockerProvider_StatusDefaultAPIVersion(t *testing.T) {
	ts := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1.24/containers/json", r.URL.Path)
				w.WriteHeader(http.StatusOK)
				data, err := os.ReadFile("testdata/containers.json")
				assert.NoError(t, err)
				_, e := w.Write(data)
				assert.NoError(t, e)
			},
		),
	)
	defer ts.Close()

	p := DockerProvider{TimeOut: time.Second} // no APIVersion set, should default to "1.24"
	resp, err := p.Status(Request{Name: "d1", URL: strings.Replace(ts.URL, "http://", "tcp://", 1)})
	require.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
}

func TestDockerProvider_StatusClosesConnections(t *testing.T) {
	// a discarded per-check transport can leave its idle socket open, leaking one per check
	var open atomic.Int64
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		data, err := os.ReadFile("testdata/containers.json")
		assert.NoError(t, err)
		_, err = w.Write(data)
		assert.NoError(t, err)
	}))
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	ts.Start()
	defer ts.Close()

	p := DockerProvider{TimeOut: time.Second}
	for range 5 {
		resp, err := p.Status(Request{Name: "d1", URL: strings.Replace(ts.URL, "http://", "tcp://", 1)})
		require.NoError(t, err)
		require.Equal(t, 200, resp.StatusCode)
	}
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int64(0), open.Load(), "connections left open")
	}, time.Second, 10*time.Millisecond)
}

func TestDockerProvider_StatusDialTimeout(t *testing.T) {
	// a dial that ignores the check timeout lets a stalled tcp connect outlive the check by minutes
	const addr = "192.0.2.1:2375"
	conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Skip("test-net address answered, can't stall a dial here")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Skipf("test-net address failed fast, can't stall a dial here: %v", err)
	}

	p := DockerProvider{TimeOut: 200 * time.Millisecond}
	_, err = p.Status(Request{Name: "d1", URL: "docker://" + addr})
	require.Error(t, err)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		assert.Zero(c, strings.Count(stacks, "/docker_provider.go:"), "provider frames still running")
	}, 2*time.Second, 50*time.Millisecond)
}

func TestDockerProvider_parseDockerResponse(t *testing.T) {
	fh, err := os.Open("testdata/containers.json")
	require.NoError(t, err)

	p := DockerProvider{}
	res, err := p.parseDockerResponse(fh, nil)
	require.NoError(t, err)
	t.Logf("%+v", res)
	assert.Len(t, res, 7)
	assert.Equal(t, "map[blah:{blah running Up 21 hours (unhealthy)} nginx:{nginx running Up 2 seconds} "+
		"weather:{weather running Up 2 hours (healthy)}]", fmt.Sprintf("%v", res["containers"]),
	)
	assert.Equal(t, 3, res["total"])
	assert.Equal(t, 3, res["running"])
	assert.Equal(t, 1, res["healthy"])
	assert.Equal(t, 1, res["unhealthy"])
	assert.Equal(t, 0, res["failed"])
	assert.Equal(t, "ok", res["required"])
}
