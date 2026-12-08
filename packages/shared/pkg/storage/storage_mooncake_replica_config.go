package storage

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	defaultMooncakeReplicaNum = 1
	// Bound allocations driven by replica_num in the native Mooncake master.
	// This is an application safety limit, not the available segment count.
	maxMooncakeReplicaNum = 64
)

func parseMooncakeReplicaNum(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultMooncakeReplicaNum, nil
	}

	replicaNum, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid MOONCAKE_REPLICA_NUM %q: %w", value, err)
	}
	if replicaNum < 1 || replicaNum > maxMooncakeReplicaNum {
		return 0, fmt.Errorf("MOONCAKE_REPLICA_NUM must be between 1 and %d, got %d", maxMooncakeReplicaNum, replicaNum)
	}

	return replicaNum, nil
}
