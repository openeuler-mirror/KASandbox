package network

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	consulApi "github.com/hashicorp/consul/api"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

type StorageKV struct {
	config       Config
	slotsSize    int
	consulClient *consulApi.Client
	nodeID       string
	self         processIdentity
}

// removeKVSlotNetwork tears down the host network of a reclaimed slot; tests replace it.
var removeKVSlotNetwork = (*Slot).RemoveNetwork

func (s *StorageKV) getKVKey(slotIdx int) string {
	return fmt.Sprintf("%s/%d", s.nodeID, slotIdx)
}

func NewStorageKV(ctx context.Context, nodeID string, config Config) (*StorageKV, error) {
	consulToken := utils.RequiredEnv("CONSUL_TOKEN", "Consul token for authenticating requests to the Consul API")

	consulClient, err := newConsulClient(consulToken)
	if err != nil {
		return nil, fmt.Errorf("failed to init StorageKV consul client: %w", err)
	}

	self, err := currentProcessIdentity()
	if err != nil {
		return nil, fmt.Errorf("error reading own process identity: %w", err)
	}

	s := &StorageKV{
		config:       config,
		slotsSize:    vrtSlotsSize,
		consulClient: consulClient,
		nodeID:       nodeID,
		self:         self,
	}

	// A slot key stays in Consul until it is released, so slots of an orchestrator that died without releasing them
	// (for example it was killed) would stay reserved for good. Reclaim those whose owner process is gone.
	keys, _, err := consulClient.KV().Keys(nodeID+"/", "", nil)
	if err != nil {
		logger.L().Warn(ctx, "Cannot list Consul slot keys, orphaned slots are not reclaimed", zap.Error(err))

		return s, nil
	}
	orphaned, unowned := orphanedKVSlots(keys, nodeID, readSlotOwner)
	if unowned > 0 {
		logger.L().Warn(ctx, "Consul slot keys without an owner marker are kept; delete them by hand if no orchestrator on this node holds them",
			zap.Int("count", unowned), zap.String("prefix", nodeID+"/"))
	}
	if len(orphaned) > 0 {
		// Each reclaim runs a dozen iptables commands; do it in the background like StorageLocal. Until a key is
		// deleted its slot cannot be acquired, so nothing races with the reclaim.
		go s.reclaimOrphanedSlots(ctx, orphaned)
	}

	return s, nil
}

// orphanedKVSlots returns the indexes of the slot keys under nodeID whose owner marker names a process that no longer
// exists, and the number of keys without an owner marker. Such keys were written by a version without markers or by a
// process that died before writing one; their owner cannot be told, so they are left alone.
func orphanedKVSlots(keys []string, nodeID string, readOwner func(string) (processIdentity, bool, error)) (orphaned []int, unowned int) {
	for _, key := range keys {
		idxStr, ok := strings.CutPrefix(key, nodeID+"/")
		if !ok {
			continue
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			continue
		}
		owner, found, err := readOwner(getSlotName(idx))
		if err != nil {
			continue
		}
		if !found {
			unowned++

			continue
		}
		if owner.alive() {
			continue
		}
		orphaned = append(orphaned, idx)
	}

	return orphaned, unowned
}

// reclaimOrphanedSlots removes the host network of slots left by a dead orchestrator, then deletes their keys and
// owner markers so the slots can be acquired again.
func (s *StorageKV) reclaimOrphanedSlots(ctx context.Context, orphaned []int) {
	logger.L().Info(ctx, "Reclaiming orphaned network slots left by a previous orchestrator instance", zap.Int("count", len(orphaned)))

	kv := s.consulClient.KV()
	reclaimed := 0
	for _, idx := range orphaned {
		if ctx.Err() != nil {
			return
		}

		key := s.getKVKey(idx)
		slot, err := NewSlot(key, idx, s.config)
		if err != nil {
			logger.L().Warn(ctx, "Cannot rebuild orphaned slot for reclaim", zap.String("key", key), zap.Error(err))

			continue
		}

		// Some of the rules may be gone already and RemoveNetwork reports them; the slot counts as reclaimed once
		// its netns is gone.
		rmErr := removeKVSlotNetwork(slot)
		if _, statErr := os.Stat(filepath.Join(netNamespacesDir, slot.NamespaceID())); statErr == nil {
			logger.L().Warn(ctx, "Orphaned slot still present after reclaim, keeping its key", zap.String("key", key), zap.Error(rmErr))

			continue
		}

		pair, _, err := kv.Get(key, nil)
		if err != nil {
			logger.L().Warn(ctx, "Cannot read orphaned slot key", zap.String("key", key), zap.Error(err))

			continue
		}
		if pair != nil {
			deleted, _, err := kv.DeleteCAS(&consulApi.KVPair{Key: key, ModifyIndex: pair.ModifyIndex}, nil)
			if err != nil || !deleted {
				logger.L().Warn(ctx, "Cannot delete orphaned slot key", zap.String("key", key), zap.Bool("deleted", deleted), zap.Error(err))

				continue
			}
		}
		if err := removeSlotOwner(slot.NamespaceID()); err != nil {
			logger.L().Warn(ctx, "Failed to remove slot owner marker", zap.String("slot", slot.NamespaceID()), zap.Error(err))
		}
		reclaimed++
	}

	logger.L().Info(ctx, "Reclaimed orphaned network slots", zap.Int("reclaimed", reclaimed), zap.Int("total", len(orphaned)))
}

func newConsulClient(token string) (*consulApi.Client, error) {
	config := consulApi.DefaultConfig()
	config.Token = token

	consulClient, err := consulApi.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Consul client: %w", err)
	}

	return consulClient, nil
}

func (s *StorageKV) Acquire(_ context.Context) (*Slot, error) {
	kv := s.consulClient.KV()

	var slot *Slot

	trySlot := func(slotIdx int, key string) (*Slot, error) {
		status, _, err := kv.CAS(&consulApi.KVPair{
			Key:         key,
			ModifyIndex: 0,
		}, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to write to Consul KV: %w", err)
		}

		if status {
			return NewSlot(key, slotIdx, s.config)
		}

		return nil, nil
	}

	for randomTry := 1; randomTry <= 10; randomTry++ {
		slotIdx := rand.Intn(s.slotsSize - 1) + 1
		key := s.getKVKey(slotIdx)

		maybeSlot, err := trySlot(slotIdx, key)
		if err != nil {
			return nil, err
		}

		if maybeSlot != nil {
			slot = maybeSlot

			break
		}
	}

	if slot == nil {
		// This is a fallback for the case when all slots are taken.
		// There is no Consul lock so it's possible that multiple sandboxes will try to acquire the same slot.
		// In this case, only one of them will succeed and other will try with different slots.
		reservedKeys, _, keysErr := kv.Keys(s.nodeID+"/", "", nil)
		if keysErr != nil {
			return nil, fmt.Errorf("failed to read Consul KV: %w", keysErr)
		}

		for slotIdx := 1; slotIdx <= s.slotsSize; slotIdx++ {
			key := s.getKVKey(slotIdx)

			if slices.Contains(reservedKeys, key) {
				continue
			}

			maybeSlot, err := trySlot(slotIdx, key)
			if err != nil {
				return nil, err
			}

			if maybeSlot != nil {
				slot = maybeSlot

				break
			}
		}
	}

	if slot == nil {
		return nil, fmt.Errorf("failed to acquire IP slot: no empty slots found")
	}

	// Without the marker a slot of this process cannot be reclaimed by the next orchestrator if this one dies
	// without releasing it; the acquisition itself still succeeds.
	if err := writeSlotOwner(slot.NamespaceID(), s.self); err != nil {
		logger.L().Warn(context.Background(), "Failed to write slot owner marker", zap.String("slot", slot.NamespaceID()), zap.Error(err))
	}

	return slot, nil
}

func (s *StorageKV) Release(ips *Slot) error {
	kv := s.consulClient.KV()

	pair, _, err := kv.Get(ips.Key, nil)
	if err != nil {
		return fmt.Errorf("failed to release IPSlot: Failed to read Consul KV: %w", err)
	}

	if pair == nil {
		return fmt.Errorf("IP slot %d was already released", ips.Idx)
	}

	status, _, err := kv.DeleteCAS(&consulApi.KVPair{
		Key:         ips.Key,
		ModifyIndex: pair.ModifyIndex,
	}, nil)
	if err != nil {
		return fmt.Errorf("failed to release IPSlot: Failed to delete slot from Consul KV: %w", err)
	}

	if !status {
		return fmt.Errorf("IP slot '%d' for was already realocated", ips.Idx)
	}

	if err := removeSlotOwner(ips.NamespaceID()); err != nil {
		logger.L().Warn(context.Background(), "Failed to remove slot owner marker", zap.String("slot", ips.NamespaceID()), zap.Error(err))
	}

	return nil
}
