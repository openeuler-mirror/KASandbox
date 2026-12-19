package engine

import (
	"sync"
	"time"
)

type podTracker struct {
	mu    sync.Mutex
	pods  map[string]*podInfo
	byE2B map[string]string // e2bSandboxID -> CRI sandboxID 反向索引
	seq   uint64            // 已发出的最大加入序号
}

func newPodTracker() *podTracker {
	return &podTracker{
		pods:  make(map[string]*podInfo),
		byE2B: make(map[string]string),
	}
}

// Add 加入一条 Pod 记录，并让它接管自己 e2b sandbox ID 的反查。Pause 之后可以用同一个
// e2b sandbox ID 建 Resume Pod，这时源 Pod 的记录可能还在：后加入的 Resume Pod 成为该 ID 的
// 持有者。新记录在这里领一个递增的加入序号，它随记录落盘，重启后据此还原加入的先后。
// createdAt 可以由 AdminCreate 的调用方指定，不能用来判断先后。
func (t *podTracker) Add(sandboxID string, info *podInfo) {
	t.mu.Lock()
	if info != nil && info.joinSeq == 0 {
		t.seq++
		info.joinSeq = t.seq
	}
	t.addLocked(sandboxID, info)
	t.mu.Unlock()
}

// Restore 把重启前落盘的记录放回 tracker，保留它原来的加入序号；旧版本留下的记录没有序号，
// 保持 0。调用方按 joinedBefore 的顺序从早到晚调用，同一个 e2b sandbox ID 下最后放回的成为持有者。
func (t *podTracker) Restore(sandboxID string, info *podInfo) {
	t.mu.Lock()
	if info != nil && info.joinSeq > t.seq {
		t.seq = info.joinSeq
	}
	t.addLocked(sandboxID, info)
	t.mu.Unlock()
}

func (t *podTracker) addLocked(sandboxID string, info *podInfo) {
	if old, ok := t.pods[sandboxID]; ok && old.e2bSandboxID != "" && t.byE2B[old.e2bSandboxID] == sandboxID {
		delete(t.byE2B, old.e2bSandboxID)
	}
	t.pods[sandboxID] = info
	if info != nil && info.e2bSandboxID != "" {
		t.byE2B[info.e2bSandboxID] = sandboxID
	}
}

// joinedBefore 报告记录 a 是否比 b 先加入。有加入序号的按序号比。旧版本留下的记录没有序号（0），
// 排在有序号的之前；它们之间运行中的算后加入（Pause 之后源 Pod 不再是运行中），再按 createdAt。
func joinedBefore(aSeq, bSeq uint64, aState, bState e2bState, aCreated, bCreated time.Time) bool {
	if aSeq != bSeq {
		return aSeq < bSeq
	}
	if aSeq != 0 {
		return false
	}
	if aRun, bRun := aState == stateRunning, bState == stateRunning; aRun != bRun {
		return bRun
	}
	return aCreated.Before(bCreated)
}

func (t *podTracker) Get(sandboxID string) (*podInfo, bool) {
	t.mu.Lock()
	p, ok := t.pods[sandboxID]
	t.mu.Unlock()
	return p, ok
}

// GetByE2B 按 e2bSandboxID 反查 pod
func (t *podTracker) GetByE2B(e2bSandboxID string) (*podInfo, bool) {
	t.mu.Lock()
	sandboxID, ok := t.byE2B[e2bSandboxID]
	if !ok {
		t.mu.Unlock()
		return nil, false
	}
	p, ok := t.pods[sandboxID]
	t.mu.Unlock()
	return p, ok
}

// E2BOwner 返回当前持有 e2bSandboxID 的 CRI sandboxID。
func (t *podTracker) E2BOwner(e2bSandboxID string) (string, bool) {
	t.mu.Lock()
	sandboxID, ok := t.byE2B[e2bSandboxID]
	t.mu.Unlock()
	return sandboxID, ok
}

// SetE2BOwner 把 e2bSandboxID 的反查指向 sandboxID。这条记录不在、或不属于这个 e2b sandbox ID
// 时不改，返回 false。
func (t *podTracker) SetE2BOwner(e2bSandboxID, sandboxID string) bool {
	t.mu.Lock()
	p, ok := t.pods[sandboxID]
	ok = ok && p != nil && e2bSandboxID != "" && p.e2bSandboxID == e2bSandboxID
	if ok {
		t.byE2B[e2bSandboxID] = sandboxID
	}
	t.mu.Unlock()
	return ok
}

// SharedE2B 返回被两条及以上记录共用的 e2b sandbox ID，以及共用它的记录。
func (t *podTracker) SharedE2B() map[string][]*podInfo {
	t.mu.Lock()
	groups := make(map[string][]*podInfo)
	for _, p := range t.pods {
		if p != nil && p.e2bSandboxID != "" {
			groups[p.e2bSandboxID] = append(groups[p.e2bSandboxID], p)
		}
	}
	t.mu.Unlock()
	for id, pods := range groups {
		if len(pods) < 2 {
			delete(groups, id)
		}
	}
	return groups
}

func (t *podTracker) Delete(sandboxID string) {
	t.mu.Lock()
	p, ok := t.pods[sandboxID]
	delete(t.pods, sandboxID)
	// 反查只在仍指向被删的这条记录时才动；它已指向同一个 e2b sandbox ID 的另一个 Pod 时保持
	// 不变。被删的是持有者时，交还给还在的同 ID 记录里最后加入的那条。
	if ok && p != nil && p.e2bSandboxID != "" && t.byE2B[p.e2bSandboxID] == sandboxID {
		delete(t.byE2B, p.e2bSandboxID)
		var heir *podInfo
		for _, other := range t.pods {
			if other == nil || other.e2bSandboxID != p.e2bSandboxID {
				continue
			}
			if heir == nil || joinedBefore(heir.joinSeq, other.joinSeq, heir.state, other.state, heir.createdAt, other.createdAt) {
				heir = other
			}
		}
		if heir != nil {
			t.byE2B[p.e2bSandboxID] = heir.sandboxID
		}
	}
	t.mu.Unlock()
}

// State 返回 Pod 当前的状态。podInfo.state 只在持有 t.mu 时读写：tracker 自己（List、Delete）
// 在锁内直接读，其余地方一律经 State、SetState、Persisted，读和写用的是同一把锁。
func (t *podTracker) State(p *podInfo) e2bState {
	if p == nil {
		return stateRemoved
	}
	t.mu.Lock()
	s := p.state
	t.mu.Unlock()
	return s
}

// SetState 修改 Pod 的状态，见 State 的说明。
func (t *podTracker) SetState(p *podInfo, s e2bState) {
	if p == nil {
		return
	}
	t.mu.Lock()
	p.state = s
	t.mu.Unlock()
}

// Persisted 在锁内取 Pod 的持久化快照，其中的 State 不会和并发的 SetState 交错。
func (t *podTracker) Persisted(p *podInfo) E2BPodState {
	t.mu.Lock()
	out := p.toPersistedState()
	t.mu.Unlock()
	return out
}

// List 返回所有非 Removed 的 pod（用于 ListPodSandbox / ListContainers）
func (t *podTracker) List() []*podInfo {
	t.mu.Lock()
	out := make([]*podInfo, 0, len(t.pods))
	for _, v := range t.pods {
		if v.state != stateRemoved {
			out = append(out, v)
		}
	}
	t.mu.Unlock()
	return out
}
