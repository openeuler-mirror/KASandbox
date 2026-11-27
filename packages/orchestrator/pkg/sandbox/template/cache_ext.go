//go:build linux

package template

import (
	"context"
	"time"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"go.uber.org/zap"
)

// templateTTL is how long a template stays cached after its last access when
// its sandboxes may run for up to maxSandboxLengthHours.
func templateTTL(maxSandboxLengthHours int64) time.Duration {
	ttl := templateExpiration
	if maxSandboxLengthHours > 0 {
		ttl = max(ttl, time.Duration(maxSandboxLengthHours)*time.Hour+templateExpirationBuffer)
	}

	return ttl
}

// getCachedTemplate returns the template cached under key, or nil. Like a hit
// in getTemplateWithFetch, it touches the entry and extends its TTL to ttl.
func (c *Cache) getCachedTemplate(ctx context.Context, key string, ttl time.Duration) Template {
	c.extendMu.Lock()
	item := c.cache.Get(key)
	if item != nil && item.TTL() < ttl {
		// Another team with a shorter max length cached this entry; extend it.
		c.cache.Set(key, item.Value(), ttl)
	}
	c.extendMu.Unlock()

	if item == nil {
		return nil
	}

	hitsMetric.Add(ctx, 1)

	return item.Value()
}

// cachedTemplate returns the cached template of buildID, or nil. GetTemplate
// returns it before creating a new template, and with it a cache directory,
// that would only be dropped.
func (c *Cache) cachedTemplate(ctx context.Context, buildID string, opts []GetTemplateOpts) Template {
	var maxLen int64
	if len(opts) > 0 {
		maxLen = opts[0].MaxSandboxLengthHours
	}

	return c.getCachedTemplate(ctx, storage.Paths{BuildID: buildID}.CacheKey(), templateTTL(maxLen))
}

// dropUnused removes the cache directory of tmpl when a concurrent request
// cached the build first and got is another template: tmpl is dropped
// unfetched, so its cache directory is empty and used by no one. AddSnapshot's
// localFiles, when non-nil, is the cache directory of the snapshot files; the
// cached template takes it over and removes it on eviction.
func (c *Cache) dropUnused(ctx context.Context, tmpl *storageTemplate, got Template) Template {
	if got != Template(tmpl) {
		if err := tmpl.Files().Close(); err != nil {
			logger.L().Warn(ctx, "failed to remove the cache directory of an unused template", logger.WithBuildID(tmpl.Files().BuildID), zap.Error(err))
		}
	}

	return got
}
