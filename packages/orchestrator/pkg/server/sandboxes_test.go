//go:build linux

package server

import (
	"context"
	"math/rand/v2"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/service"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	orchestratorinfo "github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator-info"
	"github.com/e2b-dev/infra/packages/shared/pkg/id"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

var (
	startTime = time.Now()
	endTime   = time.Now().Add(time.Hour)

	listSandboxID   = id.Generate()
	listTeamID      = "6c6f2ba0-9c62-4f2a-9ab8-0a0a9c6f3e11"
	listExecutionID = "8f7f6b3a-1a2b-4c3d-9e8f-7a6b5c4d3e2f"
)

func Test_server_List(t *testing.T) {
	t.Parallel()
	type args struct {
		in1 *emptypb.Empty
	}
	tests := []struct {
		name    string
		args    args
		want    *orchestrator.SandboxListResponse
		wantErr bool
		data    []*sandbox.Sandbox
		endAt   time.Time
	}{
		{
			name: "should return all sandboxes",

			args: args{
				in1: &emptypb.Empty{},
			},
			data: []*sandbox.Sandbox{
				{
					APIStoredConfig: &orchestrator.SandboxConfig{
						TemplateId: "template-id",
					},
					Metadata: &sandbox.Metadata{
						Runtime: sandbox.RuntimeMetadata{
							SandboxID:   listSandboxID,
							TeamID:      listTeamID,
							ExecutionID: listExecutionID,
						},
						Config: sandbox.NewConfig(sandbox.Config{Vcpu: 2, RamMB: 512}),
					},
					Resources: &sandbox.Resources{
						Slot: &network.Slot{HostIP: net.IPv4(127, 0, 0, 1)},
					},
				},
			},
			endAt: endTime,
			want: &orchestrator.SandboxListResponse{
				Sandboxes: []*orchestrator.RunningSandbox{
					{
						Config: &orchestrator.SandboxConfig{TemplateId: "template-id"},
						// ClientId:  "client-id",
						StartTime:   timestamppb.New(startTime),
						EndTime:     timestamppb.New(endTime),
						SandboxId:   listSandboxID,
						TeamId:      listTeamID,
						ExecutionId: listExecutionID,
						Vcpu:        2,
						RamMb:       512,
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sandboxes := sandbox.NewSandboxesMap()
			s := &Server{
				sandboxFactory: &sandbox.Factory{Sandboxes: sandboxes},
				info:           &service.ServiceInfo{},
			}
			for _, sbx := range tt.data {
				sbx.SetStartedAt(startTime)
				sbx.SetEndAt(tt.endAt)
				sandboxes.AssignNetwork(t.Context(), sbx)
				sandboxes.MarkRunning(t.Context(), sbx)
			}
			got, err := s.List(t.Context(), tt.args.in1)
			if (err != nil) != tt.wantErr {
				t.Errorf("server.List() error = %v, wantErr %v", err, tt.wantErr)

				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("server.List() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetSandboxExecutionData(t *testing.T) {
	t.Parallel()

	sbxStartedAt := time.Now().Add(-5 * time.Minute)

	sbx := &sandbox.Sandbox{
		Metadata: &sandbox.Metadata{
			Config: sandbox.NewConfig(sandbox.Config{
				Vcpu:  2,
				RamMB: 512,
			}),
			Runtime: sandbox.RuntimeMetadata{
				SandboxID: id.Generate(),
			},
		},
	}
	sbx.SetStartedAt(sbxStartedAt)

	s := &Server{}
	result := s.getSandboxExecutionData(sbx)

	assert.Equal(t, sbxStartedAt.UTC().Format(time.RFC3339), result["started_at"])
	assert.Equal(t, int64(2), result["vcpu_count"])
	assert.Equal(t, int64(512), result["memory_mb"])
	assert.IsType(t, int64(0), result["execution_time"])
	assert.Positive(t, result["execution_time"].(int64))
}

func TestAddKillReason(t *testing.T) {
	t.Parallel()

	t.Run("non-empty reason recorded", func(t *testing.T) {
		t.Parallel()

		eventData := map[string]any{}
		addKillReason(eventData, "request")

		assert.Equal(t, "request", eventData["kill_reason"])
	})

	t.Run("empty reason records unknown", func(t *testing.T) {
		t.Parallel()

		eventData := map[string]any{}
		addKillReason(eventData, "")

		assert.Equal(t, killReasonUnknown, eventData["kill_reason"])
	})
}

func TestRecordSandboxKill(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/server")
	counter, err := telemetry.GetCounter(meter, telemetry.OrchestratorSandboxKilledCounterName)
	require.NoError(t, err)

	recordSandboxKill(t.Context(), counter, "timeout")
	recordSandboxKill(t.Context(), counter, "")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != string(telemetry.OrchestratorSandboxKilledCounterName) {
				continue
			}

			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)

			for _, dp := range sum.DataPoints {
				v, ok := dp.Attributes.Value(attribute.Key("kill_reason"))
				require.True(t, ok)
				got[v.AsString()] += dp.Value
			}
		}
	}

	assert.Equal(t, int64(1), got["timeout"])
	assert.Equal(t, int64(1), got[killReasonUnknown])
}

func TestRecordExecutionDuration(t *testing.T) {
	t.Parallel()

	stoppedAt := time.Now()

	endedSandbox := func(reason sandbox.StopReason) *sandbox.Sandbox {
		sbx := &sandbox.Sandbox{Metadata: &sandbox.Metadata{}}
		sbx.SetStartedAt(stoppedAt.Add(-time.Minute))
		sbx.SetStopReason(reason)
		sbx.SetStoppedAt(stoppedAt)

		return sbx
	}

	neverStarted := &sandbox.Sandbox{Metadata: &sandbox.Metadata{}}
	neverStarted.SetStopReason(sandbox.StopReasonKilled)
	neverStarted.SetStoppedAt(stoppedAt)

	stillRunning := &sandbox.Sandbox{Metadata: &sandbox.Metadata{}}
	stillRunning.SetStartedAt(stoppedAt.Add(-time.Minute))

	crashed := &sandbox.Sandbox{Metadata: &sandbox.Metadata{}}
	crashed.SetStartedAt(stoppedAt.Add(-time.Minute))
	crashed.SetStoppedAt(stoppedAt)

	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/server")
	histogram, err := telemetry.GetHistogram(meter, telemetry.OrchestratorSandboxExecutionDurationName)
	require.NoError(t, err)

	s := &Server{sandboxExecutionDuration: histogram}

	s.recordExecutionDuration(t.Context(), endedSandbox(sandbox.StopReasonKilled))
	s.recordExecutionDuration(t.Context(), endedSandbox(sandbox.StopReasonPaused))
	s.recordExecutionDuration(t.Context(), endedSandbox(sandbox.StopReasonCheckpointing))
	// An execution nobody asked to stop is a crash.
	s.recordExecutionDuration(t.Context(), crashed)
	// Neither of these ran a guest for a known span, so they record nothing.
	s.recordExecutionDuration(t.Context(), neverStarted)
	s.recordExecutionDuration(t.Context(), stillRunning)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	got := map[string]uint64{}
	sum := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != string(telemetry.OrchestratorSandboxExecutionDurationName) {
				continue
			}

			hist, ok := m.Data.(metricdata.Histogram[int64])
			require.True(t, ok)

			for _, dp := range hist.DataPoints {
				v, ok := dp.Attributes.Value(attribute.Key("stop_reason"))
				require.True(t, ok)
				got[v.AsString()] += dp.Count
				sum[v.AsString()] += dp.Sum
			}
		}
	}

	assert.Equal(t, map[string]uint64{
		string(sandbox.StopReasonKilled):        1,
		string(sandbox.StopReasonPaused):        1,
		string(sandbox.StopReasonCheckpointing): 1,
		string(sandbox.StopReasonCrashed):       1,
	}, got)
	assert.Equal(t, time.Minute.Milliseconds(), sum[string(sandbox.StopReasonKilled)])
}

//nolint:paralleltest // replaces package switches
func TestSlotsAreConserved(t *testing.T) {
	savedScope, savedAtResume := snapshotSlotScopeVM, checkpointSlotAtResume
	savedWait, savedAdmission, savedResumeWait := startSlotWait, checkpointAdmissionWait, checkpointResumeSlotWait
	t.Cleanup(func() {
		snapshotSlotScopeVM, checkpointSlotAtResume = savedScope, savedAtResume
		startSlotWait, checkpointAdmissionWait, checkpointResumeSlotWait = savedWait, savedAdmission, savedResumeWait
	})
	startSlotWait, checkpointAdmissionWait, checkpointResumeSlotWait = 30*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond
	for _, scope := range []string{startingScopeCreate, startingScopeVM, startingScopeRestore} {
		for _, flags := range []struct{ scopeVM, atResume bool }{{false, false}, {true, false}, {true, true}} {
			snapshotSlotScopeVM, checkpointSlotAtResume = flags.scopeVM, flags.atResume
			starting := utils.Must(utils.NewFIFOAdjustableSemaphore(3))
			inflight := utils.Must(utils.NewFIFOAdjustableSemaphore(4))
			s := &Server{info: &service.ServiceInfo{}, startingSandboxes: starting, inflightCreates: inflight, startingScope: scope}
			var wg sync.WaitGroup
			for g := range 16 {
				wg.Go(func() {
					r := rand.New(rand.NewPCG(uint64(g), 7))
					for range 40 {
						runRandomStart(s, r)
					}
				})
			}
			wg.Wait()
			require.True(t, starting.TryAcquire(3), "starting slots, scope %s %+v", scope, flags)
			require.True(t, inflight.TryAcquire(4), "in-flight slots, scope %s %+v", scope, flags)
		}
	}
}

func runRandomStart(s *Server, r *rand.Rand) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(r.IntN(40))*time.Millisecond)
	defer cancel()
	work := func() { time.Sleep(time.Duration(r.IntN(3)) * time.Millisecond) }
	switch r.IntN(4) {
	case 0, 1: // a create, from a template or a snapshot
		ctx, release, err := s.acquireCreateSlots(ctx, r.IntN(2) == 0)
		if err != nil {
			return
		}
		resumeLikeFirecracker(ctx, r, work)
		release()
	case 2: // a checkpoint: admission, then the resume of the new VM
		ctx, inPlace, release, err := s.checkpointStartSlot(ctx, r.IntN(4) == 0)
		if err != nil {
			return
		}
		if !inPlace && checkpointSlotAtResume {
			var resumeRelease func()
			ctx, resumeRelease, err = s.checkpointResumeSlot(ctx, &orchestrator.SandboxCheckpointRequest{SandboxId: "sbx"})
			if err == nil {
				resumeLikeFirecracker(ctx, r, work)
				resumeRelease()
			}
		} else {
			resumeLikeFirecracker(ctx, r, work)
		}
		release()
	default: // a starting slot taken alone, as the harvest without its own semaphore
		if err := s.waitForAcquire(ctx); err != nil {
			return
		}
		work()
		s.startingSandboxes.Release(1)
	}
}

// resumeLikeFirecracker enters and leaves the restore gate of ctx as fc.Process.Resume does.
func resumeLikeFirecracker(ctx context.Context, r *rand.Rand, work func()) {
	gate := fc.RestoreGateFrom(ctx)
	if gate == nil {
		work()

		return
	}
	if err := gate.Enter(ctx); err != nil {
		return
	}
	work()
	if r.IntN(2) == 0 {
		gate.Leave() // the VM runs; the envd wait goes on without the slot
	}
	work()
}

func TestNodeLeavingMakesPausesWaitForTheirUpload(t *testing.T) {
	t.Parallel()
	s := &Server{info: &service.ServiceInfo{}}
	require.False(t, s.nodeLeaving())
	s.info.SetStatus(context.Background(), orchestratorinfo.ServiceInfoStatus_Draining)
	require.True(t, s.nodeLeaving())
	s = &Server{info: &service.ServiceInfo{}}
	s.info.SetStatus(context.Background(), orchestratorinfo.ServiceInfoStatus_ShuttingDown)
	require.True(t, s.nodeLeaving())
}

//nolint:paralleltest // shares the package's upload tracking
func TestPendingUploadsNameTheBuildsLeftBehind(t *testing.T) {
	a := trackPausedExport("build-pending-a", func() {})
	b := trackPausedExport("build-pending-b", func() {})
	require.Subset(t, pendingUploads(), []string{"build-pending-a", "build-pending-b"})
	a()
	require.NotContains(t, pendingUploads(), "build-pending-a")
	require.Contains(t, pendingUploads(), "build-pending-b")
	b()
	require.NotContains(t, pendingUploads(), "build-pending-b")
}

func TestPausedExportIsExpeditedUntilItsUploadEnds(t *testing.T) {
	t.Parallel()
	calls := 0
	untrack := trackPausedExport("build-expedite-1", func() { calls++ })
	expeditePausedExport("build-expedite-1")
	expeditePausedExport("build-other")
	require.Equal(t, 1, calls)
	untrack()
	expeditePausedExport("build-expedite-1")
	require.Equal(t, 1, calls, "forgotten once the upload ended")
}

func TestCheckpointReadsTheAsyncFlagOnce(t *testing.T) {
	t.Parallel()
	td := ldtestdata.DataSource()
	set := func(on bool) {
		td.Update(td.Flag(featureflags.PeerToPeerAsyncCheckpointFlag.Key()).ValueForAll(ldvalue.Bool(on)))
	}
	set(false)
	ff, err := featureflags.NewClientWithDatasource(td)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ff.Close(context.WithoutCancel(t.Context())) })
	s := &Server{featureFlags: ff}
	res := &snapshotResult{}
	require.False(t, s.checkpointUploadsAsync(t.Context(), res))
	set(true)
	require.False(t, s.checkpointUploadsAsync(t.Context(), res), "the answer of this checkpoint stands")
	require.True(t, s.checkpointUploadsAsync(t.Context(), &snapshotResult{}), "the next checkpoint reads the flag again")
}
