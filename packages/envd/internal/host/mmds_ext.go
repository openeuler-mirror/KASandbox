package host

import (
	"context"
)

// GetAccessTokenHashFromMMDS reads the access token hash from MMDS.
// This is used to validate that /init requests come from the orchestrator.
//
// A snapshot keeps the pooled keep-alive connection to the MMDS of the
// Firecracker process that took it; after a resume the new process resets it,
// so the first request fails. Drop idle connections and retry once on a fresh
// one, rather than letting the caller fall back to re-pinning the MMDS route.
func GetAccessTokenHashFromMMDS(ctx context.Context) (string, error) {
	hash, err := getAccessTokenHashFromMMDS(ctx)
	if err != nil && ctx.Err() == nil {
		mmdsAccessTokenClient.CloseIdleConnections()
		hash, err = getAccessTokenHashFromMMDS(ctx)
	}

	return hash, err
}
