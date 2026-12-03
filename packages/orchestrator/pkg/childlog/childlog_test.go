package childlog

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

func observe(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	t.Cleanup(logger.ReplaceGlobals(t.Context(), logger.NewTracedLoggerFromCore(core)))

	return logs
}

func messages(logs *observer.ObservedLogs) []string {
	var out []string
	for _, e := range logs.All() {
		out = append(out, e.Message)
	}

	return out
}

//nolint:paralleltest // replaces the global logger
func TestWriterLogsLinesWithTheComponent(t *testing.T) {
	logs := observe(t)
	w := New("fc-spawner")
	_, _ = w.Write([]byte("one\ntw"))
	_, _ = w.Write([]byte("o\n\nthree"))
	require.Equal(t, []string{"one", "two"}, messages(logs), "an empty line is not logged, a partial one waits")
	require.NoError(t, w.Close())
	require.Equal(t, []string{"one", "two", "three"}, messages(logs))
	for _, e := range logs.All() {
		require.Equal(t, "fc-spawner", e.ContextMap()["component"])
	}
}

//nolint:paralleltest // replaces the global logger
func TestWriterTruncatesLongLines(t *testing.T) {
	logs := observe(t)
	w := New("tap-keeper")
	long := strings.Repeat("x", MaxLine+100)
	_, _ = w.Write([]byte(long[:MaxLine-10]))
	_, _ = w.Write([]byte(long[MaxLine-10:] + "\nnext\n"))
	all := logs.All()
	require.Len(t, all, 2)
	require.Len(t, all[0].Message, MaxLine)
	require.Equal(t, true, all[0].ContextMap()["truncated"])
	require.Equal(t, "next", all[1].Message)
	require.NotContains(t, all[1].ContextMap(), "truncated")
}

//nolint:paralleltest // replaces the global logger
func TestChildOutputGoesThroughAPipe(t *testing.T) {
	logs := observe(t)
	w := New("helper")
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `readlink /proc/$$/fd/1; echo out; echo err >&2; printf last`)
	cmd.Stdout, cmd.Stderr = w, w
	require.NoError(t, cmd.Run())
	require.NoError(t, w.Close())
	got := messages(logs)
	require.Len(t, got, 4)
	ours, err := os.Readlink("/proc/self/fd/1")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(got[0], "pipe:"), "the child's stdout is a pipe, got %q", got[0])
	require.NotEqual(t, ours, got[0], "the child does not share the orchestrator's stdout")
	require.Equal(t, []string{"out", "err", "last"}, got[1:])
}
