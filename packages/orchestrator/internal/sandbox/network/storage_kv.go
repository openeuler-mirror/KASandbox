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
	"time"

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
	owner        kvSlotOwner
}

// removeKVSlotNetwork tears down the host network of a reclaimed slot; tests replace it.
var removeKVSlotNetwork = (*Slot).RemoveNetwork

// kvReclaimListTimeout bounds the listing of the slot keys when looking for orphaned slots.
const kvReclaimListTimeout = 30 * time.Second

// kvSlotOwner identifies the orchestrator holding a slot key and is stored as the key's value. The CAS that creates
// the key writes it, and deleting the key removes it, so a held key always names its holder. The boot ID tells
// owners of an earlier boot apart: their pid and start time may match a process of this boot.
type kvSlotOwner struct {
	proc   processIdentity
	bootID string
}

func (o kvSlotOwner) String() string {
	return fmt.Sprintf("%s %s", o.proc, o.bootID)
}

// alive reports whether the owner can still hold slots: it was started in this boot and its process still exists.
func (o kvSlotOwner) alive(bootID string) bool {
	return o.bootID == bootID && o.proc.alive()
}

func parseKVSlotOwner(value []byte) (kvSlotOwner, bool) {
	fields := strings.Fields(string(value))
	if len(fields) != 3 {
		return kvSlotOwner{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return kvSlotOwner{}, false
	}
	startTime, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return kvSlotOwner{}, false
	}

	return kvSlotOwner{proc: processIdentity{pid: pid, startTime: startTime}, bootID: fields[2]}, true
}

func currentKVSlotOwner() (kvSlotOwner, error) {
	proc, err := currentProcessIdentity()
	if err != nil {
		return kvSlotOwner{}, err
	}
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return kvSlotOwner{}, err
	}

	return kvSlotOwner{proc: proc, bootID: strings.TrimSpace(string(bootID))}, nil
}

func (s *StorageKV) getKVKey(slotIdx int) string {
	return fmt.Sprintf("%s/%d", s.nodeID, slotIdx)
}

func NewStorageKV(ctx context.Context, nodeID string, config Config) (*StorageKV, error) {
	consulToken := utils.RequiredEnv("CONSUL_TOKEN", "Consul token for authenticating requests to the Consul API")

	consulClient, err := newConsulClient(consulToken)
	if err != nil {
		return nil, fmt.Errorf("failed to init StorageKV consul client: %w", err)
	}

	owner, err := currentKVSlotOwner()
	if err != nil {
		return nil, fmt.Errorf("error reading own process identity: %w", err)
	}

	s := &StorageKV{
		config:       config,
		slotsSize:    vrtSlotsSize,
		consulClient: consulClient,
		nodeID:       nodeID,
		owner:        owner,
	}

	// A slot key stays in Consul until it is released, so slots of an orchestrator that died without releasing them
	// (it was killed or the host rebooted) would stay reserved for good. Reclaim those whose owner is gone. Each
	// reclaim runs a dozen iptables commands, so it runs in the background like StorageLocal; it only deletes keys of
	// dead owners, which nothing else can acquire until they are deleted.
	go s.reclaimOrphanedSlots(ctx)

	return s, nil
}

type orphanedKVSlot struct {
	idx         int
	modifyIndex uint64
}

// orphanedKVSlots returns the slot keys under nodeID whose owner is gone, and the number of keys without a readable
// owner. Those were written by a version that did not store the owner; they are left alone.
func orphanedKVSlots(pairs consulApi.KVPairs, nodeID, bootID string) (orphaned []orphanedKVSlot, unowned int) {
	for _, pair := range pairs {
		idxStr, ok := strings.CutPrefix(pair.Key, nodeID+"/")
		if !ok {
			continue
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			continue
		}
		owner, ok := parseKVSlotOwner(pair.Value)
		if !ok {
			unowned++

			continue
		}
		if owner.alive(bootID) {
			continue
		}
		orphaned = append(orphaned, orphanedKVSlot{idx: idx, modifyIndex: pair.ModifyIndex})
	}

	return orphaned, unowned
}

// reclaimOrphanedSlots removes the host network of slots left by a dead orchestrator, then deletes their keys so the
// slots can be acquired again.
func (s *StorageKV) reclaimOrphanedSlots(ctx context.Context) {
	kv := s.consulClient.KV()

	listCtx, cancel := context.WithTimeout(ctx, kvReclaimListTimeout)
	pairs, _, err := kv.List(s.nodeID+"/", (&consulApi.QueryOptions{}).WithContext(listCtx))
	cancel()
	if err != nil {
		logger.L().Warn(ctx, "Cannot list Consul slot keys, orphaned slots are not reclaimed", zap.Error(err))

		return
	}

	orphaned, unowned := orphanedKVSlots(pairs, s.nodeID, s.owner.bootID)
	if unowned > 0 {
		logger.L().Warn(ctx, "Consul slot keys without an owner are kept; delete them by hand if no orchestrator on this node holds them",
			zap.Int("count", unowned), zap.String("prefix", s.nodeID+"/"))
	}
	if len(orphaned) == 0 {
		return
	}

	logger.L().Info(ctx, "Reclaiming orphaned network slots left by a previous orchestrator instance", zap.Int("count", len(orphaned)))

	reclaimed := 0
	for _, o := range orphaned {
		if ctx.Err() != nil {
			return
		}

		key := s.getKVKey(o.idx)
		slot, err := NewSlot(key, o.idx, s.config)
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

		// Delete the key only as it was listed, with the dead owner.
		deleted, _, err := kv.DeleteCAS(&consulApi.KVPair{Key: key, ModifyIndex: o.modifyIndex}, (&consulApi.WriteOptions{}).WithContext(ctx))
		if err != nil || !deleted {
			logger.L().Warn(ctx, "Cannot delete orphaned slot key", zap.String("key", key), zap.Bool("deleted", deleted), zap.Error(err))

			continue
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
			Value:       []byte(s.owner.String()),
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

	return nil
}
