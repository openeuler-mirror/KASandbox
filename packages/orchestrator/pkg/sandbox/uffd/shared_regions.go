//go:build linux

package uffd

import (
	"fmt"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/memory"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// validateSharedRegions checks the regions cover the baseline (size bytes)
// exactly: host-page aligned, non-overlapping and in snapshot order, so a
// memfile offset is the same position in the baseline for every sandbox.
func validateSharedRegions(regions []memory.Region, size int64) error {
	hostPageSize := int64(block.PAGE_SIZE)
	if size <= 0 || size%hostPageSize != 0 || len(regions) == 0 {
		return fmt.Errorf("invalid shared memory layout")
	}

	var end int64
	for i, r := range regions {
		// Firecracker reports the block size as region page size, StratoVirt the host base page.
		pageSize := int64(r.PageSize)
		if (pageSize != int64(header.PageSize) && !(pageSize == hostPageSize && pageSize%int64(header.PageSize) == 0)) ||
			r.Size == 0 || int64(r.Size)%hostPageSize != 0 ||
			int64(r.BaseHostVirtAddr)%hostPageSize != 0 || int64(r.Offset) != end {
			return fmt.Errorf("invalid shared region %d", i)
		}
		if r.BaseHostVirtAddr+r.Size < r.BaseHostVirtAddr || int64(r.Size) > size-end {
			return fmt.Errorf("shared region %d out of bounds", i)
		}
		for _, prev := range regions[:i] {
			if r.BaseHostVirtAddr < prev.BaseHostVirtAddr+prev.Size && prev.BaseHostVirtAddr < r.BaseHostVirtAddr+r.Size {
				return fmt.Errorf("overlapping shared regions")
			}
		}
		end += int64(r.Size)
	}
	if end != size {
		return fmt.Errorf("shared layout size mismatch: %d != %d", end, size)
	}

	return nil
}
