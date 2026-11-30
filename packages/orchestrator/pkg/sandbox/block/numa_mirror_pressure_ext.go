package block

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// The template mirror is anonymous memory, up to mirrorMaxBytes per NUMA node,
// that the kernel cannot reclaim; it was checked against MemAvailable only
// when it was built. watchMirrorMemory gives it back once the node needs the
// memory more: when MemAvailable falls below the mirror's own size, the
// mirror is released as a replaced one is (readable for mirrorReleaseDelay,
// then retired), reads go to the template cache again, and no mirror is
// built for mirrorPressureBackoff.
var (
	mirrorPressureEvery   = 10 * time.Second
	mirrorPressureBackoff = 10 * time.Minute

	// memAvailable and retireMirrorLater are replaced by tests.
	memAvailable      = readMemAvailable
	retireMirrorLater = func(mir *deviceMirror) { time.AfterFunc(mirrorReleaseDelay, mir.retire) }
)

// watchMirrorMemory checks the memory of the node every mirrorPressureEvery
// while mir is the mirror.
func watchMirrorMemory(mir *deviceMirror) {
	t := time.NewTicker(mirrorPressureEvery)
	defer t.Stop()
	for range t.C {
		if mirrorState.Load() != mir || releaseMirrorUnderPressure(mir) {
			return
		}
	}
}

// releaseMirrorUnderPressure releases mir when MemAvailable is below its
// size and reports whether it did.
func releaseMirrorUnderPressure(mir *deviceMirror) bool {
	avail, err := memAvailable()
	total := int64(mir.copies()) * mir.size
	if err != nil || avail >= total {
		return false
	}
	if !mirrorState.CompareAndSwap(mir, nil) {
		return false
	}
	mirrorRetryAt.Store(mirrorNow() + int64(mirrorPressureBackoff))
	retireMirrorLater(mir)
	logger.L().Warn(context.Background(), "numa template mirror released: the node is short of memory",
		zap.String("build_id", mir.buildID),
		zap.Int64("mirror_bytes", total),
		zap.Int64("mem_available_bytes", avail),
		zap.Duration("no_mirror_for", mirrorPressureBackoff))

	return true
}

// readMemAvailable returns MemAvailable of /proc/meminfo in bytes.
func readMemAvailable() (int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}

	return memAvailableIn(string(data))
}

func memAvailableIn(meminfo string) (int64, error) {
	for _, line := range strings.Split(meminfo, "\n") {
		rest, ok := strings.CutPrefix(line, "MemAvailable:")
		if !ok {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
		if err != nil {
			return 0, err
		}

		return kb << 10, nil
	}

	return 0, errors.New("no MemAvailable in /proc/meminfo")
}
