package storage

import (
	"context"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"go.uber.org/zap"
)

// storeFileFast stores the file by a hard link (E2B_FS_STORE_LINK); done is
// false when that does not apply.
func (o *fsObject) storeFileFast(ctx context.Context, path string) (bool, error) {
	n, linked := storeFileLink(path, o.path)
	if linked {
		logger.L().Debug(ctx, "Stored file to filesystem",
			zap.String("object", o.path),
			zap.String("source", path),
			zap.Int64("size_uncompressed", n),
			zap.String("compression", "none"),
			zap.Bool("linked", true),
		)
	}

	return linked, nil
}
