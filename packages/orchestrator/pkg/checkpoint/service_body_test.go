//go:build linux

package checkpoint

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/shared/pkg/id"
)

// newBodyTestService returns a service with one running sandbox. The sandbox
// has no Firecracker process, so the checkpoint guard refuses create and
// restore with 412 as its first step: a 412 means the request got past the
// body read, anything else that it did not.
func newBodyTestService(t *testing.T) (*Service, *sandbox.Sandbox) {
	t.Helper()

	slot, err := network.NewSlot("test", 1, network.Config{}, network.NoopEgressProxy{})
	require.NoError(t, err)

	sbx := &sandbox.Sandbox{
		Metadata: &sandbox.Metadata{
			Config:  sandbox.NewConfig(sandbox.Config{}),
			Runtime: sandbox.RuntimeMetadata{SandboxID: id.Generate()},
		},
		Resources:   &sandbox.Resources{Slot: slot},
		LifecycleID: id.Generate(),
	}

	sandboxes := sandbox.NewSandboxesMap()
	sandboxes.MarkRunning(t.Context(), sbx)

	store, err := NewStore(t.TempDir())
	require.NoError(t, err)

	return NewService(store, sandboxes), sbx
}

// commitTestEntry adds a visible checkpoint to the sandbox's store.
func commitTestEntry(t *testing.T, svc *Service, sbx *sandbox.Sandbox) *Entry {
	t.Helper()

	e, err := svc.store.Prepare(sbx.LifecycleID, "", "")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(e.TempSnapfile(), []byte("snapshot"), 0o600))
	require.NoError(t, os.WriteFile(e.TempMemDiff(), []byte("memory"), 0o600))
	require.NoError(t, svc.store.Commit(e, MemModeFull, nil))

	return e
}

type errorReply struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func decodeReply(t *testing.T, body io.Reader) errorReply {
	t.Helper()

	var reply errorReply
	require.NoError(t, json.NewDecoder(body).Decode(&reply))

	return reply
}

// serveRecorded runs one request through ServeCheckpoint and fails the test
// when it does not answer within a few seconds, as a handler waiting for a
// lock would not.
func serveRecorded(t *testing.T, svc *Service, sbx *sandbox.Sandbox, method string, body string) *httptest.ResponseRecorder {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://sandbox"+rpcPrefix+method, strings.NewReader(body))
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.ServeCheckpoint(w, r, sbx.Runtime.SandboxID)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not answer", method)
	}

	return w
}

// paddedBody returns a delete request of exactly n bytes that parses.
func paddedBody(t *testing.T, n int) string {
	t.Helper()

	const head, tail = `{"checkpointId":"ckpt_1","pad":"`, `"}`
	require.Greater(t, n, len(head)+len(tail))

	return head + strings.Repeat("a", n-len(head)-len(tail)) + tail
}

func TestCheckpointRequestBodyIsBoundedBeforeAnyLock(t *testing.T) {
	t.Parallel()

	svc, sbx := newBodyTestService(t)

	// A delete that got as far as the store lock would wait here for good.
	t.Cleanup(svc.store.LockSandbox(sbx.LifecycleID))

	// Well-formed JSON, so only its size can stop it.
	oversized := paddedBody(t, maxRequestBody+1)

	for _, method := range []string{createMethod, restoreMethod, deleteMethod} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			w := serveRecorded(t, svc, sbx, method, oversized)

			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
			reply := decodeReply(t, w.Body)
			assert.Equal(t, "resource_exhausted", reply.Code)
			assert.Equal(t, fmt.Sprintf("request is larger than %d bytes", maxRequestBody), reply.Message)
		})
	}
}

func TestCheckpointRequestBodyAtTheLimitIsRead(t *testing.T) {
	t.Parallel()

	svc, sbx := newBodyTestService(t)
	atLimit := paddedBody(t, maxRequestBody)

	w := serveRecorded(t, svc, sbx, deleteMethod, atLimit)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "not_found", decodeReply(t, w.Body).Code)

	w = serveRecorded(t, svc, sbx, createMethod, atLimit)
	assert.Equal(t, http.StatusPreconditionFailed, w.Code)
}

func TestCheckpointRequestBodiesStillParse(t *testing.T) {
	t.Parallel()

	svc, sbx := newBodyTestService(t)
	camel := commitTestEntry(t, svc, sbx)
	snake := commitTestEntry(t, svc, sbx)

	tests := []struct {
		name       string
		method     string
		body       string
		wantStatus int
		wantCode   string
		wantMsg    string
	}{
		{name: "delete camelCase id", method: deleteMethod, body: `{"checkpointId":"` + camel.ID + `"}`, wantStatus: http.StatusOK},
		{name: "delete proto field name", method: deleteMethod, body: `{"checkpoint_id":"` + snake.ID + `"}`, wantStatus: http.StatusOK},
		{name: "delete unknown id", method: deleteMethod, body: `{"checkpointId":"ckpt_1"}`, wantStatus: http.StatusNotFound, wantCode: "not_found", wantMsg: "checkpoint ckpt_1 not found"},
		{name: "delete without id", method: deleteMethod, body: `{}`, wantStatus: http.StatusBadRequest, wantCode: "invalid_argument", wantMsg: "checkpoint_id is required"},
		{name: "delete empty body", method: deleteMethod, body: ``, wantStatus: http.StatusBadRequest, wantCode: "invalid_argument", wantMsg: "failed to parse request: unexpected end of JSON input"},
		{name: "delete not json", method: deleteMethod, body: `nope`, wantStatus: http.StatusBadRequest, wantCode: "invalid_argument", wantMsg: "failed to parse request: invalid character 'o' in literal null (expecting 'u')"},
		{name: "delete path in id", method: deleteMethod, body: `{"checkpointId":"../x"}`, wantStatus: http.StatusBadRequest, wantCode: "invalid_argument", wantMsg: `invalid checkpoint id: id "../x" contains path separators`},
		// An empty create is valid, and a malformed one is parsed only past
		// the guard, so the guard's refusal still comes first for both.
		{name: "create empty body", method: createMethod, body: ``, wantStatus: http.StatusPreconditionFailed, wantCode: "failed_precondition"},
		{name: "create not json", method: createMethod, body: `nope`, wantStatus: http.StatusPreconditionFailed, wantCode: "failed_precondition"},
		{name: "restore", method: restoreMethod, body: `{"checkpointId":"ckpt_1"}`, wantStatus: http.StatusPreconditionFailed, wantCode: "failed_precondition"},
	}

	// Both checkpoints are gone once every case has run.
	t.Cleanup(func() { assert.Empty(t, svc.store.List(sbx.LifecycleID)) })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := serveRecorded(t, svc, sbx, tt.method, tt.body)

			assert.Equal(t, tt.wantStatus, w.Code)
			if tt.wantStatus == http.StatusOK {
				assert.JSONEq(t, `{"success":true}`, w.Body.String())

				return
			}

			reply := decodeReply(t, w.Body)
			assert.Equal(t, tt.wantCode, reply.Code)
			if tt.wantMsg != "" {
				assert.Equal(t, tt.wantMsg, reply.Message)
			}
		})
	}
}

// TestCheckpointRequestBodyOverTheWire runs the service behind a real HTTP/1.1
// server, as the sandbox proxy does, with the read deadline shortened.
func TestCheckpointRequestBodyOverTheWire(t *testing.T) { //nolint:paralleltest // changes requestReadTimeout, which every request reads
	saved := requestReadTimeout
	requestReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { requestReadTimeout = saved })

	svc, sbx := newBodyTestService(t)

	// lingerHeader keeps the handler running for several deadlines after the
	// service answered, standing in for a create or restore that takes long.
	const lingerHeader = "X-Test-Linger"
	ctxErrs := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.ServeCheckpoint(w, r, sbx.Runtime.SandboxID)
		if r.Header.Get(lingerHeader) != "" {
			time.Sleep(4 * requestReadTimeout)
		}
		select {
		case ctxErrs <- r.Context().Err():
		default:
		}
	}))
	t.Cleanup(srv.Close)

	// A deadline left armed fails the server's own read of the connection,
	// which watches for the client going away, and that cancels the request
	// context.
	requireContextKept := func(t *testing.T, req *http.Request, wantStatus int) {
		t.Helper()

		for len(ctxErrs) > 0 {
			<-ctxErrs
		}

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, wantStatus, resp.StatusCode)
		require.NoError(t, <-ctxErrs, "the request context was cancelled")
	}

	dial := func(t *testing.T) net.Conn {
		t.Helper()

		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

		return conn
	}

	// The server must hang up after answering: what is left of the request
	// cannot be read as the next one.
	requireClosed := func(t *testing.T, conn net.Conn, br *bufio.Reader) {
		t.Helper()

		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		_, err := io.Copy(io.Discard, br)
		require.NoError(t, err, "the server kept the connection open")
	}

	t.Run("deadline is cleared after a body", func(t *testing.T) {
		// Hold the store lock for several deadlines, so the delete is still
		// running long after its body was read.
		unlock := svc.store.LockSandbox(sbx.LifecycleID)
		go func() {
			time.Sleep(4 * requestReadTimeout)
			unlock()
		}()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+rpcPrefix+deleteMethod, strings.NewReader(`{"checkpointId":"ckpt_1"}`))
		require.NoError(t, err)
		requireContextKept(t, req, http.StatusNotFound)
	})

	t.Run("deadline is cleared after an empty body", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+rpcPrefix+createMethod, http.NoBody)
		require.NoError(t, err)
		req.Header.Set(lingerHeader, "1")
		requireContextKept(t, req, http.StatusPreconditionFailed)
	})

	for _, method := range []string{deleteMethod, createMethod, restoreMethod} { //nolint:paralleltest // shares the shortened deadline above
		t.Run("stalled body "+method, func(t *testing.T) {
			conn := dial(t)
			_, err := fmt.Fprintf(conn, "POST %s%s HTTP/1.1\r\nHost: sandbox\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n%s",
				rpcPrefix, method, `{"checkpointId":"ckpt_1"`)
			require.NoError(t, err)

			start := time.Now()
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			require.NoError(t, err, "no answer to a stalled body")
			defer resp.Body.Close()

			assert.GreaterOrEqual(t, time.Since(start), requestReadTimeout/2)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			reply := decodeReply(t, resp.Body)
			assert.Equal(t, "invalid_argument", reply.Code)
			assert.Contains(t, reply.Message, "failed to read request: ")
			assert.Contains(t, reply.Message, os.ErrDeadlineExceeded.Error())

			requireClosed(t, conn, br)
		})
	}

	t.Run("endless chunked body", func(t *testing.T) {
		conn := dial(t)
		_, err := fmt.Fprintf(conn, "POST %s%s HTTP/1.1\r\nHost: sandbox\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n",
			rpcPrefix, deleteMethod)
		require.NoError(t, err)

		// Keep sending until the server hangs up, up to a cap far past
		// anything the server should take in.
		const capBytes = 64 << 20
		chunk := fmt.Sprintf("%x\r\n%s\r\n", 4096, strings.Repeat("a", 4096))
		sent := make(chan int, 1)
		go func() {
			n := 0
			for n < capBytes {
				if _, err := io.WriteString(conn, chunk); err != nil {
					break
				}
				n += 4096
			}
			sent <- n
		}()

		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		require.NoError(t, err, "no answer to an endless body")
		defer resp.Body.Close()

		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		assert.Equal(t, "resource_exhausted", decodeReply(t, resp.Body).Code)

		requireClosed(t, conn, br)
		select {
		case n := <-sent:
			assert.Less(t, n, capBytes)
		case <-time.After(5 * time.Second):
			t.Fatal("the server kept reading the body")
		}
	})
}

// The deadline is set and cleared through the ResponseWriter. One that cannot
// do that (http.ErrNotSupported) is not an error: the body is still read, and
// the size limit still holds (the tests above run on a recorder too).
func TestReadRequestBodyWithoutDeadlineSupport(t *testing.T) {
	t.Parallel()

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://sandbox"+rpcPrefix+deleteMethod, strings.NewReader(`{"checkpointId":"ckpt_1"}`))
	w := httptest.NewRecorder()

	body, err := readRequestBody(w, r)
	require.NoError(t, err)
	assert.JSONEq(t, `{"checkpointId":"ckpt_1"}`, string(body))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Body.String())
}
