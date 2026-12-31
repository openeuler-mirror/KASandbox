package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/proxy/pool"
)

// heldBody holds back any read past the data of the request body until the
// client has the start of the response.
type heldBody struct {
	io.ReadCloser

	remaining       int
	responseStarted <-chan struct{}
}

func (b *heldBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		<-b.responseStarted

		return b.ReadCloser.Read(p)
	}

	n, err := b.ReadCloser.Read(p)
	b.remaining -= n
	if b.remaining == 0 {
		err = nil // The body may end here, but leave that to the held read.
	}

	return n, err
}

// envd starts to answer as soon as it has read the request message. The proxy
// may still be looking for the end of the request body by then, and has to keep
// the response going all the same.
func TestProxyKeepsResponseThatStartsBeforeRequestBodyEnds(t *testing.T) {
	t.Parallel()

	message := dataEnvelope(`{"cmd":"true"}`)
	start, end := dataEnvelope(`{"start":{}}`), dataEnvelope(`{"end":{}}`)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	responseStarted := make(chan struct{})
	wroteRequest := make(chan error, 1)

	var lisCfg net.ListenConfig
	backendListener, err := lisCfg.Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	backend := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, readErr := io.ReadFull(r.Body, make([]byte, len(message)))
			assert.NoError(t, readErr)

			w.Header().Set("Content-Type", "application/connect+json")
			_, writeErr := w.Write(start)
			assert.NoError(t, writeErr)
			assert.NoError(t, http.NewResponseController(w).Flush())

			// If the proxy failed to send the request, it is about to drop this
			// connection. Wait for that, so that the response cannot win the race.
			if proxyErr := <-wroteRequest; proxyErr != nil {
				<-r.Context().Done()

				return
			}

			_, writeErr = w.Write(end)
			assert.NoError(t, writeErr)
		}),
	}
	go func() { _ = backend.Serve(backendListener) }()
	t.Cleanup(func() { _ = backend.Close() })

	proxy := New(0, SandboxProxyRetries, 20*time.Second, func(r *http.Request) (*pool.Destination, error) {
		r.Body = &heldBody{ReadCloser: r.Body, remaining: len(message), responseStarted: responseStarted}

		return &pool.Destination{
			Url:           &url.URL{Scheme: "http", Host: backendListener.Addr().String()},
			SandboxId:     "sbx-1",
			RequestLogger: logger.NewNopLogger(),
			ConnectionKey: "early-response-backend",
		}, nil
	}, nil, true)
	proxy.BaseContext = func(net.Listener) context.Context {
		return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { wroteRequest <- info.Err },
		})
	}

	proxyListener, err := lisCfg.Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() { _ = proxy.Serve(proxyListener) }()
	t.Cleanup(func() { _ = proxy.Close() })

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://%s/process.Process/Start", proxyListener.Addr()), bytes.NewReader(message))
	require.NoError(t, err)

	resp, err := testHTTPClient(t).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	first := make([]byte, len(start))
	_, err = io.ReadFull(resp.Body, first)
	require.NoError(t, err)
	assert.Equal(t, string(start), string(first))

	close(responseStarted)

	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, string(end), string(rest), "the response should not be cut short")
}
