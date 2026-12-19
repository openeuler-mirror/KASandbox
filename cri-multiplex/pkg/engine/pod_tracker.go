package engine

import "sync"

type podTracker struct {
	mu    sync.Mutex
	pods  map[string]*podInfo
	byE2B map[string]string // e2bSandboxID -> CRI sandboxID 反向索引
}

func newPodTracker() *podTracker {
	return &podTracker{
		pods:  make(map[string]*podInfo),
		byE2B: make(map[string]string),
	}
}

// Add 加入一条 Pod 记录，并让它接管自己 e2b sandbox ID 的反查。Pause 之后可以用同一个
// e2b sandbox ID 建 Resume Pod，这时源 Pod 的记录可能还在：后加入的 Resume Pod 成为该 ID 的
// 持有者。重启恢复时由调用方按创建时间从早到晚加入，结果相同。
func (t *podTracker) Add(sandboxID string, info *podInfo) {
	t.mu.Lock()
	if old, ok := t.pods[sandboxID]; ok && old.e2bSandboxID != "" && t.byE2B[old.e2bSandboxID] == sandboxID {
		delete(t.byE2B, old.e2bSandboxID)
	}
	t.pods[sandboxID] = info
	if info != nil && info.e2bSandboxID != "" {
		t.byE2B[info.e2bSandboxID] = sandboxID
	}
	t.mu.Unlock()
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

func (t *podTracker) Delete(sandboxID string) {
	t.mu.Lock()
	p, ok := t.pods[sandboxID]
	delete(t.pods, sandboxID)
	// 反查只在仍指向被删的这条记录时才动；它已指向同一个 e2b sandbox ID 的另一个 Pod 时保持
	// 不变。被删的是持有者时，交还给还在的同 ID 记录里创建最晚的那条。这里只读 e2bSandboxID
	// 和 createdAt，两者在记录建立后都不再修改。
	if ok && p != nil && p.e2bSandboxID != "" && t.byE2B[p.e2bSandboxID] == sandboxID {
		delete(t.byE2B, p.e2bSandboxID)
		var heir *podInfo
		for _, other := range t.pods {
			if other == nil || other.e2bSandboxID != p.e2bSandboxID {
				continue
			}
			if heir == nil || other.createdAt.After(heir.createdAt) {
				heir = other
			}
		}
		if heir != nil {
			t.byE2B[p.e2bSandboxID] = heir.sandboxID
		}
	}
	t.mu.Unlock()
}

// State 返回 Pod 当前的状态。podInfo.state 只在持有 t.mu 时读写：tracker 自己（List）在锁内
// 直接读，其余地方一律经 State、SetState、Persisted，读和写用的是同一把锁。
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
