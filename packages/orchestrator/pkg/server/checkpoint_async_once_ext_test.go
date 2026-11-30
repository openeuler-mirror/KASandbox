//go:build linux

package server

import (
	"context"
	"testing"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
)

// The early upload and the upload step of one checkpoint get the same answer
// from PeerToPeerAsyncCheckpointFlag, even when the flag flips in between.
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
