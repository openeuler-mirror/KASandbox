//go:build linux

package optimize

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

func TestMergePrefetchEntries(t *testing.T) {
	t.Parallel()

	r, w := block.Read, block.Write
	run := func(entries ...block.PrefetchBlockEntry) block.PrefetchData {
		m := make(map[uint64]block.PrefetchBlockEntry, len(entries))
		for _, e := range entries {
			m[e.Index] = e
		}

		return block.PrefetchData{BlockEntries: m, BlockSize: 4096}
	}
	e := func(idx, order uint64, a block.AccessType) block.PrefetchBlockEntry {
		return block.PrefetchBlockEntry{Index: idx, Order: order, AccessType: a}
	}

	tests := []struct {
		name string
		runs []block.PrefetchData
		want []block.PrefetchBlockEntry
	}{
		{"no runs", nil, nil},
		{"one run keeps every page", []block.PrefetchData{run(e(1, 10, r), e(2, 20, w))},
			[]block.PrefetchBlockEntry{e(1, 10, r), e(2, 20, w)}},
		{"union, order averaged over the runs that touched the page",
			[]block.PrefetchData{run(e(1, 10, r), e(2, 20, r)), run(e(2, 40, r), e(3, 30, r)), run(e(4, 5, w))},
			[]block.PrefetchBlockEntry{e(1, 10, r), e(2, 30, r), e(3, 30, r), e(4, 5, w)}},
		{"different access types read, same kept",
			[]block.PrefetchData{run(e(1, 10, r), e(2, 10, w)), run(e(1, 20, w), e(2, 20, w))},
			[]block.PrefetchBlockEntry{e(1, 15, r), e(2, 15, w)}},
		{"average rounds down", []block.PrefetchData{run(e(1, 1, r)), run(e(1, 2, r))},
			[]block.PrefetchBlockEntry{e(1, 1, r)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.ElementsMatch(t, tt.want, mergePrefetchEntries(tt.runs))
		})
	}
}
