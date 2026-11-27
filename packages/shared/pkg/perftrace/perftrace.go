// Package perftrace records the time spent in each phase of a request and
// logs a one-line summary when the request ends:
//
//	[PerfTrace] {"component":"orchestrator","op":"ResumeSandbox","sandbox_id":"...",
//	  "start_unix_us":...,"total_us":...,"ok":true,"phases":[{"i":1,"p":0,"n":"resume VM","s":806,"d":18495},...]}
//
// Phases nest through ctx: i is the phase number and p the parent's (0 for the
// request itself); s and d are the start offset from the start of the request
// and the duration, in microseconds; d is -1 for a phase still running when
// the request ended.
//
// PERF_TRACE=0 turns recording off; with PERF_TRACE_VERBOSE=1 every phase also
// logs a line "[<op>] <phase> cost: <ms> ms, traceID=<id>" when it ends.
// PERF_TRACE also turns recording off when set to false, no or off.
package perftrace

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// LogPrefix is the fixed prefix of the summary log line.
const LogPrefix = "[PerfTrace] "

// maxPhases bounds the phases of one record. A request retried without pause,
// such as an API create the node keeps rejecting, would otherwise grow its
// record until the deadline and log it as one line of hundreds of MB. Phases
// beyond the bound are only counted.
const maxPhases = 512

var (
	enabled = perfTraceOn(os.Getenv("PERF_TRACE"))
	verbose = os.Getenv("PERF_TRACE_VERBOSE") == "1"
	emit    = func(ctx context.Context, line string) { logger.L().Info(ctx, line) }
)

// perfTraceOn keeps tracing on unless PERF_TRACE turns it off in one of the
// usual ways, not only with "0".
func perfTraceOn(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "no", "off":
		return false
	}

	return true
}

type phase struct {
	ID      int    `json:"i"`
	Parent  int    `json:"p"`
	Name    string `json:"n"`
	StartUs int64  `json:"s"`
	DurUs   int64  `json:"d"`
}

type record struct {
	Component   string  `json:"component"`
	Op          string  `json:"op"`
	SandboxID   string  `json:"sandbox_id"`
	TraceID     string  `json:"trace_id,omitempty"`
	StartUnixUs int64   `json:"start_unix_us"`
	TotalUs     int64   `json:"total_us"`
	OK          bool    `json:"ok"`
	Phases      []phase `json:"phases"`
	Dropped     int     `json:"dropped,omitempty"`
}

// Recorder collects the phase times of one request; Begin creates it. The
// methods of a nil Recorder do nothing.
type Recorder struct {
	start time.Time

	mu    sync.Mutex
	rec   record
	ended bool
}

// scope is the "current phase" carried in ctx.
type scope struct {
	rec   *Recorder
	phase int
}

type scopeKey struct{}

// Begin starts recording a request that started at start. sandboxID relates
// the records of different components; SetSandboxID can set it later.
func Begin(ctx context.Context, component, op, sandboxID string, start time.Time) (context.Context, *Recorder) {
	if !enabled {
		return ctx, nil
	}

	r := &Recorder{start: start, rec: record{
		Component:   component,
		Op:          op,
		SandboxID:   sandboxID,
		StartUnixUs: start.UnixMicro(),
		Phases:      []phase{},
	}}
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		r.rec.TraceID = sc.TraceID().String()
	}

	return context.WithValue(ctx, scopeKey{}, scope{rec: r}), r
}

func (r *Recorder) SetSandboxID(sandboxID string) {
	if r == nil {
		return
	}

	r.mu.Lock()
	r.rec.SandboxID = sandboxID
	r.mu.Unlock()
}

// AddPhase records a top-level phase that has already ended.
func (r *Recorder) AddPhase(name string, start, end time.Time) {
	r.addPhase(0, name, start, end)
}

// AddChildPhase records a phase that has already ended, as a child of the phase
// ctx is in. It does nothing when ctx carries no Recorder or the record has
// already ended.
func AddChildPhase(ctx context.Context, name string, start, end time.Time) {
	sc, _ := ctx.Value(scopeKey{}).(scope)
	sc.rec.addPhase(sc.phase, name, start, end)
}

func (r *Recorder) addPhase(parent int, name string, start, end time.Time) {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.ended && len(r.rec.Phases) >= maxPhases {
		r.rec.Dropped++
	} else if !r.ended {
		r.rec.Phases = append(r.rec.Phases, phase{
			ID:      len(r.rec.Phases) + 1,
			Parent:  parent,
			Name:    name,
			StartUs: start.Sub(r.start).Microseconds(),
			DurUs:   end.Sub(start).Microseconds(),
		})
	}
}

// End ends the record and logs the summary line; only the first call has an
// effect.
func (r *Recorder) End(ok bool) {
	if r == nil {
		return
	}

	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()

		return
	}
	r.ended = true
	r.rec.TotalUs = time.Since(r.start).Microseconds()
	r.rec.OK = ok
	line, err := json.Marshal(r.rec)
	// Long-lived goroutines can hold the Recorder through ctx, so drop the
	// phases once they are logged.
	r.rec.Phases = nil
	r.mu.Unlock()

	if err == nil {
		emit(context.Background(), LogPrefix+string(line))
	}
}

// Phase starts a phase and returns a ctx carrying it and the function that
// ends it; phases started with the returned ctx are its children. It does
// nothing when ctx carries no Recorder or the record has ended.
func Phase(ctx context.Context, name string) (context.Context, func()) {
	sc, _ := ctx.Value(scopeKey{}).(scope)
	r := sc.rec
	if r == nil {
		return ctx, func() {}
	}

	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()

		return ctx, func() {}
	}
	if len(r.rec.Phases) >= maxPhases {
		r.rec.Dropped++
		r.mu.Unlock()

		return ctx, func() {}
	}
	id := len(r.rec.Phases) + 1
	r.rec.Phases = append(r.rec.Phases, phase{
		ID:      id,
		Parent:  sc.phase,
		Name:    name,
		StartUs: time.Since(r.start).Microseconds(),
		DurUs:   -1,
	})
	r.mu.Unlock()

	return context.WithValue(ctx, scopeKey{}, scope{rec: r, phase: id}), func() { r.endPhase(ctx, id) }
}

func (r *Recorder) endPhase(ctx context.Context, id int) {
	r.mu.Lock()
	if r.ended || r.rec.Phases[id-1].DurUs >= 0 {
		r.mu.Unlock()

		return
	}
	p := &r.rec.Phases[id-1]
	p.DurUs = time.Since(r.start).Microseconds() - p.StartUs
	name, durUs := p.Name, p.DurUs
	r.mu.Unlock()

	if verbose {
		emit(ctx, fmt.Sprintf("[%s] %s cost: %.3f ms, traceID=%s", r.rec.Op, name, float64(durUs)/1000, r.rec.TraceID))
	}
}
