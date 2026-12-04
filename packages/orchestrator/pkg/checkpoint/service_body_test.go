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

// newBodyTestService returns a service with one running sandbox without Firecracker: the checkpoint guard refuses
// create and restore with 412 first, so a 412 means the request got past the body read.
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

// serveRecorded fails the test when the request gets no answer within 5 s, as a handler waiting for a lock would.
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

func TestCheckpointRequestBodiesStillParse(t *testing.T) {
	t.Parallel()
	svc, sbx := newBodyTestService(t)
	camel := commitTestEntry(t, svc, sbx)
	snake := commitTestEntry(t, svc, sbx)
	atLimit := paddedBody(t, maxRequestBody)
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
		{name: "delete at the limit", method: deleteMethod, body: atLimit, wantStatus: http.StatusNotFound, wantCode: "not_found", wantMsg: "checkpoint ckpt_1 not found"},
		{name: "delete without id", method: deleteMethod, body: `{}`, wantStatus: http.StatusBadRequest, wantCode: "invalid_argument", wantMsg: "checkpoint_id is required"},
		{name: "delete empty body", method: deleteMethod, body: ``, wantStatus: http.StatusBadRequest, wantCode: "invalid_argument", wantMsg: "failed to parse request: unexpected end of JSON input"},
		// A create body is parsed only past the guard, whose refusal comes first.
		{name: "create at the limit", method: createMethod, body: atLimit, wantStatus: http.StatusPreconditionFailed, wantCode: "failed_precondition"},
		{name: "create empty body", method: createMethod, body: ``, wantStatus: http.StatusPreconditionFailed, wantCode: "failed_precondition"},
		{name: "restore", method: restoreMethod, body: `{"checkpointId":"ckpt_1"}`, wantStatus: http.StatusPreconditionFailed, wantCode: "failed_precondition"},
	}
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

func TestCheckpointRequestBodyOverTheWire(t *testing.T) { //nolint:paralleltest // changes requestReadTimeout, which every request reads
	saved := requestReadTimeout
	requestReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { requestReadTimeout = saved })
	svc, sbx := newBodyTestService(t)
	ctxErrs := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.ServeCheckpoint(w, r, sbx.Runtime.SandboxID)
		select {
		case ctxErrs <- r.Context().Err():
		default:
		}
	}))
	t.Cleanup(srv.Close)
	t.Run("deadline is cleared after a body", func(t *testing.T) {
		// Hold the store lock so the delete runs long after its body was read: a deadline left armed would fail the
		// server's background read of the connection and cancel the request context.
		unlock := svc.store.LockSandbox(sbx.LifecycleID)
		go func() {
			time.Sleep(4 * requestReadTimeout)
			unlock()
		}()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+rpcPrefix+deleteMethod, strings.NewReader(`{"checkpointId":"ckpt_1"}`))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		require.NoError(t, <-ctxErrs, "the request context was cancelled")
	})
	for _, method := range []string{deleteMethod, createMethod, restoreMethod} { //nolint:paralleltest // shares the shortened deadline above
		t.Run("stalled body "+method, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			_, err = fmt.Fprintf(conn, "POST %s%s HTTP/1.1\r\nHost: sandbox\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n%s",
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
			// The server must hang up after answering, as the rest of the request cannot be read as the next one.
			_, err = io.Copy(io.Discard, br)
			require.NoError(t, err, "the server kept the connection open")
		})
	}
}
