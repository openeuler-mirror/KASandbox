package cube

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func connectEnvelope(flags byte, payload string) []byte {
	raw := []byte(payload)
	header := make([]byte, 5)
	header[0] = flags
	header[1] = byte(len(raw) >> 24)
	header[2] = byte(len(raw) >> 16)
	header[3] = byte(len(raw) >> 8)
	header[4] = byte(len(raw))
	return append(header, raw...)
}

func TestExecSyncViaEnvd(t *testing.T) {
	const wantToken = "test-envd-token-69"
	var gotPath string
	var gotAuth string
	var gotAccessToken string
	var gotInitToken string
	var gotInitTimestamp string
	var gotBody []byte
	var tokenSet bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/init":
			var body struct {
				AccessToken string `json:"accessToken"`
				Timestamp   string `json:"timestamp"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotInitToken = body.AccessToken
			gotInitTimestamp = body.Timestamp
			tokenSet = body.AccessToken != ""
			w.WriteHeader(http.StatusNoContent)
			return
		case r.URL.Path == "/process.Process/Start":
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotAccessToken = r.Header.Get(envdAccessTokenHeader)
			gotBody, _ = io.ReadAll(r.Body)
			if tokenSet && gotAccessToken != gotInitToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", envdConnectContentType)
			stdout := base64.StdEncoding.EncodeToString([]byte("hi\n"))
			_, _ = w.Write(connectEnvelope(0, `{"event":{"data":{"stdout":"`+stdout+`"}}}`))
			_, _ = w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`))
			_, _ = w.Write(connectEnvelope(envdConnectEndStream, `{}`))
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fake := &fakeClient{}
	eng := newTestEngine(t, fake)
	// httptest is host:port; cube always dials SandboxIP:49983. Rewrite host.
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	req := podRequest()
	req.Config.Annotations[annEnvdAccessToken] = wantToken
	if _, err := eng.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	pod, ok := eng.get("uid-1")
	if !ok || pod.EnvdAccessToken != wantToken || gotInitToken != wantToken {
		t.Fatalf("explicit token create stored=%q init=%q ok=%v", pod.EnvdAccessToken, gotInitToken, ok)
	}
	if gotInitTimestamp == "" {
		t.Fatal("expected timestamp on /init")
	}

	created, err := eng.CreateContainer(context.Background(), &runtime.CreateContainerRequest{
		PodSandboxId: "uid-1",
		Config:       &runtime.ContainerConfig{Metadata: &runtime.ContainerMetadata{Name: "app"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.StartContainer(context.Background(), &runtime.StartContainerRequest{ContainerId: created.ContainerId}); err != nil {
		t.Fatal(err)
	}

	resp, err := eng.ExecSync(context.Background(), &runtime.ExecSyncRequest{
		ContainerId: created.ContainerId,
		Cmd:         []string{"echo", "hi"},
		Timeout:     5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 0 || string(resp.Stdout) != "hi\n" {
		t.Fatalf("exec response = exit=%d stdout=%q stderr=%q", resp.ExitCode, resp.Stdout, resp.Stderr)
	}
	if len(fake.execs) != 0 {
		t.Fatalf("CubeboxMgr.Exec should not be used, got %+v", fake.execs)
	}
	if gotPath != "/process.Process/Start" {
		t.Fatalf("path = %q", gotPath)
	}
	if !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("auth = %q", gotAuth)
	}
	if gotAccessToken != wantToken {
		t.Fatalf("X-Access-Token = %q, want %q", gotAccessToken, wantToken)
	}
	// Request body is Connect-framed JSON.
	if len(gotBody) < 5 {
		t.Fatalf("body too short: %d", len(gotBody))
	}
	var start envdStartRequest
	if err := json.Unmarshal(gotBody[5:], &start); err != nil {
		t.Fatalf("decode start body: %v body=%q", err, gotBody[5:])
	}
	if start.Process.Cmd != "/bin/bash" || len(start.Process.Args) < 3 || start.Process.Args[2] != "echo hi" {
		t.Fatalf("process = %+v", start.Process)
	}
}

func TestExecSyncNativeCreateOmitsToken(t *testing.T) {
	var gotInitToken string
	var gotAccessToken string
	var initCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/init":
			initCalls++
			var body struct {
				AccessToken string `json:"accessToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotInitToken = body.AccessToken
			w.WriteHeader(http.StatusNoContent)
			return
		case r.URL.Path == "/process.Process/Start":
			gotAccessToken = r.Header.Get(envdAccessTokenHeader)
			w.Header().Set("Content-Type", envdConnectContentType)
			stdout := base64.StdEncoding.EncodeToString([]byte("ok\n"))
			_, _ = w.Write(connectEnvelope(0, `{"event":{"data":{"stdout":"`+stdout+`"}}}`))
			_, _ = w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`))
			_, _ = w.Write(connectEnvelope(envdConnectEndStream, `{}`))
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	if _, err := eng.RunPodSandbox(context.Background(), podRequest()); err != nil {
		t.Fatal(err)
	}
	pod, ok := eng.get("uid-1")
	if !ok || pod.EnvdAccessToken != "" || initCalls != 0 || gotInitToken != "" {
		t.Fatalf("native create token=%q initCalls=%d initToken=%q ok=%v", pod.EnvdAccessToken, initCalls, gotInitToken, ok)
	}

	created, err := eng.CreateContainer(context.Background(), &runtime.CreateContainerRequest{
		PodSandboxId: "uid-1",
		Config:       &runtime.ContainerConfig{Metadata: &runtime.ContainerMetadata{Name: "app"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.StartContainer(context.Background(), &runtime.StartContainerRequest{ContainerId: created.ContainerId}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ExecSync(context.Background(), &runtime.ExecSyncRequest{
		ContainerId: created.ContainerId,
		Cmd:         []string{"true"},
		Timeout:     2,
	}); err != nil {
		t.Fatal(err)
	}
	if gotAccessToken != "" {
		t.Fatalf("X-Access-Token = %q, want empty", gotAccessToken)
	}
}

func TestResumePostsTimestampWithoutToken(t *testing.T) {
	var mu sync.Mutex
	var inits []struct {
		token string
		ts    string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/init" {
			var body struct {
				AccessToken string `json:"accessToken"`
				Timestamp   string `json:"timestamp"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			inits = append(inits, struct {
				token string
				ts    string
			}{body.AccessToken, body.Timestamp})
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	fake := &fakeClient{}
	eng := newTestEngine(t, fake)
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	if _, err := eng.RunPodSandbox(context.Background(), podRequest()); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Pause(context.Background(), "uid-1"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	inits = nil
	mu.Unlock()

	if _, err := eng.RunPodSandbox(context.Background(), podRequest()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(inits) != 1 {
		t.Fatalf("resume /init count = %d, want 1", len(inits))
	}
	if inits[0].token != "" {
		t.Fatalf("resume accessToken = %q, want empty", inits[0].token)
	}
	if inits[0].ts == "" {
		t.Fatal("resume /init missing timestamp")
	}
}

func TestEnvdRejectsExecWithoutToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/init" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get(envdAccessTokenHeader) == "" || r.Header.Get(envdAccessTokenHeader) == "rejected-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	if _, err := eng.RunPodSandbox(context.Background(), podRequest()); err != nil {
		t.Fatal(err)
	}
	// Token is already installed, and envd rejects it.
	eng.mu.Lock()
	p := eng.pods["uid-1"]
	p.EnvdAccessToken = "rejected-token"
	p.ContainerID = "uid-1-c"
	p.ContainerState = ctrRunning
	eng.mu.Unlock()

	_, err := eng.ExecSync(context.Background(), &runtime.ExecSyncRequest{
		ContainerId: "uid-1-c",
		Cmd:         []string{"id"},
		Timeout:     2,
	})
	if err == nil {
		t.Fatal("expected unauthorized exec to fail")
	}
}

type rewriteHostTransport struct {
	base http.RoundTripper
	host string
}

func (t rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = t.host
	clone.Host = t.host
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestParseEnvdProcessStreamExitZeroOmitted(t *testing.T) {
	var buf bytes.Buffer
	// proto3 JSON may omit exitCode=0; recover from status / exited.
	_, _ = buf.Write(connectEnvelope(0, `{"event":{"end":{"exited":true,"status":"exit status 0"}}}`))
	_, _ = buf.Write(connectEnvelope(envdConnectEndStream, `{}`))
	result, _, err := parseEnvdProcessStream(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit = %d", result.ExitCode)
	}
}

func TestParseEnvdProcessStreamCapsOutput(t *testing.T) {
	prev := envdMaxExecOutputBytes
	envdMaxExecOutputBytes = 8
	t.Cleanup(func() { envdMaxExecOutputBytes = prev })

	chunk := base64.StdEncoding.EncodeToString([]byte("abcdefghij")) // 10 bytes
	var buf bytes.Buffer
	_, _ = buf.Write(connectEnvelope(0, `{"event":{"data":{"stdout":"`+chunk+`"}}}`))
	_, _ = buf.Write(connectEnvelope(0, `{"event":{"data":{"stdout":"`+chunk+`"}}}`))
	_, _ = buf.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`))
	_, _ = buf.Write(connectEnvelope(envdConnectEndStream, `{}`))

	result, _, err := parseEnvdProcessStream(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit = %d", result.ExitCode)
	}
	if got := len(result.Stdout) + len(result.Stderr); got != 8 {
		t.Fatalf("retained = %d, want 8 (stdout=%q stderr=%q)", got, result.Stdout, result.Stderr)
	}
	if string(result.Stdout) != "abcdefgh" {
		t.Fatalf("stdout = %q", result.Stdout)
	}
}

func TestExecSyncTimeoutKillsGuestTree(t *testing.T) {
	const wantPID = 42
	var mu sync.Mutex
	var killScripts []string
	var signals []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/process.Process/Start":
			body, _ := io.ReadAll(r.Body)
			payload := body
			if len(body) >= 5 {
				payload = body[5:]
			}
			var start envdStartRequest
			_ = json.Unmarshal(payload, &start)
			script := ""
			if len(start.Process.Args) > 0 {
				script = start.Process.Args[len(start.Process.Args)-1]
			}
			if strings.Contains(script, "killtree") {
				mu.Lock()
				killScripts = append(killScripts, script)
				mu.Unlock()
				w.Header().Set("Content-Type", envdConnectContentType)
				_, _ = w.Write(connectEnvelope(0, `{"event":{"start":{"pid":99}}}`))
				_, _ = w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":1,"exited":true,"status":"exit status 1"}}}`))
				_, _ = w.Write(connectEnvelope(envdConnectEndStream, `{}`))
				return
			}
			w.Header().Set("Content-Type", envdConnectContentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(connectEnvelope(0, `{"event":{"start":{"pid":42}}}`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		case "/process.Process/SendSignal":
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("signal content-type = %q", got)
			}
			var body struct {
				Process struct {
					PID int `json:"pid"`
				} `json:"process"`
				Signal string `json:"signal"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Signal != "SIGNAL_SIGKILL" {
				t.Errorf("signal = %q", body.Signal)
			}
			mu.Lock()
			signals = append(signals, body.Process.PID)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := eng.execViaEnvd(ctx, "10.0.0.8", "tok", []string{"sleep", "30"}, 30)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(killScripts) != 1 || !strings.Contains(killScripts[0], "pid=42") || !strings.Contains(killScripts[0], "/proc/") || !strings.Contains(killScripts[0], "exit 2") {
		t.Fatalf("kill script = %#v", killScripts)
	}
	if len(signals) != 1 || signals[0] != wantPID {
		t.Fatalf("signals = %#v", signals)
	}
}

func TestExecSyncTimeoutSkipsSignalWhenTreeConfirms(t *testing.T) {
	var mu sync.Mutex
	var signals int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/process.Process/Start":
			body, _ := io.ReadAll(r.Body)
			payload := body
			if len(body) >= 5 {
				payload = body[5:]
			}
			if strings.Contains(string(payload), "killtree") {
				w.Header().Set("Content-Type", envdConnectContentType)
				_, _ = w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`))
				_, _ = w.Write(connectEnvelope(envdConnectEndStream, `{}`))
				return
			}
			w.Header().Set("Content-Type", envdConnectContentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(connectEnvelope(0, `{"event":{"start":{"pid":42}}}`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		case "/process.Process/SendSignal":
			mu.Lock()
			signals++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := eng.execViaEnvd(ctx, "10.0.0.8", "tok", []string{"sleep", "30"}, 30)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "not confirmed dead") {
		t.Fatalf("confirmed tree kill was reported unconfirmed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if signals != 0 {
		t.Fatalf("SendSignal calls = %d, want 0", signals)
	}
}

func TestExecSyncZeroTimeoutDoesNotKill(t *testing.T) {
	prev := envdDefaultTimeout
	envdDefaultTimeout = 200 * time.Millisecond
	t.Cleanup(func() { envdDefaultTimeout = prev })

	var kills int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "killtree") || r.URL.Path == "/process.Process/SendSignal" {
			kills++
			http.Error(w, "should not kill", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", envdConnectContentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(connectEnvelope(0, `{"event":{"start":{"pid":42}}}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	_, err := eng.execViaEnvd(context.Background(), "10.0.0.8", "tok", []string{"sleep", "30"}, 0)
	if status.Code(err) != codes.DeadlineExceeded || !strings.Contains(err.Error(), "CRI timeout was 0") {
		t.Fatalf("err = %v", err)
	}
	if kills != 0 {
		t.Fatalf("kill attempts = %d", kills)
	}
}

func TestExecSyncCancelWithZeroTimeoutStillKills(t *testing.T) {
	var kills int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "killtree") {
			kills++
			w.Header().Set("Content-Type", envdConnectContentType)
			_, _ = w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true,"status":"exit status 0"}}}`))
			_, _ = w.Write(connectEnvelope(envdConnectEndStream, `{}`))
			return
		}
		w.Header().Set("Content-Type", envdConnectContentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(connectEnvelope(0, `{"event":{"start":{"pid":42}}}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := eng.execViaEnvd(ctx, "10.0.0.8", "tok", []string{"sleep", "30"}, 0)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "CRI timeout was 0") {
		t.Fatalf("parent cancel was treated as an internal read deadline: %v", err)
	}
	if kills != 1 {
		t.Fatalf("kill attempts = %d", kills)
	}
}

func TestExecSyncTimeoutReportsUnconfirmedKill(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/process.Process/Start" {
			body, _ := io.ReadAll(r.Body)
			payload := body
			if len(body) >= 5 {
				payload = body[5:]
			}
			if strings.Contains(string(payload), "killtree") {
				http.Error(w, "kill failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", envdConnectContentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(connectEnvelope(0, `{"event":{"start":{"pid":42}}}`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		http.Error(w, "signal failed", http.StatusInternalServerError)
	}))
	defer srv.Close()

	eng := newTestEngine(t, &fakeClient{})
	eng.envdHTTP = &http.Client{Transport: rewriteHostTransport{
		base: srv.Client().Transport,
		host: strings.TrimPrefix(srv.URL, "http://"),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := eng.execViaEnvd(ctx, "10.0.0.8", "tok", []string{"sleep", "30"}, 30)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("err = %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "not confirmed dead") || !strings.Contains(err.Error(), "42") {
		t.Fatalf("err = %v", err)
	}
}

func TestShellQuoteArgs(t *testing.T) {
	if got := shellQuoteArgs([]string{"echo", "a b"}); got != "echo 'a b'" {
		t.Fatalf("got %q", got)
	}
}

func TestExecSyncRequiresRunningContainer(t *testing.T) {
	eng := newTestEngine(t, &fakeClient{})
	if _, err := eng.RunPodSandbox(context.Background(), podRequest()); err != nil {
		t.Fatal(err)
	}
	_, err := eng.ExecSync(context.Background(), &runtime.ExecSyncRequest{
		ContainerId: "missing",
		Cmd:         []string{"true"},
	})
	if err == nil {
		t.Fatal("expected not found")
	}
}
