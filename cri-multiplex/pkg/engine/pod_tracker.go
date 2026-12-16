package engine

import "sync"

type podTracker struct {
	mu    sync.Mutex
	pods  map[string]*podInfo
	byE2B map[string]string // e2bSandboxID -> CRI sandboxID 反向索引
	// creating：e2bSandboxID -> 正在用它创建沙箱的 CRI sandboxID。Pod 记录要到 orchestrator
	// Create 成功后才加入 pods，创建期间靠它标明这个 ID 已有新的持有者。
	creating map[string]string
}

func newPodTracker() *podTracker {
	return &podTracker{
		pods:     make(map[string]*podInfo),
		byE2B:    make(map[string]string),
		creating: make(map[string]string),
	}
}

func (t *podTracker) Add(sandboxID string, info *podInfo) {
	t.mu.Lock()
	if old, ok := t.pods[sandboxID]; ok && old.e2bSandboxID != "" && t.byE2B[old.e2bSandboxID] == sandboxID {
		delete(t.byE2B, old.e2bSandboxID)
	}
	t.pods[sandboxID] = info
	if info != nil && info.e2bSandboxID != "" {
		cur, ok := t.pods[t.byE2B[info.e2bSandboxID]]
		if !ok || cur == info || !holdsE2BOver(cur, info) {
			t.byE2B[info.e2bSandboxID] = sandboxID
		}
	}
	t.mu.Unlock()
}

// holdsE2BOver 判断同一个 e2b sandbox ID 下，已在索引里的 cur 是否继续压过后加入的 next。
// Pause 之后用同一个 e2b sandbox ID 建 Resume Pod 时，两条 Pod 记录会并存：运行中的压过
// 已暂停或已停止的，状态相同则创建时间晚的压过早的。运行时后加入的总是新 Pod；重启后从
// 持久化状态恢复时加载顺序不定，所以不能只看先后。
func holdsE2BOver(cur, next *podInfo) bool {
	if cur == nil || cur.state == stateRemoved {
		return false
	}
	if curRunning, nextRunning := cur.state == stateRunning, next.state == stateRunning; curRunning != nextRunning {
		return curRunning
	}
	return cur.createdAt.After(next.createdAt)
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

// E2BOwner 返回当前持有 e2bSandboxID 的 CRI sandboxID：正在用它创建沙箱的 Pod 优先，
// 其次是反向索引指向的 Pod。
func (t *podTracker) E2BOwner(e2bSandboxID string) (string, bool) {
	t.mu.Lock()
	sandboxID, ok := t.creating[e2bSandboxID]
	if !ok {
		sandboxID, ok = t.byE2B[e2bSandboxID]
	}
	t.mu.Unlock()
	return sandboxID, ok
}

// ReserveE2B 登记 sandboxID 正在用 e2bSandboxID 创建沙箱，返回撤销函数，创建结束（成功或失败）时调用。
func (t *podTracker) ReserveE2B(e2bSandboxID, sandboxID string) (release func()) {
	if e2bSandboxID == "" {
		return func() {}
	}
	t.mu.Lock()
	t.creating[e2bSandboxID] = sandboxID
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		if t.creating[e2bSandboxID] == sandboxID {
			delete(t.creating, e2bSandboxID)
		}
		t.mu.Unlock()
	}
}

func (t *podTracker) Delete(sandboxID string) {
	t.mu.Lock()
	p, ok := t.pods[sandboxID]
	delete(t.pods, sandboxID)
	// 反向索引只在仍指向被删的这条记录时才动；它已指向别的 Pod（同一个 e2b sandbox ID
	// 的 Resume Pod）时保持不变。被删的是持有者时，交还给还在的同 ID 记录。
	if ok && p != nil && p.e2bSandboxID != "" && t.byE2B[p.e2bSandboxID] == sandboxID {
		delete(t.byE2B, p.e2bSandboxID)
		var heir *podInfo
		for _, other := range t.pods {
			if other == nil || other.e2bSandboxID != p.e2bSandboxID || other.state == stateRemoved {
				continue
			}
			if heir == nil || holdsE2BOver(other, heir) {
				heir = other
			}
		}
		if heir != nil {
			t.byE2B[p.e2bSandboxID] = heir.sandboxID
		}
	}
	t.mu.Unlock()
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
