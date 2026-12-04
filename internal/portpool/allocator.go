package portpool

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"github.com/tkestack/tke-extend-network-controller/pkg/util"

	"k8s.io/apimachinery/pkg/types"
)

// pendingAllocationTTL 是内存预占在未写入 binding status 前的最长保留时间。
// 超过该时间仍未提交的预占视为孤儿（进程在提交前退出等），对账时可以回收。
const pendingAllocationTTL = 2 * time.Minute

// blockedPort 是因端口冲突被暂时禁止分配的端口（以 CLB 为维度）。
type blockedPort struct {
	LBKey
	ProtocolPort
}

// PortAllocator 管理多个端口池
type PortAllocator struct {
	mu    sync.RWMutex
	pools PortPools // 端口池名称到实例的映射
	ready atomic.Bool
	// blocked 记录刚因冲突让出的端口，短期内禁止再次分配。
	// 否则让出一方在下一轮分配时可能又选中同一端口，与对方反复抢占。
	blocked map[blockedPort]time.Time
}

// NewPortAllocator 创建新的端口分配器
func NewPortAllocator() *PortAllocator {
	return &PortAllocator{
		pools:   make(PortPools),
		blocked: make(map[blockedPort]time.Time),
	}
}

// SetReady 标记分配器是否已经完成启动时的分配表重建。
// 未就绪时绑定对账必须等待，否则会在空表上分配端口，导致与存量绑定冲突。
func (pa *PortAllocator) SetReady(ready bool) {
	pa.ready.Store(ready)
}

func (pa *PortAllocator) IsReady() bool {
	return pa.ready.Load()
}

func (pa *PortAllocator) GetPool(name string) *PortPool {
	pa.mu.RLock()
	defer pa.mu.RUnlock()
	if pool, exists := pa.pools[name]; exists {
		return pool
	}
	return nil
}

// AcquirePool 获取端口池并持有一个操作许可，防止删池在写操作进行期间并发清理监听器。
// 池不存在或已停用时返回 nil, nil；否则调用方必须调用返回的 release 释放许可。
func (pa *PortAllocator) AcquirePool(name string) (*PortPool, func()) {
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()
	if !exists || pool == nil {
		return nil, nil
	}
	if !pool.BeginOperation() {
		return nil, nil
	}
	return pool, pool.EndOperation
}

// RequestScaleUp 请求指定端口池扩容，返回 true 表示本次请求设标记成功
func (pa *PortAllocator) RequestScaleUp(name string) bool {
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()
	if !exists {
		return false
	}
	return pool.RequestScaleUp()
}

// HasScaleUpRequest 检查指定端口池是否有扩容请求（只读，不重置标记）
func (pa *PortAllocator) HasScaleUpRequest(name string) bool {
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()
	if !exists {
		return false
	}
	return pool.HasScaleUpRequest()
}

// ResetScaleUpRequest 重置指定端口池的扩容请求标记
func (pa *PortAllocator) ResetScaleUpRequest(name string) {
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()
	if !exists {
		return
	}
	pool.ResetScaleUpRequest()
}

// MarkScaleUpCompleted 标记指定端口池扩容刚完成，下一次扩容请求会被吸收一轮
func (pa *PortAllocator) MarkScaleUpCompleted(name string) {
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()
	if !exists {
		return
	}
	pool.MarkScaleUpCompleted()
}

func (pa *PortAllocator) AllocatedPorts(name string, lbKey LBKey) uint16 {
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()
	if exists {
		return pool.AllocatedPorts(lbKey)
	}
	return 0
}

// 确保指定端口池的LbIds符合预期
func (pa *PortAllocator) EnsureLbIds(name string, lbKeys []LBKey) error {
	if len(lbKeys) == 0 {
		return nil
	}
	pa.mu.RLock()
	pool, exists := pa.pools[name]
	pa.mu.RUnlock()

	if exists {
		pool.EnsureLbIds(lbKeys)
	} else {
		return fmt.Errorf("port pool %q is not exists", name)
	}
	return nil
}

// EnsurePool 添加新的端口池
func (pa *PortAllocator) EnsurePool(pool *networkingv1alpha1.CLBPortPool) (added bool) {
	pa.mu.Lock()
	defer pa.mu.Unlock()

	p, exists := pa.pools[pool.Name]
	// 同名端口池被删除重建：旧池的分配记录已经无效，直接用新实例替换，
	// 避免新池继承旧池的端口占用或旧池记录被误释放。
	if exists && p.UID != "" && pool.UID != "" && p.UID != pool.UID {
		ppLog.Info("port pool recreated, reset allocator state", "pool", pool.Name, "oldUID", p.UID, "newUID", pool.UID)
		exists = false
	}

	if !exists {
		p = &PortPool{
			Name:        pool.Name,
			UID:         pool.UID,
			LbBlacklist: make(map[LBKey]struct{}),
			cache:       make(map[LBKey]map[ProtocolPort]allocation),
			allocatable: make(map[LBKey]struct{}),
		}
		pa.pools[pool.Name] = p
		added = true
	}

	lbPolicy := constant.LbPolicyRandom
	if pool.Spec.LbPolicy != nil {
		lbPolicy = *pool.Spec.LbPolicy
	}
	if p.LbPolicy != lbPolicy {
		p.LbPolicy = lbPolicy
	}
	if !reflect.DeepEqual(p.lbBlacklist, pool.Spec.LbBlacklist) {
		p.lbBlacklist = pool.Spec.LbBlacklist
		p.LbBlacklist = make(map[LBKey]struct{})
		for _, lbId := range pool.Spec.LbBlacklist {
			lbKey := LBKey{LbId: lbId, Region: pool.GetRegion()}
			if _, exists := p.LbBlacklist[lbKey]; !exists {
				p.LbBlacklist[lbKey] = struct{}{}
			}
		}
	}
	if lcp := pool.Spec.ListenerPrecreate; lcp != nil && lcp.Enabled {
		p.maxPort = &MaxPort{}
		startPort := pool.Spec.StartPort
		tcpNum := util.GetValue(lcp.TCP)
		if tcpNum > 0 {
			p.maxPort.Tcp = startPort + tcpNum - 1
		}
		udpNum := util.GetValue(lcp.UDP)
		if udpNum > 0 {
			p.maxPort.Udp = startPort + udpNum - 1
		}
	}
	return added
}

// RemovePool 移除端口池并等待该池上已取得许可的在途操作结束后返回。
// 等待期间不持有分配器全局锁，避免阻塞其他端口池。
func (pa *PortAllocator) RemovePool(name string) {
	pa.mu.Lock()
	pool, exists := pa.pools[name]
	if exists {
		delete(pa.pools, name)
	}
	pa.mu.Unlock()
	if exists && pool != nil {
		pool.Deactivate()
	}
}

func (pa *PortAllocator) getPortPools(pools []string) (PortPools, error) {
	pp, err := pa.pools.Sub(pools...)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return pp, nil
}

// BlockPort 禁止在指定 LB 上短期再分配该端口，用于冲突让出后的冷却。
func (pa *PortAllocator) BlockPort(lbKey LBKey, port ProtocolPort, ttl time.Duration) {
	pa.mu.Lock()
	defer pa.mu.Unlock()
	if pa.blocked == nil {
		pa.blocked = make(map[blockedPort]time.Time)
	}
	pa.blocked[blockedPort{LBKey: lbKey, ProtocolPort: port.Key()}] = time.Now().Add(ttl)
}

// Allocate 分配一个端口。整个分配过程持有分配器写锁：
// 配额校验、跨池端口占用查询和内存写入必须作为一个整体完成，
// 否则并发分配会同时通过校验，把同一端口分配给多个绑定。
func (pa *PortAllocator) Allocate(ctx context.Context, pools []string, protocol string, useSamePortAcrossPools bool, holder Holder) (PortAllocations, error) {
	pa.mu.Lock()
	defer pa.mu.Unlock()

	portPools, err := pa.getPortPools(pools)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	portTaken := pa.portTakenProbeLocked(time.Now())
	ports, err := portPools.AllocatePort(ctx, protocol, useSamePortAcrossPools, holder, portTaken)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return ports, nil
}

// portTakenProbeLocked 构造分配时的跨池端口占用查询回调。
//
// 按需查询其它池的占用，避免每次分配都复制全量占用表（端口多时开销随记录数
// 线性增长）。回调里跳过当前池，避免重复加锁。
func (pa *PortAllocator) portTakenProbeLocked(now time.Time) portTakenFunc {
	portTaken := func(lbKey LBKey, port ProtocolPort, excludePool string) bool {
		for name, pool := range pa.pools {
			if name == excludePool {
				continue
			}
			if pool.HasPortOnLB(lbKey, port) {
				return true
			}
		}
		key := blockedPort{LBKey: lbKey, ProtocolPort: port.Key()}
		if expiry, exists := pa.blocked[key]; exists {
			if expiry.After(now) {
				return true
			}
			delete(pa.blocked, key)
		}
		return false
	}
	return portTaken
}

// ReleaseBinding 释放一个绑定在 status 中记录的端口，按绑定 UID 校验持有者。
func (pa *PortAllocator) ReleaseBinding(binding *networkingv1alpha1.PortBindingStatus, holder Holder) ReleaseResult {
	return pa.Release(binding.Pool, NewLBKeyFromBinding(binding), NewProtocolPortFromBinding(binding), holder)
}

// Release 释放一个端口，只有记录中的持有者与请求者一致时才删除。
func (pa *PortAllocator) Release(pool string, lbKey LBKey, port ProtocolPort, holder Holder) ReleaseResult {
	if pp := pa.GetPool(pool); pp != nil {
		return pp.ReleasePort(lbKey, port, holder)
	}
	return ReleaseNotFound
}

// HolderOf 返回指定端口当前的持有者。
func (pa *PortAllocator) HolderOf(pool string, lbKey LBKey, port ProtocolPort) (Holder, bool) {
	if pp := pa.GetPool(pool); pp != nil {
		return pp.HolderOf(lbKey, port)
	}
	return Holder{}, false
}

func (pa *PortAllocator) IsLbExists(pool string, lbKey LBKey) bool {
	if pp := pa.GetPool(pool); pp != nil {
		return pp.IsLbExists(lbKey)
	}
	return false
}

func (pa *PortAllocator) RemoveLB(pool string, lbKey LBKey) bool {
	if pp := pa.GetPool(pool); pp != nil {
		return pp.RemoveLB(lbKey)
	}
	return false
}

var Allocator = NewPortAllocator()

// Rebuild 用 CPB/CNB status 中的分配记录重建内存分配表。
//
// binding status 是端口占用的持久化事实源，内存表只是加速索引。重建时：
//   - 同一 (pool, lb, port, protocol) 被多个绑定声明时，按 binding 创建时间、
//     UID 顺序保留一方，其余作为冲突返回，由各自的 reconcile 重新分配；
//   - 仍在有效期内、尚未写入 status 的内存预占会被保留，避免与提交中的分配冲突；
//   - 在 snapshotStart（开始采集快照时刻）之后才 Commit 的记录同样会被保留，
//     避免快照采集与 Rebuild 加锁之间的并发提交被旧快照抹掉。
//
// 返回的冲突用于打 Event 和日志，调用方不需要再单独判断重复。
func (pa *PortAllocator) Rebuild(records []AllocationRecord, snapshotStart, now time.Time) []Conflict {
	pa.mu.Lock()
	defer pa.mu.Unlock()

	// 按 (CLB, 端口) 分组：端口占用以 CLB 为维度，不同端口池申请同一端口
	// 同样是冲突，不能因为池名不同就各自保留。
	type recordKey struct {
		lb   LBKey
		port ProtocolPort
	}
	grouped := make(map[recordKey][]AllocationRecord, len(records))
	for _, record := range records {
		pp, ok := pa.pools[record.Pool]
		if !ok || pp == nil {
			ppLog.V(1).Info("skip allocation record for unknown pool", "pool", record.Pool, "holder", record.Holder.String())
			continue
		}
		if record.Holder.IsEmpty() {
			// 没有持有者身份的记录无法做所有权校验，不能作为占用依据；
			// 否则每次释放都会因为身份不匹配而失败。
			ppLog.Info("skip allocation record without holder uid", "pool", record.Pool, "port", record.ProtocolPort.Port)
			continue
		}
		key := recordKey{lb: record.LBKey, port: record.ProtocolPort.Key()}
		grouped[key] = append(grouped[key], record)
	}

	// 先按现有 cache 的 LB 建骨架，保留未过期的预占。
	newCaches := make(map[string]map[LBKey]map[ProtocolPort]allocation, len(pa.pools))
	for name, pp := range pa.pools {
		pp.mu.Lock()
		cache := make(map[LBKey]map[ProtocolPort]allocation, len(pp.cache))
		for lbKey := range pp.cache {
			cache[lbKey] = make(map[ProtocolPort]allocation)
		}
		for lbKey, allocated := range pp.cache {
			for port, record := range allocated {
				keepPending := record.pending && now.Sub(record.createdAt) <= pendingAllocationTTL
				keepRecentCommit := !record.pending && !snapshotStart.IsZero() && !record.committedAt.IsZero() && !record.committedAt.Before(snapshotStart)
				if !keepPending && !keepRecentCommit {
					continue
				}
				if cache[lbKey] == nil {
					cache[lbKey] = make(map[ProtocolPort]allocation)
				}
				cache[lbKey][port] = record
			}
		}
		pp.mu.Unlock()
		newCaches[name] = cache
	}

	conflicts := []Conflict{}
	for key, recs := range grouped {
		slices.SortFunc(recs, func(a, b AllocationRecord) int {
			if a.CreatedAt != b.CreatedAt {
				if a.CreatedAt < b.CreatedAt {
					return -1
				}
				return 1
			}
			return strings.Compare(string(a.Holder.UID), string(b.Holder.UID))
		})
		winner := recs[0]
		losers := []Holder{}
		seen := map[types.UID]struct{}{winner.Holder.UID: {}}
		for _, record := range recs[1:] {
			if _, ok := seen[record.Holder.UID]; ok {
				continue
			}
			seen[record.Holder.UID] = struct{}{}
			losers = append(losers, record.Holder)
		}

		cache := newCaches[winner.Pool]
		if cache == nil {
			continue
		}
		if cache[key.lb] == nil {
			cache[key.lb] = make(map[ProtocolPort]allocation)
		}
		cache[key.lb][key.port] = allocation{
			holder:    winner.Holder,
			poolUID:   pa.pools[winner.Pool].UID,
			pending:   false,
			createdAt: time.Unix(0, winner.CreatedAt),
		}

		if len(losers) > 0 {
			conflicts = append(conflicts, Conflict{
				Pool:         winner.Pool,
				LBKey:        key.lb,
				ProtocolPort: key.port,
				Winner:       winner.Holder,
				Losers:       losers,
			})
		}
	}

	for name, cache := range newCaches {
		pool := pa.pools[name]
		pool.mu.Lock()
		pool.cache = cache
		pool.mu.Unlock()
	}
	// 回收已过期的端口冷却记录，避免无限增长
	for key, expiry := range pa.blocked {
		if !expiry.After(now) {
			delete(pa.blocked, key)
		}
	}
	return conflicts
}
