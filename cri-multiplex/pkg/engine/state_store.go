package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
)

type RouteRecord struct {
	Kind      string     `json:"kind"`
	ID        string     `json:"id"`
	Engine    EngineType `json:"engine"`
	SandboxID string     `json:"sandbox_id,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type CleanupTask struct {
	ID           string     `json:"id"`
	Runtime      EngineType `json:"runtime"`
	SandboxID    string     `json:"sandbox_id"`
	ResourceType string     `json:"resource_type"`
	Reason       string     `json:"reason"`
	Attempts     int        `json:"attempts"`
	LastError    string     `json:"last_error,omitempty"`
	NextRetryAt  time.Time  `json:"next_retry_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// persistedState 的固定字段只有 version/routes/cleanup_tasks；其余顶层键全部保存在
// Sections 里（e2b、android、e2b_operations 等），保证旧版本回滚后仍能读到同样的布局。
// 未被 UpdateBackendState 认领的节点以及 SaveBackendState 写入的叶子为 json.RawMessage；
// 被 UpdateBackendState 认领的节点原地替换为 Go 结构体指针，落盘时一步直出。
type persistedState struct {
	Version      int
	Routes       []RouteRecord
	CleanupTasks []CleanupTask
	Sections     map[string]any
}

func (p persistedState) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(p.Sections)+3)
	for key, value := range p.Sections {
		out[key] = value
	}
	out["version"] = p.Version
	if len(p.Routes) > 0 {
		out["routes"] = p.Routes
	}
	if len(p.CleanupTasks) > 0 {
		out["cleanup_tasks"] = p.CleanupTasks
	}
	return json.Marshal(out)
}

func (p *persistedState) UnmarshalJSON(data []byte) error {
	raw := make(map[string]json.RawMessage)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var sections map[string]any
	for key, value := range raw {
		switch key {
		case "version":
			if err := json.Unmarshal(value, &p.Version); err != nil {
				return err
			}
		case "routes":
			if err := json.Unmarshal(value, &p.Routes); err != nil {
				return err
			}
		case "cleanup_tasks":
			if err := json.Unmarshal(value, &p.CleanupTasks); err != nil {
				return err
			}
		default:
			if sections == nil {
				sections = make(map[string]any, len(raw))
			}
			sections[key] = value
		}
	}
	p.Sections = sections
	return nil
}

type StateStore interface {
	SaveRoute(RouteRecord) error
	DeleteRoute(kind, id string) error
	LoadRoutes() ([]RouteRecord, error)

	SaveCleanupTask(CleanupTask) error
	DeleteCleanupTask(id string) error
	LoadCleanupTasks() ([]CleanupTask, error)

	// 通用后端状态 KV：点分路径只支持 1 段（顶层键）或 2 段（<section>.<key>）。
	SaveBackendState(path string, value any) error
	LoadBackendState(path string, dst any) (bool, error)
	DeleteBackendState(path string) error
	// UpdateBackendState 在存储锁内对 path 执行原地读改写，并在释放存储锁后等待合批落盘。
	// targetType 为期望的指针类型（如 reflect.TypeFor[*T]()，可为 nil）；newValue 返回新分配的 *T；
	// mutate 接收该指针并返回是否发生变更。写入 *T 的值归存储层独占，调用方在 mutate 返回后不得修改其中的 map/slice/指针。
	UpdateBackendState(path string, targetType reflect.Type, newValue func() any, mutate func(val any) (changed bool, err error)) error
}

// UpdateBackendState 为各后端提供类型安全的原地读改写入口，并在合批落盘完成后返回。
// 写入 *T 的值归存储层独占，调用方返回后不得再修改其中的 map/slice/指针。
func UpdateBackendState[T any](store StateStore, path string, mutate func(v *T) (changed bool, err error)) error {
	if store == nil {
		return nil
	}
	return store.UpdateBackendState(
		path,
		reflect.TypeFor[*T](),
		func() any { return new(T) },
		func(val any) (bool, error) { return mutate(val.(*T)) },
	)
}

type JSONStateStore struct {
	mu       sync.Mutex
	path     string
	state    persistedState
	disabled bool
	// persist 为 false 时只维护内存态：构造时不读取 state.json，保存时也不落盘。
	// 进程内仍可通过 Load*/Save* 读写同一份内存状态。
	persist bool
	// pending/inflight/flushing/dirty are protected by mu. A single writer preserves
	// snapshot order while later mutations accumulate into the next pending batch.
	// dirty marks that the last flush failed so in-memory state may be newer than disk.
	pending  *stateWriteBatch
	inflight *stateWriteBatch // batch currently being written (may be nil)
	flushing bool
	dirty    bool
	// Set at construction; tests can wrap the real writer before starting calls.
	writeSnapshot func([]byte) error
}

// LazyStateStore is an optional StateStore extension: update memory and schedule
// a durable flush without waiting for fsync. Sync waits for scheduled writes and
// retries if the last flush failed.
type LazyStateStore interface {
	SaveBackendStateLazy(path string, value any) error
	Sync() error
}

type stateWriteBatch struct {
	done     chan struct{}
	err      error // published by closing done
	rollback []func()
}

func NewJSONStateStore(dir string) (*JSONStateStore, error) {
	return NewJSONStateStoreWithPersistence(dir, true)
}

// NewJSONStateStoreWithPersistence 构造状态存储。persist=false 时只保留内存态，
// 不读取也不写入 state.json。
func NewJSONStateStoreWithPersistence(dir string, persist bool) (*JSONStateStore, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", dir, err)
	}
	store := &JSONStateStore{
		path:    filepath.Join(dir, "state.json"),
		persist: persist,
		state: persistedState{
			Version: 1,
		},
	}
	store.writeSnapshot = func(data []byte) error { return writeStateSnapshot(store.path, data) }
	if !store.persist {
		return store, nil
	}
	if data, err := os.ReadFile(store.path); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &store.state); err != nil {
			// 规格：state 读取/解析失败不得阻断启动，必须降级为空状态继续服务。
			// 但也不丢现场：先按既有日志格式告警（e2b-verify 19/1.4 断言这行），
			// 再把坏文件改名隔离（best-effort，失败也只告警）。
			log.Printf("[state] warning: failed to load %s: %v", store.path, err)
			backup := fmt.Sprintf("%s.corrupt-%d", store.path, time.Now().UnixNano())
			if renameErr := os.Rename(store.path, backup); renameErr != nil {
				log.Printf("[state] warning: failed to quarantine corrupt state %s: %v", store.path, renameErr)
			} else {
				log.Printf("[state] warning: corrupt state quarantined as %s; continuing with empty state", backup)
			}
			store.state = persistedState{Version: 1}
		}
	} else if err != nil && !os.IsNotExist(err) {
		log.Printf("[state] warning: failed to read %s: %v", store.path, err)
	}
	if store.state.Version == 0 {
		store.state.Version = 1
	}
	return store, nil
}

func (s *JSONStateStore) SaveRoute(r RouteRecord) error {
	if s == nil || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Version = 1
	r.UpdatedAt = time.Now()
	s.state.Routes = upsertRouteRecord(s.state.Routes, r)
	return s.flushLocked()
}

func (s *JSONStateStore) DeleteRoute(kind, id string) error {
	if s == nil || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Version = 1
	s.state.Routes = deleteRouteRecord(s.state.Routes, kind, id)
	return s.flushLocked()
}

func (s *JSONStateStore) LoadRoutes() ([]RouteRecord, error) {
	if s == nil || s.disabled {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneRouteRecords(s.state.Routes), nil
}

func (s *JSONStateStore) SaveCleanupTask(task CleanupTask) error {
	if s == nil || s.disabled || task.ID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	task.UpdatedAt = now
	s.state.CleanupTasks = upsertCleanupTask(s.state.CleanupTasks, task)
	return s.flushLocked()
}

func (s *JSONStateStore) DeleteCleanupTask(id string) error {
	if s == nil || s.disabled || id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.CleanupTasks = deleteCleanupTask(s.state.CleanupTasks, id)
	return s.flushLocked()
}

func (s *JSONStateStore) LoadCleanupTasks() ([]CleanupTask, error) {
	if s == nil || s.disabled {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CleanupTask, len(s.state.CleanupTasks))
	copy(out, s.state.CleanupTasks)
	return out, nil
}

// reservedStateSections 是 persistedState 的固定字段，不能被后端 KV 当作 section 占用：
// MarshalJSON 会用结构体字段覆盖同名 section，写进去的值随后会让下一次反序列化失败。
var reservedStateSections = map[string]struct{}{
	"version":       {},
	"routes":        {},
	"cleanup_tasks": {},
}

// splitBackendStatePath 把点分路径拆成 (section, key)；只支持 1 段或 2 段。
func splitBackendStatePath(path string) (string, string, error) {
	parts := strings.Split(path, ".")
	switch len(parts) {
	case 1:
		if parts[0] == "" {
			return "", "", fmt.Errorf("empty backend state path")
		}
		if err := checkReservedStateSection(path, parts[0]); err != nil {
			return "", "", err
		}
		return parts[0], "", nil
	case 2:
		if parts[0] == "" || parts[1] == "" {
			return "", "", fmt.Errorf("invalid backend state path %q", path)
		}
		if err := checkReservedStateSection(path, parts[0]); err != nil {
			return "", "", err
		}
		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("invalid backend state path %q: only <section> or <section>.<key> is supported", path)
	}
}

func checkReservedStateSection(path, section string) error {
	if _, ok := reservedStateSections[section]; ok {
		return fmt.Errorf("backend state path %q uses reserved section %q", path, section)
	}
	return nil
}

func (s *JSONStateStore) SaveBackendState(path string, value any) error {
	if s == nil || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveBackendStateLocked(path, value)
}

// SaveBackendStateWithPodRoutes 将由同一后端串行维护的状态和 Pod 路由写入同一个快照。
func (s *JSONStateStore) SaveBackendStateWithPodRoutes(path string, value any, backend EngineType, podIDs []string) error {
	if s == nil || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	section, key, err := splitBackendStatePath(path)
	if err != nil {
		return err
	}
	var previousVal any
	var hadPrevious bool
	if key == "" {
		previousVal, hadPrevious = s.state.Sections[section]
	} else {
		children, secExisted, err := s.ensureSectionChildrenLocked(section, false)
		if err != nil {
			return err
		}
		if secExisted {
			previousVal, hadPrevious = children[key]
		}
	}
	writtenRaw, err := s.setBackendStateLocked(path, value)
	if err != nil {
		return err
	}

	previous := make(map[string]RouteRecord, len(podIDs))
	updates := make(map[string]RouteRecord, len(podIDs))
	now := time.Now()
	for _, id := range podIDs {
		updates[id] = RouteRecord{Kind: "pod", ID: id, Engine: backend, UpdatedAt: now}
	}
	routes := make([]RouteRecord, 0, len(s.state.Routes)+len(updates))
	for _, route := range s.state.Routes {
		if updated, updating := updates[route.ID]; route.Kind == "pod" && updating {
			previous[route.ID] = route
			routes = append(routes, updated)
		} else {
			routes = append(routes, route)
		}
	}
	for id, updated := range updates {
		if _, exists := previous[id]; !exists {
			routes = append(routes, updated)
		}
	}
	s.state.Routes = routes
	if !s.persist {
		return nil
	}
	s.scheduleFlushLocked()
	s.pending.rollback = append(s.pending.rollback, func() {
		if key == "" {
			if sameRawBytes(s.state.Sections[section], writtenRaw) {
				if !hadPrevious {
					delete(s.state.Sections, section)
				} else {
					s.state.Sections[section] = previousVal
				}
			}
		} else if children, ok := s.state.Sections[section].(map[string]any); ok && sameRawBytes(children[key], writtenRaw) {
			if !hadPrevious {
				delete(children, key)
				if len(children) == 0 {
					delete(s.state.Sections, section)
				}
			} else {
				children[key] = previousVal
			}
		}
		// 保留写盘期间其他调用方更新或删除的路由。
		restored := s.state.Routes[:0]
		for _, route := range s.state.Routes {
			if updated, ok := updates[route.ID]; ok && route == updated {
				if old, found := previous[route.ID]; found {
					restored = append(restored, old)
				}
			} else {
				restored = append(restored, route)
			}
		}
		s.state.Routes = restored
	})
	return s.flushLocked()
}

// SaveBackendStateLazy applies the mutation in memory and schedules a flush,
// but does not wait for disk sync. Call Sync (or a later Save*/Delete*) when
// durability must be observed before returning to the caller.
func (s *JSONStateStore) SaveBackendStateLazy(path string, value any) error {
	if s == nil || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.setBackendStateLocked(path, value); err != nil {
		return err
	}
	s.scheduleFlushLocked()
	return nil
}

// Sync waits until all previously scheduled state writes have finished, and
// flushes again if the last flush failed.
func (s *JSONStateStore) Sync() error {
	if s == nil || s.disabled || !s.persist {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.syncIfDirtyLocked()
}

// syncIfDirtyLocked 等待覆盖当前内存状态的落盘完成；若上次写盘失败导致内存仍有未落盘变更，
// 则触发一次补刷。按 pending -> inflight -> dirty 顺序至多等待一个批次，避免持续写入下饥饿。
func (s *JSONStateStore) syncIfDirtyLocked() error {
	if !s.persist {
		return nil
	}
	if s.pending != nil {
		return s.flushLocked()
	}
	if s.inflight != nil {
		batch := s.inflight
		s.mu.Unlock()
		<-batch.done
		err := batch.err
		s.mu.Lock()
		return err
	}
	if s.dirty {
		return s.flushLocked()
	}
	return nil
}

func (s *JSONStateStore) saveBackendStateLocked(path string, value any) error {
	if _, err := s.setBackendStateLocked(path, value); err != nil {
		return err
	}
	return s.flushLocked()
}

func (s *JSONStateStore) scheduleFlushLocked() {
	if s == nil || s.disabled || !s.persist {
		return
	}
	if s.pending == nil {
		s.pending = &stateWriteBatch{done: make(chan struct{})}
	}
	if !s.flushing {
		s.flushing = true
		go s.flushBatches()
	}
}

func isEmptyEntry(v any) bool {
	if v == nil {
		return true
	}
	raw, ok := v.(json.RawMessage)
	return ok && len(raw) == 0
}

func sameRawBytes(v any, target json.RawMessage) bool {
	raw, ok := v.(json.RawMessage)
	return ok && bytes.Equal(raw, target)
}

func decodeEntryInto(path string, cur any, dst any) error {
	if raw, ok := cur.(json.RawMessage); ok {
		if err := json.Unmarshal(raw, dst); err != nil {
			return fmt.Errorf("decode backend state %s: %w", path, err)
		}
		return nil
	}
	data, err := json.Marshal(cur)
	if err != nil {
		return fmt.Errorf("encode backend state %s: %w", path, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decode backend state %s: %w", path, err)
	}
	return nil
}

func (s *JSONStateStore) ensureSectionChildrenLocked(section string, create bool) (map[string]any, bool, error) {
	cur, ok := s.state.Sections[section]
	if !ok || isEmptyEntry(cur) {
		if !create {
			return nil, false, nil
		}
		if s.state.Sections == nil {
			s.state.Sections = make(map[string]any)
		}
		children := make(map[string]any)
		s.state.Sections[section] = children
		return children, true, nil
	}
	if children, isMap := cur.(map[string]any); isMap {
		return children, true, nil
	}
	var rawChildren map[string]json.RawMessage
	if err := decodeEntryInto(section, cur, &rawChildren); err != nil {
		return nil, false, fmt.Errorf("decode backend section %s: %w", section, err)
	}
	if rawChildren == nil && !create {
		return nil, false, nil
	}
	children := make(map[string]any, len(rawChildren))
	for k, v := range rawChildren {
		children[k] = v
	}
	if s.state.Sections == nil {
		s.state.Sections = make(map[string]any)
	}
	s.state.Sections[section] = children
	return children, true, nil
}

func (s *JSONStateStore) UpdateBackendState(path string, targetType reflect.Type, newValue func() any, mutate func(val any) (changed bool, err error)) error {
	if s == nil || s.disabled {
		return nil
	}
	if newValue == nil || mutate == nil {
		return fmt.Errorf("backend state update %q requires non-nil callbacks", path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	section, key, err := splitBackendStatePath(path)
	if err != nil {
		return err
	}
	var cur any
	var existed bool
	if key == "" {
		cur, existed = s.state.Sections[section]
	} else {
		children, secExisted, err := s.ensureSectionChildrenLocked(section, false)
		if err != nil {
			return err
		}
		if secExisted {
			cur, existed = children[key]
		}
	}

	var ptr any
	if existed && cur != nil && targetType != nil && reflect.TypeOf(cur) == targetType {
		ptr = cur
	} else {
		ptr = newValue()
		if existed && !isEmptyEntry(cur) {
			if err := decodeEntryInto(path, cur, ptr); err != nil {
				return err
			}
		}
	}

	changed, err := mutate(ptr)
	if err != nil {
		return err
	}
	if !changed {
		if existed && ptr != cur && s.inflight == nil && s.pending == nil {
			if _, wasRaw := cur.(json.RawMessage); wasRaw {
				if key == "" {
					s.state.Sections[section] = ptr
				} else if children, secExisted, err := s.ensureSectionChildrenLocked(section, false); err == nil && secExisted {
					children[key] = ptr
				}
			}
		}
		return s.syncIfDirtyLocked()
	}

	s.state.Version = 1
	if key == "" {
		if s.state.Sections == nil {
			s.state.Sections = make(map[string]any)
		}
		s.state.Sections[section] = ptr
	} else {
		children, _, err := s.ensureSectionChildrenLocked(section, true)
		if err != nil {
			return err
		}
		children[key] = ptr
	}
	return s.flushLocked()
}

// setBackendStateLocked 只改内存，不落盘；调用方决定何时 flush。
// SaveBackendState 系列保持当场序列化为 json.RawMessage，隔离调用方内存并在非法值时立即报错。
func (s *JSONStateStore) setBackendStateLocked(path string, value any) (json.RawMessage, error) {
	section, key, err := splitBackendStatePath(path)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("marshal backend state %s: %w", path, err)
	}
	raw := json.RawMessage(data)
	s.state.Version = 1
	if key == "" {
		if s.state.Sections == nil {
			s.state.Sections = make(map[string]any)
		}
		s.state.Sections[section] = raw
		return raw, nil
	}

	children, _, err := s.ensureSectionChildrenLocked(section, true)
	if err != nil {
		return nil, err
	}
	children[key] = raw
	return raw, nil
}

// LoadBackendState 读取 "<section>" 或 "<section>.<key>"；不存在时返回 (false, nil)。
func (s *JSONStateStore) LoadBackendState(path string, dst any) (bool, error) {
	if s == nil || s.disabled {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadBackendStateLocked(path, dst)
}

func (s *JSONStateStore) loadBackendStateLocked(path string, dst any) (bool, error) {
	section, key, err := splitBackendStatePath(path)
	if err != nil {
		return false, err
	}
	var val any
	var ok bool
	if key == "" {
		val, ok = s.state.Sections[section]
	} else {
		children, secExisted, err := s.ensureSectionChildrenLocked(section, false)
		if err != nil {
			return false, err
		}
		if secExisted {
			val, ok = children[key]
		}
	}
	if !ok || isEmptyEntry(val) {
		return false, nil
	}
	if err := decodeEntryInto(path, val, dst); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteBackendState 删除 "<section>" 或 "<section>.<key>"；子对象空了就连顶层 section 一起删。
func (s *JSONStateStore) DeleteBackendState(path string) error {
	if s == nil || s.disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteBackendStateLocked(path)
}

func (s *JSONStateStore) deleteBackendStateLocked(path string) error {
	section, key, err := splitBackendStatePath(path)
	if err != nil {
		return err
	}
	if s.state.Sections == nil {
		return s.syncIfDirtyLocked()
	}
	if key == "" {
		if _, ok := s.state.Sections[section]; !ok {
			return s.syncIfDirtyLocked()
		}
		delete(s.state.Sections, section)
		return s.flushLocked()
	}

	children, secExisted, err := s.ensureSectionChildrenLocked(section, false)
	if err != nil {
		return err
	}
	if !secExisted {
		return s.syncIfDirtyLocked()
	}
	if _, ok := children[key]; !ok {
		return s.syncIfDirtyLocked()
	}
	delete(children, key)
	if len(children) == 0 {
		delete(s.state.Sections, section)
	}
	return s.flushLocked()
}

// flushLocked must be called with mu held, after updating state. It releases
// mu while waiting for the snapshot covering this mutation, then reacquires
// it before returning. Each caller receives its own batch's write result.
// There is no timer or asynchronous acknowledgement: calls still wait for
// file sync, rename and directory sync; only concurrent writes are combined.
func (s *JSONStateStore) flushLocked() error {
	if s == nil || s.disabled || !s.persist {
		return nil
	}
	s.scheduleFlushLocked()
	// Capture under mu: flushBatches cannot drain pending until we Unlock.
	batch := s.pending
	s.mu.Unlock()
	<-batch.done
	s.mu.Lock()
	return batch.err
}

func (s *JSONStateStore) flushBatches() {
	for {
		s.mu.Lock()
		batch := s.pending
		if batch == nil {
			s.flushing = false
			s.inflight = nil
			s.mu.Unlock()
			return
		}
		s.pending = nil
		s.inflight = batch
		s.state.Version = 1
		// Marshal while holding mu so later mutations cannot change this
		// snapshot. Disk I/O uses only the resulting independent byte slice.
		data, err := json.MarshalIndent(s.state, "", "  ")
		s.mu.Unlock()
		if err == nil {
			err = s.writeSnapshot(data)
		}
		s.mu.Lock()
		if err != nil {
			for i := len(batch.rollback) - 1; i >= 0; i-- {
				batch.rollback[i]()
			}
			s.dirty = true
		} else {
			s.dirty = false
		}
		batch.err = err
		close(batch.done)
		if s.inflight == batch {
			s.inflight = nil
		}
		s.mu.Unlock()
	}
}

// writeStateSnapshot replaces the JSON atomically and synchronizes both the
// file and its directory before reporting success.
func writeStateSnapshot(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func upsertRouteRecord(records []RouteRecord, r RouteRecord) []RouteRecord {
	out := make([]RouteRecord, 0, len(records)+1)
	replaced := false
	for _, item := range records {
		if item.Kind == r.Kind && item.ID == r.ID {
			out = append(out, r)
			replaced = true
		} else {
			out = append(out, item)
		}
	}
	if !replaced {
		out = append(out, r)
	}
	return out
}

func deleteRouteRecord(records []RouteRecord, kind, id string) []RouteRecord {
	out := make([]RouteRecord, 0, len(records))
	for _, item := range records {
		if item.Kind == kind && item.ID == id {
			continue
		}
		out = append(out, item)
	}
	return out
}

func upsertCleanupTask(tasks []CleanupTask, task CleanupTask) []CleanupTask {
	out := make([]CleanupTask, 0, len(tasks)+1)
	replaced := false
	for _, item := range tasks {
		if item.ID == task.ID {
			if task.CreatedAt.IsZero() {
				task.CreatedAt = item.CreatedAt
			}
			out = append(out, task)
			replaced = true
			continue
		}
		out = append(out, item)
	}
	if !replaced {
		out = append(out, task)
	}
	return out
}

func deleteCleanupTask(tasks []CleanupTask, id string) []CleanupTask {
	out := make([]CleanupTask, 0, len(tasks))
	for _, task := range tasks {
		if task.ID != id {
			out = append(out, task)
		}
	}
	return out
}

func cloneRouteRecords(values []RouteRecord) []RouteRecord {
	if len(values) == 0 {
		return nil
	}
	out := make([]RouteRecord, len(values))
	copy(out, values)
	return out
}

func (s *JSONStateStore) PathForTest() string {
	if s == nil {
		return ""
	}
	return s.path
}

func (s *JSONStateStore) WriteSnapshotForTest() func([]byte) error {
	if s == nil {
		return nil
	}
	return s.writeSnapshot
}

func (s *JSONStateStore) SetWriteSnapshotForTest(fn func([]byte) error) {
	if s == nil || fn == nil {
		return
	}
	s.writeSnapshot = fn
}

var _ LazyStateStore = (*JSONStateStore)(nil)
