package e2b

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cri-multiplex/pkg/engine/util"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// cniPoolPodConfig 是预热时传给 CNI ADD 的占位 PodSandboxConfig。
// bridge/host-local 等插件只把 K8S_* args 当元数据，不影响网络配置本身；
// 关键点是 Add 与后续 Del 必须使用同一个 ContainerID（这里即 warmID），
// host-local IPAM 才能正确释放地址。
var cniPoolPodConfig = &runtime.PodSandboxConfig{
	Metadata: &runtime.PodSandboxMetadata{
		Name:      "cni-pool",
		Namespace: "cri-multiplex",
		Uid:       "cni-pool",
	},
}

// CNI 预热池：后台协程串行执行完整的 CNI ADD（netns 创建 + veth 配对 + IPAM
// 分配），把成品 util.CNIRecord 放入 ready 队列；RunPodSandbox 命中时直接取用，
// 避开并发创建时 CNI 插件链（host-local IPAM 文件锁、netlink/mount 串行化、
// udev 事件风暴）导致的近线性膨胀（实测 100 并发 p50≈65s、200 并发 p50≈200s）。
//
// 与 orphan reconciler 的关系：池中 netns 从预热开始一直保持 pending 标记，
// 直到被 RunPodSandbox 取用（随其 defer 解除）或在 Close 时释放，因此
// scanOrphanNetNS 不会把池中空闲 netns 当孤儿删除；进程异常退出时这些
// netns 失去 pending 保护，由下次启动的 reconciler 回收。

func (e *Engine) startCNIPool(size int) {
	e.cniPoolReady = make(chan *util.CNIRecord, size)
	e.cniPoolCtx, e.cniPoolCancel = context.WithCancel(context.Background())
	e.cniPoolWG.Add(1)
	go e.cniPoolWarmLoop(size)
	log.Printf("[GrpcE2BEngine] CNI pool started: target size=%d", size)
}

func (e *Engine) cniOpTimeout() time.Duration {
	if e.cniTimeout > 0 {
		return e.cniTimeout
	}
	return util.CNIDelTimeout
}

// cniPoolWarmCooldown 是最后一次创建请求结束后仍暂停预热的滞后窗口。
// 高并发批次中若出现成片失败，handler 会集体返回使 inflight 瞬态归零，
// 而客户端还在重试间隙（sleep）里；没有这个窗口，预热会在两波创建之间
// 恢复并与紧随其后的重试争抢 CNI 插件链，造成更多失败、形成振荡。
const cniPoolWarmCooldown = 10 * time.Second

// trackRunPodStart/trackRunPodEnd 记录一次创建请求（RunPodSandbox /
// AdminCreate）的在途区间，供 CNI 预热抑制判定使用。
func (e *Engine) trackRunPodStart() {
	atomic.AddInt64(&e.inflightRunPod, 1)
}

func (e *Engine) trackRunPodEnd() {
	atomic.StoreInt64(&e.lastRunPodActivity, time.Now().UnixNano())
	atomic.AddInt64(&e.inflightRunPod, -1)
}

// cniPoolWarmSuppressed 判定当前是否应暂停预热：有创建在途，或最后一次
// 创建结束还未超过滞后窗口。
func (e *Engine) cniPoolWarmSuppressed() bool {
	if atomic.LoadInt64(&e.inflightRunPod) > 0 {
		return true
	}
	last := atomic.LoadInt64(&e.lastRunPodActivity)
	return last != 0 && time.Since(time.Unix(0, last)) < cniPoolWarmCooldown
}

func (e *Engine) cniPoolWarmLoop(size int) {
	defer e.cniPoolWG.Done()
	paused := false
	for {
		if e.cniPoolCtx.Err() != nil {
			return
		}
		// 有创建请求在途、或最后一次创建结束还在滞后窗口内时暂停预热：
		// warm 与 direct CNI ADD 共享 CNI 插件链的串行资源，预热会拖慢
		// 真正在创建的沙箱。轮询等待抑制条件解除。
		if e.cniPoolWarmSuppressed() {
			if !paused {
				log.Printf("[GrpcE2BEngine] CNI pool warm paused: RunPodSandbox in flight or within cooldown")
				paused = true
			}
			select {
			case <-e.cniPoolCtx.Done():
				return
			case <-time.After(200 * time.Millisecond):
				continue
			}
		}
		if paused {
			log.Printf("[GrpcE2BEngine] CNI pool warm resumed")
			paused = false
		}
		if len(e.cniPoolReady) >= size {
			select {
			case <-e.cniPoolCtx.Done():
				return
			case <-time.After(500 * time.Millisecond):
				continue
			}
		}
		rec, err := e.warmCNIPoolEntry()
		if err != nil {
			if e.cniPoolCtx.Err() != nil {
				return
			}
			log.Printf("[GrpcE2BEngine] WARNING: CNI pool warm failed: %v", err)
			select {
			case <-e.cniPoolCtx.Done():
				return
			case <-time.After(time.Second):
				continue
			}
		}
		select {
		case e.cniPoolReady <- rec:
			if e.cniPoolCtx.Err() != nil {
				return
			}
			log.Printf("[GrpcE2BEngine] CNI pool warm: netns=%s podIP=%s ready=%d/%d",
				rec.NetNSName, rec.PodIP, len(e.cniPoolReady), size)
		default:
			if e.cniPoolCtx.Err() != nil {
				return
			}
			// 单生产者且前面已校验 len < size，正常不会进入；兜底释放避免泄漏。
			e.unmarkPendingNetNS(rec.NetNSName)
			if err := e.delCNI(rec, cniPoolPodConfig); err != nil {
				log.Printf("[GrpcE2BEngine] WARNING: CNI pool overflow cleanup failed netns=%s: %v", rec.NetNSName, err)
			}
		}
	}
}

// warmCNIPoolEntry 预热一个池化 entry。pending 标记从这里开始持有，
// 直到 entry 被取用或释放时才解除（见 acquireCNIFromPool / stopCNIPool）。
//
// warmID 约定为 "pool" + 8 位 hex（≤12 字符）：shortID 对 ≤12 字符的 ID 原样
// 返回，因此 netns 名 = 前缀 + warmID，warmID 可以从 netns 名完整还原。
// 进程重启后池内容（内存 channel）即失效，启动时的 cleanupStaleCNIPool
// 依靠这个可逆命名对上一轮遗留 entry 做带正确 ContainerID 的 CNI DEL，
// host-local IPAM 才能正确释放地址。
func (e *Engine) warmCNIPoolEntry() (*util.CNIRecord, error) {
	parentCtx := e.cniPoolCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	addCtx, cancel := context.WithTimeout(util.WithRollbackContext(parentCtx), e.cniOpTimeout())
	defer cancel()

	seq := atomic.AddInt64(&e.cniPoolSeq, 1)
	warmID := fmt.Sprintf("pool%08x", uint32(time.Now().UnixNano())^uint32(seq))
	netnsName := e.cniManager.NetNSName(warmID)
	e.markPendingNetNS(netnsName)
	rec, err := e.cniManager.Add(addCtx, warmID, cniPoolPodConfig)
	if err != nil {
		// 常规失败/超时已同步回滚删 netns，须解除 pending 防泄漏；
		// 停机取消会保留磁盘 netns 交给下次启动清理，保持 pending 防止在途 reconcileOrphanNetNS 误删。
		if parentCtx.Err() == nil {
			e.unmarkPendingNetNS(netnsName)
		}
		return nil, err
	}
	return rec, nil
}

// delCNI 执行一次不受请求期限约束的 CNI DEL。没有时限的话，插件卡住会一直占着沙箱的锁。
// 失败或超时后留下的租约由对账补 DEL（见 CleanupManager.reconcileCNILeases）。
func (e *Engine) delCNI(rec *util.CNIRecord, podCfg *runtime.PodSandboxConfig) error {
	ctx, cancel := context.WithTimeout(context.Background(), e.cniOpTimeout())
	defer cancel()
	err := e.cniManager.Del(ctx, rec, podCfg)
	if err != nil && ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		err = fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return err
}

// acquireCNIFromPool 非阻塞地从池中取一个预热好的 entry；池空或未启用返回 nil。
// 取出的 entry 仍带 pending 标记，由调用方（RunPodSandbox）在使用完毕后解除。
func (e *Engine) acquireCNIFromPool() *util.CNIRecord {
	if e.cniPoolReady == nil {
		return nil
	}
	if e.cniPoolCtx != nil && e.cniPoolCtx.Err() != nil {
		return nil
	}
	select {
	case rec := <-e.cniPoolReady:
		return rec
	default:
		return nil
	}
}

func (e *Engine) stopCNIPool() {
	if e.cniPoolCancel == nil {
		return
	}
	e.cniPoolStopOnce.Do(func() {
		e.cniPoolCancel()
		e.cniPoolWG.Wait()
		// 排空池中未被取用的 entry
		for {
			select {
			case rec := <-e.cniPoolReady:
				e.unmarkPendingNetNS(rec.NetNSName)
				if err := e.delCNI(rec, cniPoolPodConfig); err != nil {
					log.Printf("[GrpcE2BEngine] WARNING: CNI pool drain failed netns=%s: %v", rec.NetNSName, err)
					if errors.Is(err, context.DeadlineExceeded) {
						// 插件卡住时不逐个等超时，剩下的保持 pending 保护，留给下次启动的 cleanupStaleCNIPool 清理。
						if remaining := len(e.cniPoolReady); remaining > 0 {
							log.Printf("[GrpcE2BEngine] WARNING: CNI pool drain stopped after timeout, leaving %d entries for next startup cleanup", remaining)
						}
						return
					}
				}
			default:
				return
			}
		}
	})
}

// cleanupStaleCNIPool 在启动时清理上一轮进程遗留的预热池 entry。
// 池内容只在内存中，进程重启后无法复用；无论本轮是否开启池化都要清理
// （上一轮可能开过）。在 cniManager 初始化后、warm 协程与 orphan
// reconciler 启动前同步调用。
//
// 新命名（"pool"+8hex，netns 名 = 前缀+warmID）可还原 warmID，走完整
// CNI DEL（释放 host-local IPAM + 删 veth + 删 netns）；旧命名
// （"pool-<nano>-<seq>" 经 shortID 哈希截断）无法还原 ContainerID，
// 退化为仅删除 netns——与 orphan reconciler 对孤儿 netns 的处理一致，
// 对应 IPAM 记录可能残留。
func (e *Engine) cleanupStaleCNIPool() {
	prefix := e.cniConfig.NetNSPrefix
	if prefix == "" {
		prefix = "e2b-"
	}
	// A sandbox that took an entry from the pool keeps the pool netns name, and it survives a restart of this
	// process; its network must not be torn down here.
	pods, err := e.loadPods()
	if err != nil {
		log.Printf("[GrpcE2BEngine] WARNING: skip stale CNI pool cleanup, load pod state: %v", err)
		return
	}
	inUse := map[string]bool{}
	for _, pod := range pods {
		if pod.CNIRecord != nil {
			inUse[pod.CNIRecord.NetNSName] = true
			inUse[filepath.Base(pod.CNIRecord.NetNSPath)] = true
		}
	}
	entries, err := os.ReadDir(e.cniConfig.NetNSDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[GrpcE2BEngine] WARNING: scan stale CNI pool netns: %v", err)
		}
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		suffix, ok := strings.CutPrefix(name, prefix+"pool")
		if !ok || inUse[name] {
			continue
		}
		if isHex8(suffix) {
			// 新命名：warmID 可还原，完整 CNI DEL
			rec := &util.CNIRecord{
				SandboxID: "pool" + suffix,
				NetNSName: name,
				NetNSPath: filepath.Join(e.cniConfig.NetNSDir, name),
			}
			if err := e.delCNI(rec, cniPoolPodConfig); err != nil {
				log.Printf("[GrpcE2BEngine] WARNING: stale CNI pool entry cleanup failed netns=%s: %v", name, err)
				if errors.Is(err, context.DeadlineExceeded) {
					// 插件卡住时不逐个等超时，进程要先起来；剩下的由对账回收。
					return
				}
				continue
			}
			log.Printf("[GrpcE2BEngine] stale CNI pool entry cleaned: netns=%s", name)
			continue
		}
		// 旧命名：warmID 不可还原，仅删 netns
		if err := util.DeleteNamedNetNS(name); err != nil && !isCleanupNotFound(err) && !os.IsNotExist(err) {
			log.Printf("[GrpcE2BEngine] WARNING: stale CNI pool netns delete failed netns=%s: %v", name, err)
			continue
		}
		log.Printf("[GrpcE2BEngine] stale CNI pool netns removed (legacy naming, IPAM record may leak): netns=%s", name)
	}
}

// isHex8 判断 s 是否为 8 位小写 hex（新命名 warmID 的 suffix）。
func isHex8(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
