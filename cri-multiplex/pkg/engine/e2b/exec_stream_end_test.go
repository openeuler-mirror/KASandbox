package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-multiplex/pkg/envd/process"
)

// envdStreamBody 依次给出 frames，之后的读取返回 tail 的错误，模拟流以不同方式结束。
type envdStreamBody struct {
	frames io.Reader
	tail   func() error
}

func (b *envdStreamBody) Read(p []byte) (int, error) {
	n, err := b.frames.Read(p)
	if err == io.EOF {
		return n, b.tail()
	}
	return n, err
}

func (b *envdStreamBody) Close() error { return nil }

func envdEventFrame(t *testing.T, event *process.ProcessEvent) []byte {
	t.Helper()
	payload, err := proto.Marshal(&process.StartResponse{Event: event})
	if err != nil {
		t.Fatalf("marshal StartResponse: %v", err)
	}
	return writeGRPCFrameToBuf(payload)
}

func envdEndFrame(t *testing.T, end *process.ProcessEvent_EndEvent) []byte {
	return envdEventFrame(t, &process.ProcessEvent{Event: &process.ProcessEvent_End{End: end}})
}

func envdTrailerFrame(body string) []byte {
	frame := writeGRPCFrameToBuf([]byte(body))
	frame[0] = 2 // Connect 流尾标志
	return frame
}

// 只有收到 End 才算命令结束，断流、超时都要报错；收到 End 时按它的退出码返回。
func TestExecReportsHowEnvdStreamEnded(t *testing.T) {
	start := envdEventFrame(t, &process.ProcessEvent{Event: &process.ProcessEvent_Start{Start: &process.ProcessEvent_StartEvent{Pid: 9}}})
	output := envdEventFrame(t, &process.ProcessEvent{Event: &process.ProcessEvent_Data{Data: &process.ProcessEvent_DataEvent{
		Output: &process.ProcessEvent_DataEvent_Stdout{Stdout: []byte("out")},
	}}})
	killed := "signal: killed"

	eof := func(context.Context) error { return io.EOF }
	cut := func(context.Context) error { return io.ErrUnexpectedEOF }
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

	tests := []struct {
		name string
		// Start 和一段输出之后的帧，以及再往后读的结果
		frames []byte
		tail   func(context.Context) error

		exitCode int32
		code     codes.Code
		errPart  string // ExecSync 和流式 Exec 的错误里都要有
		noStream bool   // 流式 Exec 没有超时
	}{
		{name: "exit 0", frames: envdEndFrame(t, &process.ProcessEvent_EndEvent{Exited: true}), tail: eof},
		{name: "exit 7", frames: envdEndFrame(t, &process.ProcessEvent_EndEvent{ExitCode: 7, Exited: true}), tail: eof, exitCode: 7},
		{name: "killed by a signal", frames: envdEndFrame(t, &process.ProcessEvent_EndEvent{ExitCode: -1, Error: &killed}), tail: eof, exitCode: -1},
		{name: "connection cut", tail: cut, code: codes.Internal, errPart: "unexpected EOF"},
		{name: "stream closed without end", tail: eof, code: codes.Internal, errPart: "without end event"},
		{name: "empty trailer without end", frames: envdTrailerFrame(`{}`), tail: eof, code: codes.Internal, errPart: "without end event"},
		{
			name:   "error trailer without end",
			frames: envdTrailerFrame(`{"error":{"code":"unavailable","message":"the connection ended"}}`),
			tail:   eof, code: codes.Internal, errPart: "[unavailable] the connection ended",
		},
		{name: "timeout", tail: hang, code: codes.DeadlineExceeded, errPart: "before the command ended", noStream: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
			pod := &podInfo{sandboxID: "uid-a", state: stateRunning, envdAccessToken: "token-a"}
			e.tracker.Add("uid-a", pod)
			e.envdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				frames := bytes.Join([][]byte{start, output, tt.frames}, nil)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: &envdStreamBody{
					frames: bytes.NewReader(frames),
					tail:   func() error { return tt.tail(req.Context()) },
				}}, nil
			})}

			resp, err := e.ExecSync(context.Background(), &runtime.ExecSyncRequest{ContainerId: "uid-a-c", Cmd: []string{"echo"}, Timeout: 1})
			if status.Code(err) != tt.code {
				t.Fatalf("ExecSync = %+v, %v, want code %v", resp, err, tt.code)
			}
			if tt.code != codes.OK {
				if !strings.Contains(err.Error(), tt.errPart) {
					t.Fatalf("ExecSync error = %v, want %q", err, tt.errPart)
				}
			} else if resp.ExitCode != tt.exitCode || string(resp.Stdout) != "out" {
				t.Fatalf("ExecSync = exit %d, stdout %q, want exit %d, stdout %q", resp.ExitCode, resp.Stdout, tt.exitCode, "out")
			}
			// 命令可能已经执行过，不能重试
			if requests != 1 {
				t.Fatalf("envd got %d start requests, want 1", requests)
			}
			if tt.noStream {
				return
			}

			transport := &fakeStreamTransport{}
			session := &streamingSession{e: e, pod: pod, stream: transport, stdout: true, stderr: true, execReq: &execStreamRequest{cmd: []string{"echo"}}}
			streamResp, err := session.startEnvdExec(context.Background())
			if err != nil {
				t.Fatalf("startEnvdExec: %v", err)
			}
			session.forwardEnvdToChannels(streamResp, true)

			if len(transport.writes) != 2 || string(transport.writes[0].data) != "out" || transport.writes[1].channel != channelErr {
				t.Fatalf("stream writes = %+v, want the output and one status", transport.writes)
			}
			var got, want remoteCommandStatus
			if err := json.Unmarshal(transport.writes[1].data, &got); err != nil {
				t.Fatalf("unmarshal status: %v", err)
			}
			if tt.code != codes.OK {
				if got.Status != "Failure" || !strings.Contains(got.Message, tt.errPart) {
					t.Fatalf("stream status = %+v, want a failure with %q", got, tt.errPart)
				}
				return
			}
			expected := &fakeStreamTransport{}
			(&streamingSession{stream: expected}).sendExitStatus(tt.exitCode)
			if err := json.Unmarshal(expected.writes[0].data, &want); err != nil {
				t.Fatalf("unmarshal expected status: %v", err)
			}
			if got.Status != want.Status || got.Reason != want.Reason {
				t.Fatalf("stream status = %+v, want %+v", got, want)
			}
		})
	}
}
