//go:build linux

package sandbox

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/sync/errgroup"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	headers "github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// bodyUpload is the upload of the data objects that StartBodies runs ahead of
// Run.
type bodyUpload struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// StartBodies starts uploading the data objects of the snapshot (memfile and
// rootfs bodies and headers, snapfile) in the background and leaves the
// metadata object and the final header swap to Run, which then waits for
// them. A resume-fresh checkpoint uses it to overlap these uploads with the
// resume of the new sandbox: only the metadata object depends on the resume,
// which adds the prefetch mapping to the metafile. Only the uncompressed V3
// layout is split; StartBodies returns false otherwise, and Run uploads
// everything as before. After a true return the caller must call StopBodies
// once it no longer needs the upload, also after Run.
func (u *Upload) StartBodies(ctx context.Context) bool {
	if u.bodies != nil || u.mem.IsCompressionEnabled() || u.root.IsCompressionEnabled() || u.useV4 {
		return false
	}

	ctx = featureflags.AddToContext(ctx, featureflags.CompressUseCaseContext(u.useCase))
	ctx, cancel := context.WithCancel(ctx)
	b := &bodyUpload{cancel: cancel, done: make(chan struct{})}
	u.bodies = b
	go func() {
		defer close(b.done)
		_, end := perftrace.Phase(ctx, "upload bodies early")
		b.err = u.runV3Bodies(ctx)
		end()
	}()

	return true
}

// StopBodies cancels the upload StartBodies started and waits for it to
// return. A no-op without one, and harmless after Run has consumed it.
func (u *Upload) StopBodies() {
	if u.bodies == nil {
		return
	}

	u.bodies.cancel()
	<-u.bodies.done
}

func (u *Upload) runV3(ctx context.Context) error {
	meta := storage.WithMetadata(u.objectMetadata)

	if b := u.bodies; b != nil {
		select {
		case <-b.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if b.err != nil {
			return b.err
		}
		if err := uploadBlobWithMetrics(ctx, u.store, u.paths.Metadata(), u.snap.Metafile.Path(), uploadFileMeta, meta); err != nil {
			return err
		}
	} else {
		eg, egCtx := errgroup.WithContext(ctx)
		eg.Go(func() error {
			return u.runV3Bodies(egCtx)
		})
		eg.Go(func() error {
			return uploadBlobWithMetrics(egCtx, u.store, u.paths.Metadata(), u.snap.Metafile.Path(), uploadFileMeta, meta)
		})
		if err := eg.Wait(); err != nil {
			return err
		}
	}

	return u.finishV3(ctx)
}

// runV3Bodies uploads everything of the V3 layout except the metadata object.
func (u *Upload) runV3Bodies(ctx context.Context) error {
	ctx = u.snap.numaHome.With(ctx)
	memfilePath, err := u.snap.MemorySnapshot.Diff.CachePath(ctx)
	if err != nil {
		return fmt.Errorf("error getting memfile diff path: %w", err)
	}

	eg, egCtx := errgroup.WithContext(ctx)

	eg.Go(func() error {
		h, err := u.snap.MemorySnapshot.DiffHeader.WaitWithContext(egCtx)
		if err != nil {
			return fmt.Errorf("wait memfile diff header: %w", err)
		}
		if h == nil {
			return nil
		}

		return storeHeaderWithMetrics(egCtx, u.store, u.paths.MemfileHeader(), uploadFileMemfileHeader, finalizeV3(h), storage.WithMetadata(u.objectMetadata))
	})

	eg.Go(func() error {
		h, err := u.snap.RootfsDiffHeader.WaitWithContext(egCtx)
		if err != nil {
			return fmt.Errorf("wait rootfs diff header: %w", err)
		}
		if h == nil {
			return nil
		}

		// Gate the header publish on the rootfs seal (deferred export): the rootfs
		// header resolves synchronously at pause time, so without this it could be
		// finalized to storage while the background seal is still running — and if
		// the seal then fails (it does not retry) storage would keep a completed
		// header with no body. The body goroutine below waits on the same seal, so
		// both rootfs uploads are gated on it while memfile/snapfile/metadata still
		// overlap it. No-op on the synchronous path (CachePath returns immediately).
		if _, err := u.snap.RootfsDiff.CachePath(egCtx); err != nil {
			return fmt.Errorf("error getting rootfs diff path: %w", err)
		}

		return storeHeaderWithMetrics(egCtx, u.store, u.paths.RootfsHeader(), uploadFileRootfsHeader, finalizeV3(h), storage.WithMetadata(u.objectMetadata))
	})

	meta := storage.WithMetadata(u.objectMetadata)

	eg.Go(func() error {
		if memfilePath == "" {
			return nil
		}

		_, endHeader := perftrace.Phase(egCtx, "upload wait memfile header")
		h, err := u.snap.MemorySnapshot.DiffHeader.WaitWithContext(egCtx)
		endHeader()
		if err != nil {
			return fmt.Errorf("wait memfile diff header: %w", err)
		}

		info, err := os.Stat(memfilePath)
		if err != nil {
			return fmt.Errorf("memfile stat: %w", err)
		}
		_, endStore := perftrace.Phase(egCtx, "upload store memfile")
		_, _, err = storage.UploadFramed(egCtx, u.store, u.paths.Memfile(), memfilePath, storage.WithMetadata(u.layerSizeMetadata(h)))
		endStore()
		if err != nil {
			return err
		}
		recordUploadCompression(egCtx, uploadFileMemfile, storage.CompressConfig{}, info.Size(), info.Size())

		return nil
	})

	eg.Go(func() error {
		// Resolve the rootfs diff path inside the group: with deferred rootfs
		// export it blocks on the background seal, so doing it here lets the
		// memfile/snapfile/metadata uploads overlap the reflink instead of
		// waiting behind it.
		rootfsPath, err := u.snap.RootfsDiff.CachePath(egCtx)
		if err != nil {
			return fmt.Errorf("error getting rootfs diff path: %w", err)
		}
		if rootfsPath == "" {
			return nil
		}

		h, err := u.snap.RootfsDiffHeader.WaitWithContext(egCtx)
		if err != nil {
			return fmt.Errorf("wait rootfs diff header: %w", err)
		}

		info, err := os.Stat(rootfsPath)
		if err != nil {
			return fmt.Errorf("rootfs stat: %w", err)
		}
		_, _, err = storage.UploadFramed(egCtx, u.store, u.paths.Rootfs(), rootfsPath, storage.WithMetadata(u.layerSizeMetadata(h)))
		if err != nil {
			return err
		}
		recordUploadCompression(egCtx, uploadFileRootfs, storage.CompressConfig{}, info.Size(), info.Size())

		return nil
	})

	eg.Go(func() error {
		// Filesystem-only snapshots resume by reboot, not snapfile restore, so
		// the snapfile (created only for its disk-flush side effect) is not uploaded.
		if u.snap.FilesystemSnapshot {
			return nil
		}

		return uploadBlobWithMetrics(egCtx, u.store, u.paths.Snapfile(), u.snap.Snapfile.Path(), uploadFileSnap, meta)
	})

	return eg.Wait()
}

// finishV3 records the ancestor builds and swaps the finalized headers into
// the local cached devices, once all objects are uploaded.
func (u *Upload) finishV3(ctx context.Context) error {
	// Body uploads done; headers must be ready by now (the per-file Goroutines
	// above already Wait-ed). Wait() is a fast lookup here.
	memfileDiffHeader, err := u.snap.MemorySnapshot.DiffHeader.WaitWithContext(ctx)
	if err != nil {
		return fmt.Errorf("wait memfile diff header: %w", err)
	}
	rootfsDiffHeader, err := u.snap.RootfsDiffHeader.WaitWithContext(ctx)
	if err != nil {
		return fmt.Errorf("wait rootfs diff header: %w", err)
	}

	if memfileDiffHeader != nil {
		if err := u.appendAncestorBuilds(ctx, nil, memfileDiffHeader.Mapping, build.Memfile); err != nil {
			return err
		}
	}
	if h := finalizeV3(memfileDiffHeader); h != nil {
		if err := u.publish(ctx, build.Memfile, h); err != nil {
			return err
		}
	}

	if rootfsDiffHeader != nil {
		if err := u.appendAncestorBuilds(ctx, nil, rootfsDiffHeader.Mapping, build.Rootfs); err != nil {
			return err
		}
	}
	if h := finalizeV3(rootfsDiffHeader); h != nil {
		if err := u.publish(ctx, build.Rootfs, h); err != nil {
			return err
		}
	}

	return nil
}

// finalizeV3 returns a shallow copy of src with IncompletePendingUpload cleared,
// or nil if src is nil. Safe shallow copy: only the bool field is mutated.
func finalizeV3(src *headers.Header) *headers.Header {
	if src == nil {
		return nil
	}
	h := *src
	h.IncompletePendingUpload = false

	return &h
}
