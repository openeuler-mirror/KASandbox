//go:build linux

package fc

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/fc/models"
)

// TestAPIClientSendsItsOwnDirtyTracking checks that the machine config and the
// snapshot load carry the client's per-VM decision, not a host-wide one.
func TestAPIClientSendsItsOwnDirtyTracking(t *testing.T) {
	t.Parallel()

	for _, tracking := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[tracking], func(t *testing.T) {
			t.Parallel()

			// Not t.TempDir(): its path embeds the subtest name and can overflow
			// the 108-char unix sun_path limit.
			dir, err := os.MkdirTemp("", "fc") //nolint:usetesting // t.TempDir embeds the subtest name and overflows the unix sun_path limit
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := dir + "/fc.sock"
			ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", socket)
			require.NoError(t, err)

			var mu sync.Mutex
			bodies := map[string]map[string]any{}
			record := func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)

					return
				}
				body := map[string]any{}
				_ = json.Unmarshal(raw, &body)
				mu.Lock()
				bodies[r.URL.Path] = body
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("PUT /machine-config", record)
			mux.HandleFunc("PUT /snapshot/load", record)
			srv := &http.Server{Handler: mux}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })

			c := newApiClient(socket)
			c.trackDirtyPages = tracking

			require.NoError(t, c.setMachineConfig(t.Context(), 2, 512, false))
			backendType := models.MemoryBackendBackendTypeUffd
			backendPath := dir + "/uffd.sock"
			require.NoError(t, c.loadSnapshotWithBackend(t.Context(), dir+"/snapfile", &models.MemoryBackend{
				BackendPath: &backendPath,
				BackendType: &backendType,
			}))

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tracking, bodies["/machine-config"]["track_dirty_pages"])
			// enable_diff_snapshots is omitted when false.
			diff, _ := bodies["/snapshot/load"]["enable_diff_snapshots"].(bool)
			require.Equal(t, tracking, diff)
		})
	}
}
