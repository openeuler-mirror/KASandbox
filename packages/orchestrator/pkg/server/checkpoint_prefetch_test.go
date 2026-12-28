//go:build linux

package server

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/template/metadata"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// resumeTrace is what the page tracker holds after a resume that prefetched list and whose guest then read the pages.
func resumeTrace(list *metadata.Prefetch, pages []uint64) func(context.Context) (block.PrefetchData, error) {
	t := block.NewPrefetchTracker(header.HugepageSize)
	if list != nil {
		for _, i := range list.Memory.Indices {
			t.Add(int64(i)*header.HugepageSize, block.Prefetch)
		}
	}
	for _, i := range pages {
		t.Add(int64(i)*header.HugepageSize, block.Read)
	}

	return func(context.Context) (block.PrefetchData, error) { return t.PrefetchData(), nil }
}

// Every resume reads the same 80 pages and 20 of its own.
func readPages(round int) []uint64 {
	var pages []uint64
	for i := range uint64(80) {
		pages = append(pages, i)
	}
	for i := range uint64(20) {
		pages = append(pages, 1000+uint64(round)*20+i)
	}

	return pages
}

func TestCheckpointPrefetchDoesNotGrowOverCheckpointsInARow(t *testing.T) {
	t.Parallel()

	// The template has no list: the first checkpoint collects one, and the ones after it keep that.
	var list *metadata.Prefetch
	for round := range 20 {
		got, err := checkpointPrefetch(t.Context(), list, resumeTrace(list, readPages(round)))
		require.NoError(t, err)
		require.Equal(t, 100, got.Memory.Count(), "checkpoint %d", round+1)
		list = got
	}

	// Collecting on top of an inherited list adds the 20 pages of every resume to it.
	grown := list
	for round := range 20 {
		data, err := resumeTrace(grown, readPages(100+round))(t.Context())
		require.NoError(t, err)
		require.Len(t, data.BlockEntries, 100+20*(round+1))
		grown, err = checkpointPrefetch(t.Context(), nil, resumeTrace(grown, readPages(100+round)))
		require.NoError(t, err)
	}
}

func TestCheckpointPrefetchWithoutAList(t *testing.T) {
	t.Parallel()

	got, err := checkpointPrefetch(t.Context(), nil, resumeTrace(nil, nil))
	require.NoError(t, err)
	require.Nil(t, got, "an empty trace leaves the snapshot without a list")

	failed := errors.New("no uffd")
	_, err = checkpointPrefetch(t.Context(), nil, func(context.Context) (block.PrefetchData, error) { return block.PrefetchData{}, failed })
	require.ErrorIs(t, err, failed)
}
