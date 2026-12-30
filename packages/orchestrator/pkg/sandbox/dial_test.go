package sandbox

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
)

// hangingAddr returns the address of a listener whose accept queue is full:
// the kernel drops further SYNs, so a dial to it hangs.
func hangingAddr(t *testing.T) string {
	t.Helper()

	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Close(fd) })

	require.NoError(t, unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	require.NoError(t, unix.Listen(fd, 0))

	sa, err := unix.Getsockname(fd)
	require.NoError(t, err)
	addr := (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sa.(*unix.SockaddrInet4).Port}).String()

	// A backlog of 0 still holds one connection.
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	return addr
}

func TestRequestScopedDialTransport_AbortsDialWhenRequestDone(t *testing.T) {
	t.Parallel()

	dialErr := make(chan error, 1)
	transport := requestScopedDialTransport{
		base: &http.Transport{
			DisableKeepAlives: true,
			ForceAttemptHTTP2: false,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := sandboxDialContext(ctx, network, addr)
				dialErr <- err

				return conn, err
			},
		},
	}

	url := "http://" + hangingAddr(t) + "/health"

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)

	_, err = transport.RoundTrip(req) //nolint:bodyclose // fails without a response
	require.ErrorIs(t, err, context.DeadlineExceeded)

	select {
	case err := <-dialErr:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("dial was not aborted after the request was done")
	}
}

func TestDoRequestWithRedialHook(t *testing.T) {
	t.Parallel()

	newSandbox := func(requestTimeout time.Duration) *Sandbox {
		return &Sandbox{
			Metadata: &Metadata{
				internalConfig: internalConfig{EnvdInitRequestTimeout: requestTimeout},
				Config:         NewConfig(Config{}),
			},
		}
	}

	t.Run("runs before the retry of a timed-out request", func(t *testing.T) {
		t.Parallel()

		var hookCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Hang until the hook has run twice. The server only notices that the
			// client went away once the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			if hookCalls.Load() < 2 {
				<-r.Context().Done()

				return
			}

			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		resp, attempts, err := newSandbox(50*time.Millisecond).doRequestWithRedialHook(ctx, http.MethodPost, server.URL+"/init", func() { hookCalls.Add(1) })
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.GreaterOrEqual(t, attempts, int64(3))
		assert.EqualValues(t, attempts-1, hookCalls.Load())
	})

	t.Run("skipped when the connection is refused", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		_, attempts, err := newSandbox(10*time.Second).doRequestWithRedialHook(ctx, http.MethodPost, server.URL+"/init", func() { t.Error("hook ran") }) //nolint:bodyclose // fails without a response
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Greater(t, attempts, int64(1))
	})

	t.Run("skipped once the caller is done", func(t *testing.T) {
		t.Parallel()

		url := "http://" + hangingAddr(t) + "/init"

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		_, attempts, err := newSandbox(10*time.Second).doRequestWithRedialHook(ctx, http.MethodPost, url, func() { t.Error("hook ran") }) //nolint:bodyclose // fails without a response
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.EqualValues(t, 1, attempts)
	})
}

func TestEnvdRedialHook(t *testing.T) {
	t.Parallel()

	slot, err := network.NewSlot("hook-test", 1, network.Config{}, network.NewNoopEgressProxy())
	require.NoError(t, err)

	t.Run("nil sandbox or missing slot returns nil", func(t *testing.T) {
		t.Parallel()
		var nilSandbox *Sandbox
		assert.Nil(t, nilSandbox.envdRedialHook(t.Context()))
		assert.Nil(t, (&Sandbox{}).envdRedialHook(t.Context()))
		assert.Nil(t, (&Sandbox{Resources: &Resources{}}).envdRedialHook(t.Context()))
	})

	t.Run("valid slot returns lease-bound hook", func(t *testing.T) {
		t.Parallel()
		s := &Sandbox{Resources: &Resources{Slot: slot}}
		hook := s.envdRedialHook(t.Context())
		require.NotNil(t, hook)

		// After advancing the slot lease generation (slot return/reuse),
		// invoking the old hook must be a safe no-op without touching netns.
		slot.AdvanceLeaseGeneration()
		assert.NotPanics(t, hook)
	})
}
