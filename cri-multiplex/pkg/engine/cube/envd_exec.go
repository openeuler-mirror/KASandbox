package cube

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	envdprocess "github.com/cri-multiplex/pkg/envd/process"
)

const (
	envdHTTPPort           = 49983
	envdConnectProtoVer    = "1"
	envdConnectContentType = "application/connect+json"
	envdConnectEndStream   = byte(0x02)
	envdConnectCompressed  = byte(0x01)
	envdMaxEnvelopeSize    = 64 * 1024 * 1024
	// Default cap for combined stdout+stderr retained in memory for ExecSync.
	// Matches the default gRPC max message size so a runaway guest command
	// cannot OOM cri-multiplex (KASandbox #67).
	envdMaxExecOutputBytesDefault = 16 * 1024 * 1024
	envdDefaultUser               = "root"
	envdInitRetryDelay            = 50 * time.Millisecond
	envdAccessTokenHeader         = "X-Access-Token"
	envdKillTimeout               = 5 * time.Second
)

// Overridable in tests.
var (
	envdMaxExecOutputBytes = envdMaxExecOutputBytesDefault
	envdDefaultTimeout     = 60 * time.Second
)

// errGuestPIDMismatch means /proc/<pid> still exists but is not the bash
// command this ExecSync started. The pid was reused, so neither the tree
// walk nor SendSignal may touch it.
var errGuestPIDMismatch = errors.New("guest pid no longer matches the exec command")

type envdStartRequest struct {
	Process envdProcessConfig `json:"process"`
	Stdin   *bool             `json:"stdin,omitempty"`
}

type envdProcessConfig struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args"`
	Envs map[string]string `json:"envs"`
	Cwd  string            `json:"cwd,omitempty"`
}

type envdStartResponse struct {
	Event *envdProcessEvent `json:"event"`
}

type envdProcessEvent struct {
	Start *struct {
		PID int `json:"pid"`
	} `json:"start,omitempty"`
	Data *struct {
		Stdout string `json:"stdout,omitempty"`
		Stderr string `json:"stderr,omitempty"`
	} `json:"data,omitempty"`
	End *envdEndEvent `json:"end,omitempty"`
}

type envdEndEvent struct {
	ExitCode      *int   `json:"exitCode,omitempty"`
	ExitCodeSnake *int   `json:"exit_code,omitempty"`
	Exited        bool   `json:"exited,omitempty"`
	Status        string `json:"status,omitempty"`
	Error         string `json:"error,omitempty"`
}

type envdExecResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int32
}

func (e *Engine) envdClient() *http.Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.envdHTTP != nil {
		return e.envdHTTP
	}
	e.envdHTTP = &http.Client{}
	return e.envdHTTP
}

// explicitEnvdAccessToken returns a caller-supplied token only. It never
// generates one: native Cubelet create leaves envd unlocked unless the
// annotation is set (see #69 vs aligning with CubeMaster).
func explicitEnvdAccessToken(annotations map[string]string, existing string) string {
	if existing = strings.TrimSpace(existing); existing != "" {
		return existing
	}
	if annotations != nil {
		if tok := strings.TrimSpace(annotations[annEnvdAccessToken]); tok != "" {
			return tok
		}
	}
	return ""
}

// postEnvdInit POSTs guest envd /init. A non-empty accessToken installs that
// token. An empty token still sends timestamp so resume can correct guest
// clock drift after a long pause (TLS / logs). Cube has no MMDS.
func (e *Engine) postEnvdInit(ctx context.Context, sandboxIP, accessToken string) error {
	ip := strings.TrimSpace(sandboxIP)
	token := strings.TrimSpace(accessToken)
	if ip == "" {
		return status.Error(codes.FailedPrecondition, "sandbox has no IP for envd init")
	}

	timeout := e.cfg.Timeout
	if timeout <= 0 {
		timeout = envdDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload := map[string]any{
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	}
	if token != "" {
		payload["accessToken"] = token
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return status.Errorf(codes.Internal, "marshal envd init: %v", err)
	}

	url := fmt.Sprintf("http://%s:%d/init", ip, envdHTTPPort)
	client := e.envdClient()
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return status.Errorf(codes.Internal, "create envd init request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			// Resume / retry: already-authorized envd accepts the same token on /init.
			req.Header.Set(envdAccessTokenHeader, token)
		}

		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("envd init returned %d", resp.StatusCode)
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return status.Errorf(codes.PermissionDenied, "envd init rejected token: %v", lastErr)
			}
		} else {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return status.Errorf(codes.Unavailable, "envd init failed: %v", lastErr)
			}
			return status.Errorf(codes.DeadlineExceeded, "envd init timed out: %v", ctx.Err())
		case <-time.After(envdInitRetryDelay):
		}
	}
}

func (e *Engine) execViaEnvd(ctx context.Context, sandboxIP, accessToken string, cmd []string, timeoutSec int64) (*envdExecResult, error) {
	ip := strings.TrimSpace(sandboxIP)
	if ip == "" {
		return nil, status.Error(codes.FailedPrecondition, "sandbox has no IP for envd exec")
	}
	if len(cmd) == 0 {
		return nil, status.Error(codes.InvalidArgument, "exec command is empty")
	}

	// CRI timeout 0 means the command is not stopped. The default below is only
	// a bound on the HTTP read so a guest that never closes the stream cannot
	// pin the handler. That internal deadline must not SIGKILL the command.
	timeout := time.Duration(timeoutSec) * time.Second
	if timeout <= 0 {
		timeout = envdDefaultTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	quoted := shellQuoteArgs(cmd)
	result, pid, err := e.startEnvdProcess(execCtx, ip, accessToken, envdStartRequest{
		Process: envdProcessConfig{
			Cmd:  "/bin/bash",
			Args: []string{"-l", "-c", quoted},
			Envs: map[string]string{},
			Cwd:  "/",
		},
		Stdin: boolPtr(false),
	})
	if err != nil && execCtx.Err() != nil {
		// Re-check the parent after the call. A cancel that arrives during the
		// read must still stop the guest, including when the CRI timeout is 0.
		stopGuest := timeoutSec > 0 || ctx.Err() != nil
		if !stopGuest {
			log.Printf("[CubeEngine] envd exec hit the %s read deadline with CRI timeout 0; leaving guest pid %d running", timeout, pid)
			return nil, status.Errorf(codes.DeadlineExceeded, "envd exec read deadline exceeded after %s; command left running because the CRI timeout was 0: %v", timeout, err)
		}
		if pid > 0 {
			if killErr := e.terminateGuestProcess(ip, accessToken, pid, quoted); killErr != nil {
				return nil, status.Errorf(codes.DeadlineExceeded, "envd exec timed out; guest pid %d was not confirmed dead: %v", pid, killErr)
			}
		}
		return nil, status.Errorf(codes.DeadlineExceeded, "envd exec timed out: %v", err)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func boolPtr(v bool) *bool { return &v }

// startEnvdProcess starts one guest process and reads its Connect stream.
// pid is the envd start-event pid when one was seen, including when the
// stream is cut short by context cancellation.
func (e *Engine) startEnvdProcess(ctx context.Context, ip, accessToken string, start envdStartRequest) (*envdExecResult, int, error) {
	payload, err := json.Marshal(start)
	if err != nil {
		return nil, 0, status.Errorf(codes.Internal, "marshal envd start request: %v", err)
	}
	url := fmt.Sprintf("http://%s:%d/process.Process/Start", ip, envdHTTPPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, encodeConnectEnvelope(payload))
	if err != nil {
		return nil, 0, status.Errorf(codes.Internal, "create envd request: %v", err)
	}
	req.Header.Set("Content-Type", envdConnectContentType)
	req.Header.Set("Connect-Protocol-Version", envdConnectProtoVer)
	req.Header.Set("Connect-Content-Encoding", "identity")
	req.SetBasicAuth(envdDefaultUser, "")
	if tok := strings.TrimSpace(accessToken); tok != "" {
		req.Header.Set(envdAccessTokenHeader, tok)
	}

	resp, err := e.envdClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, status.Errorf(codes.DeadlineExceeded, "envd exec timed out: %v", err)
		}
		return nil, 0, status.Errorf(codes.Unavailable, "envd exec request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, 0, status.Errorf(codes.PermissionDenied, "envd unauthorized: %s", strings.TrimSpace(string(body)))
	}
	if resp.StatusCode >= http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, 0, status.Errorf(codes.Internal, "envd returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return parseEnvdProcessStream(resp.Body)
}

// terminateGuestProcess stops the guest process envd started for ExecSync and
// its descendants. SIGKILL on the leader alone leaves /bin/sh -c children
// running; the tree walk uses /proc parent links so it does not depend on the
// leader being its own process group. The script exits 0 only when that pid
// is gone. SendSignal runs only when the walk could not confirm that; a
// cmdline mismatch means the pid was reused and is not signaled. The caller's
// context is already cancelled, so this uses its own timeout.
func (e *Engine) terminateGuestProcess(ip, accessToken string, pid int, cmdline string) error {
	if pid <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), envdKillTimeout)
	defer cancel()
	treeErr := e.killGuestTree(ctx, ip, accessToken, pid, cmdline)
	if treeErr == nil || errors.Is(treeErr, errGuestPIDMismatch) {
		return treeErr
	}
	if sigErr := e.signalGuest(ctx, ip, accessToken, pid); sigErr != nil {
		return errors.Join(treeErr, sigErr)
	}
	return nil
}

func (e *Engine) killGuestTree(ctx context.Context, ip, accessToken string, pid int, cmdline string) error {
	result, _, err := e.startEnvdProcess(ctx, ip, accessToken, envdStartRequest{
		Process: envdProcessConfig{
			Cmd:  "/bin/bash",
			Args: []string{"-c", guestKillScript(pid, cmdline)},
			Envs: map[string]string{},
			Cwd:  "/",
		},
		Stdin: boolPtr(false),
	})
	if err != nil {
		return err
	}
	switch result.ExitCode {
	case 0:
		return nil
	case 2:
		return errGuestPIDMismatch
	default:
		return fmt.Errorf("guest kill script exited %d", result.ExitCode)
	}
}

// guestKillScript walks /proc without ps or awk. Exit 0 means pid is gone,
// exit 1 means it was still present after SIGKILL, and exit 2 means the pid
// now belongs to a different command.
func guestKillScript(pid int, cmdline string) string {
	return fmt.Sprintf(`pid=%d
want=%s
proc_state() {
  local key val
  [ -r "/proc/$1/status" ] || return 1
  while read -r key val _; do
    if [ "$key" = "State:" ]; then
      printf '%%s' "$val"
      return 0
    fi
  done < "/proc/$1/status" || true
  return 1
}
dead() {
  local st
  [ -d "/proc/$1" ] || return 0
  st=$(proc_state "$1" || true)
  case "$st" in
    Z*|X*) return 0 ;;
  esac
  return 1
}
if dead "$pid"; then
  exit 0
fi
cmd=""
while IFS= read -r -d '' part || [ -n "$part" ]; do
  cmd="$cmd $part"
done < "/proc/$pid/cmdline"
# bash -c may exec the command, so the same pid's cmdline no longer contains bash.
trimmed=${cmd# }
if [[ "$trimmed" != "$want" && "$trimmed" != *" $want" && "$trimmed" != *" $want "* ]]; then
  exit 2
fi
killtree() {
  local p="$1" d c pp
  for d in /proc/[0-9]*; do
    [ -r "$d/status" ] || continue
    c="${d#/proc/}"
    pp=""
    while read -r key val _; do
      if [ "$key" = "PPid:" ]; then
        pp="$val"
        break
      fi
    done < "$d/status" || true
    if [ "$pp" = "$p" ]; then
      killtree "$c"
    fi
  done
  kill -KILL "$p" 2>/dev/null || true
}
killtree "$pid"
# SIGKILL is delivered asynchronously: give the pid up to 1s to exit before
# reporting it as still present. read -t on an idle pipe waits without sleep(1).
for ((i = 0; i < 100; i++)); do
  if dead "$pid"; then
    exit 0
  fi
  read -r -t 0.01 _ <> <(:) || true
done
exit 1
`, pid, bashSingleQuote(cmdline))
}

func bashSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (e *Engine) signalGuest(ctx context.Context, ip, accessToken string, pid int) error {
	payload, err := protojson.Marshal(&envdprocess.SendSignalRequest{
		Process: &envdprocess.ProcessSelector{
			Selector: &envdprocess.ProcessSelector_Pid{Pid: uint32(pid)},
		},
		Signal: envdprocess.Signal_SIGNAL_SIGKILL,
	})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s:%d/process.Process/SendSignal", ip, envdHTTPPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", envdConnectProtoVer)
	req.SetBasicAuth(envdDefaultUser, "")
	if tok := strings.TrimSpace(accessToken); tok != "" {
		req.Header.Set(envdAccessTokenHeader, tok)
	}
	resp, err := e.envdClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNotFound || strings.Contains(strings.ToLower(string(body)), "not_found") {
		return nil
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("envd signal returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func parseEnvdProcessStream(r io.Reader) (*envdExecResult, int, error) {
	var stdout, stderr strings.Builder
	var exitCode int32 = -1
	var pid int
	sawEnd := false
	truncated := false
	retained := 0

	appendCapped := func(dst *strings.Builder, text string) {
		if text == "" || truncated {
			return
		}
		remain := envdMaxExecOutputBytes - retained
		if remain <= 0 {
			truncated = true
			return
		}
		if len(text) > remain {
			dst.WriteString(text[:remain])
			retained += remain
			truncated = true
			return
		}
		dst.WriteString(text)
		retained += len(text)
	}

	for {
		flags, payload, err := readConnectEnvelope(r)
		if err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return nil, pid, status.Errorf(codes.Internal, "read envd stream: %v", err)
		}
		if flags&envdConnectCompressed != 0 {
			return nil, pid, status.Error(codes.Internal, "unsupported compressed Connect stream message")
		}
		if flags&envdConnectEndStream != 0 {
			if err := parseConnectEndStream(payload); err != nil {
				return nil, pid, status.Errorf(codes.Internal, "envd stream error: %v", err)
			}
			continue
		}

		var msg envdStartResponse
		if err := json.Unmarshal(payload, &msg); err != nil {
			return nil, pid, status.Errorf(codes.Internal, "decode envd event: %v", err)
		}
		if msg.Event == nil {
			continue
		}
		if msg.Event.Start != nil && msg.Event.Start.PID > 0 {
			pid = msg.Event.Start.PID
		}
		if msg.Event.Data != nil {
			// Once capped, skip decoding further data chunks to avoid
			// allocating huge temporary strings while draining to End.
			if !truncated {
				if msg.Event.Data.Stdout != "" {
					text, err := decodeEnvdBytes(msg.Event.Data.Stdout)
					if err != nil {
						return nil, pid, status.Errorf(codes.Internal, "decode stdout: %v", err)
					}
					appendCapped(&stdout, text)
				}
				if msg.Event.Data.Stderr != "" {
					text, err := decodeEnvdBytes(msg.Event.Data.Stderr)
					if err != nil {
						return nil, pid, status.Errorf(codes.Internal, "decode stderr: %v", err)
					}
					appendCapped(&stderr, text)
				}
			}
		}
		if msg.Event.End != nil {
			code, ok := msg.Event.End.exitCode()
			if !ok {
				if msg.Event.End.Error != "" {
					return nil, pid, status.Errorf(codes.Internal, "process failed: %s", msg.Event.End.Error)
				}
				return nil, pid, status.Error(codes.Internal, "process EndEvent missing exit code")
			}
			exitCode = int32(code)
			sawEnd = true
		}
	}

	if !sawEnd {
		return nil, pid, status.Error(codes.Internal, "envd stream ended without EndEvent")
	}
	return &envdExecResult{
		Stdout:   []byte(stdout.String()),
		Stderr:   []byte(stderr.String()),
		ExitCode: exitCode,
	}, pid, nil
}

func (e *envdEndEvent) exitCode() (int, bool) {
	if e == nil {
		return 0, false
	}
	if e.ExitCode != nil {
		return *e.ExitCode, true
	}
	if e.ExitCodeSnake != nil {
		return *e.ExitCodeSnake, true
	}
	if s := strings.TrimSpace(e.Status); strings.HasPrefix(s, "exit status ") {
		if code, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(s, "exit status "))); err == nil {
			return code, true
		}
	}
	if e.Exited {
		return 0, true
	}
	return 0, false
}

func decodeEnvdBytes(value string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func encodeConnectEnvelope(payload []byte) io.Reader {
	buf := bytes.NewBuffer(make([]byte, 0, 5+len(payload)))
	var header [5]byte
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	buf.Write(header[:])
	buf.Write(payload)
	return buf
}

func readConnectEnvelope(r io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > envdMaxEnvelopeSize {
		return 0, nil, fmt.Errorf("Connect stream message too large: %d bytes", size)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return header[0], payload, nil
}

func parseConnectEndStream(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	var end struct {
		Error *struct {
			Code    string `json:"code,omitempty"`
			Message string `json:"message,omitempty"`
		} `json:"error,omitempty"`
	}
	if err := json.Unmarshal(raw, &end); err != nil {
		return fmt.Errorf("decode Connect end stream: %w", err)
	}
	if end.Error == nil {
		return nil
	}
	message := strings.TrimSpace(end.Error.Message)
	if message == "" {
		message = "Connect stream error"
	}
	if end.Error.Code != "" {
		return fmt.Errorf("%s: %s", end.Error.Code, message)
	}
	return fmt.Errorf("%s", message)
}

func shellQuoteArgs(args []string) string {
	if len(args) == 0 {
		return "true"
	}
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || strings.ContainsRune("_-./:=+,%@", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
