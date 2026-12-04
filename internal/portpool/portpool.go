package portpool

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

var ppLog = ctrl.Log.WithName("portpool")

type LBPort struct {
	ProtocolPort
	LbId string // 负载均衡实例 ID
}

// Port 唯一标识一个分配的端口
type ProtocolPort struct {
	Port     uint16 // 端口号
	EndPort  uint16 // 结束端口号
	Protocol string // 协议 TCP/UDP/QUIC/TCP_SSL
}

func (p ProtocolPort) Key() ProtocolPort {
	l4Protocol := p.Protocol
	switch p.Protocol {
	case "TCP_SSL":
		l4Protocol = "TCP"
	case "QUIC":
		l4Protocol = "UDP"
	}
	return ProtocolPort{
		Port:     p.Port,
		EndPort:  p.EndPort,
		Protocol: l4Protocol,
	}
}

func NewProtocolPortFromBinding(status *networkingv1alpha1.PortBindingStatus) ProtocolPort {
	port := ProtocolPort{
		Port:     status.LoadbalancerPort,
		Protocol: status.Protocol,
	}
	if status.LoadbalancerEndPort != nil {
		port.EndPort = *status.LoadbalancerEndPort
	}
	return port
}

type PortAllocation struct {
	ProtocolPort
	*PortPool
	LBKey
	Holder Holder
}

func (pa PortAllocation) Release() ReleaseResult {
	return pa.ReleasePort(pa.LBKey, pa.ProtocolPort, pa.Holder)
}

// Commit 标记本次分配已成功写入 binding status，可以被对账重建确认。
func (pa PortAllocation) Commit() bool {
	return pa.PortPool.Commit(pa.LBKey, pa.ProtocolPort, pa.Holder)
}

type PortAllocations []PortAllocation

func (pas PortAllocations) Pools() []string {
	if len(pas) == 0 {
		return []string{}
	}
	pools := make(map[string]struct{})
	for _, pa := range pas {
		pools[pa.PortPool.Name] = struct{}{}
	}
	ret := []string{}
	for pool := range pools {
		ret = append(ret, pool)
	}
	return ret
}

func (pas PortAllocations) String() string {
	ret := []string{}
	for _, pa := range pas {
		ret = append(ret, fmt.Sprintf("%s:%d/%s", pa.LBKey.LbId, pa.Port, pa.Protocol))
	}
	return fmt.Sprint(ret)
}

func (pas PortAllocations) Release() {
	for _, pa := range pas {
		pa.Release()
	}
}

// Commit 将本次分配标记为已落盘；未提交的分配在内存中被视为预占，
// 周期对账时只要仍在其有效期内就会保留。
func (pas PortAllocations) Commit() {
	for _, pa := range pas {
		pa.Commit()
	}
}

type CreateLbResult int

const (
	CreateLbResultError CreateLbResult = iota
	CreateLbResultSuccess
	CreateLbResultForbidden
)

type CLBPortPool interface {
	GetName() string
	GetRegion() string
	GetStartPort() uint16
	GetEndPort() uint16
	GetListenerQuota() uint16
	GetSegmentLength() uint16
	TryCreateLB(ctx context.Context) (CreateLbResult, error)
}

type LBKey struct {
	LbId   string
	Region string
}

// portTakenFunc 判断其它端口池是否已占用该 LB 上的指定端口。
type portTakenFunc func(lbKey LBKey, port ProtocolPort, excludePool string) bool

type MaxPort struct {
	Tcp uint16
	Udp uint16
}

func NewLBKey(lbId, region string) LBKey {
	return LBKey{
		LbId:   lbId,
		Region: region,
	}
}

func NewLBKeyFromBinding(binding *networkingv1alpha1.PortBindingStatus) LBKey {
	return NewLBKey(binding.LoadbalancerId, binding.Region)
}

// allocation 是内存分配表中的一条记录。
//
// pending 表示端口已在内存中预占，但对应 binding status 尚未写成功。
// 周期对账用 binding status 重建分配表时必须保留未过期的预占记录，
// 否则正在提交中的端口会被当作空闲而重复分配。
type allocation struct {
	holder      Holder
	poolUID     types.UID
	pending     bool
	createdAt   time.Time
	committedAt time.Time
}

// PortPool 管理单个端口池的状态
type PortPool struct {
	Name                 string
	UID                  types.UID
	LbPolicy             string
	LbBlacklist          map[LBKey]struct{}
	lbBlacklist          []string
	maxPort              *MaxPort
	scaleUpRequested     atomic.Bool // 是否有扩容请求
	scaleUpJustCompleted atomic.Bool // 是否刚完成扩容（用于吸收一轮分配失败）
	mu                   sync.Mutex
	// cache 保存所有已分配端口，即使 LB 暂时不可分配也不删除记录。
	// 删除记录会让端口重新变为空闲，是重复分配的直接来源。
	cache map[LBKey]map[ProtocolPort]allocation
	// allocatable 是当前可用于新分配的 LB 集合，与 cache 分开维护：
	// LB 被临时移出（黑名单、池 spec 变更）只影响新分配，不影响已有占用。
	allocatable map[LBKey]struct{}
	lbList      []LBKey
	opMu        sync.RWMutex // 保护池停用与在途绑定写操作的排空，与保护端口缓存的 mu 分离
	deactivated bool         // 池已停用（删除中/已移出分配器），拒绝新的绑定写操作
}

// BeginOperation 申请该池的操作许可（持读锁）。若池为 nil 或已停用返回 false。
// 返回 true 时调用方必须在所有出口调用 EndOperation 释放许可。
func (pp *PortPool) BeginOperation() bool {
	if pp == nil {
		return false
	}
	pp.opMu.RLock()
	if pp.deactivated {
		pp.opMu.RUnlock()
		return false
	}
	return true
}

// EndOperation 释放 BeginOperation 获取的操作许可。
func (pp *PortPool) EndOperation() {
	if pp == nil {
		return
	}
	pp.opMu.RUnlock()
}

// Deactivate 停用端口池并等待所有已取得许可的在途操作结束。
func (pp *PortPool) Deactivate() {
	if pp == nil {
		return
	}
	pp.opMu.Lock()
	pp.deactivated = true
	pp.opMu.Unlock()
}

func (pp *PortPool) IsPrecreateListenerEnabled() bool {
	// 池被删除后分配器不再持有实例，调用方应先停止正常对账；这里再做一道兜底，
	// 避免任何遗漏路径因解引用 nil 池指针导致控制器 panic。
	if pp == nil {
		return false
	}
	return pp.maxPort != nil
}

// IsProtocolPrecreated 判断指定协议是否预创建了监听器。
// 预创建模式下，绑定只能复用预创建的监听器，不能再动态创建。
// TCPUDP 协议同时需要 TCP 和 UDP 监听器，两者都预创建了才算预创建。
func (pp *PortPool) IsProtocolPrecreated(protocol string) bool {
	if pp.maxPort == nil {
		return true // 未启用预创建，不限制
	}
	switch protocol {
	case constant.ProtocolTCP:
		return pp.maxPort.Tcp > 0
	case constant.ProtocolUDP:
		return pp.maxPort.Udp > 0
	case constant.ProtocolTCPUDP:
		return pp.maxPort.Tcp > 0 && pp.maxPort.Udp > 0
	default: // TCP_SSL / QUIC 等预创建不支持的协议
		return false
	}
}

func (pp *PortPool) getCache() iter.Seq2[LBKey, map[ProtocolPort]allocation] {
	return func(yield func(LBKey, map[ProtocolPort]allocation) bool) {
		switch pp.LbPolicy {
		case constant.LbPolicyInOrder, constant.LbPolicyUniform: // 有序分配 或 均匀分配
			if pp.LbPolicy == constant.LbPolicyUniform { // 如果是均匀分配，则需要按已分配数量排序，找分配数量最小的 lb 分配
				slices.SortFunc(pp.lbList, func(a, b LBKey) int {
					return len(pp.cache[a]) - len(pp.cache[b])
				})
			}
			for _, lbKey := range pp.lbList {
				if _, exists := pp.LbBlacklist[lbKey]; exists { // 若 lb 在黑名单中，则跳过
					continue
				}
				if !yield(lbKey, pp.cache[lbKey]) { // 若 yield 返回 false 则中断
					return
				}
			}
		default: // 默认用 Random，按 map 的 key 顺序遍历（golang map 的 key 是无序的，每次遍历顺序随机）
			for lbKey := range pp.allocatable {
				if _, exists := pp.LbBlacklist[lbKey]; exists { // 若 lb 在黑名单中，则跳过
					continue
				}
				if !yield(lbKey, pp.cache[lbKey]) { // 若 yield 返回 false 则中断
					return
				}
			}
		}
	}
}

// IsLbExists 判断 LB 当前是否可用于新分配（不影响已有分配记录的保留）。
func (pp *PortPool) IsLbExists(key LBKey) bool {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	_, exists := pp.allocatable[key]
	return exists
}

// AllocatePortFromRange 从池的端口范围内分配一个端口段。
// quota 按本池在该 LB 上的监听器数量校验。
func (pp *PortPool) AllocatePortFromRange(ctx context.Context, startPort, endPort, quota, segmentLength uint16, protocol string, holder Holder, portTaken portTakenFunc) ([]PortAllocation, bool) {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	if len(pp.allocatable) == 0 {
		return nil, true
	}
	portNum := 1
	if protocol == constant.ProtocolTCPUDP {
		portNum = 2
	}
	quotaExceeded := true
	for lb, allocated := range pp.getCache() {
		if uint16(len(allocated)+portNum) > quota { // 监听器数量已满，换下个 lb
			continue
		}
		quotaExceeded = false
		for port := startPort; port <= endPort; port += segmentLength { // 遍历该端口池的所有端口号
			endPort := uint16(0)
			if segmentLength > 1 {
				endPort = port + segmentLength - 1
			}
			if result := pp.tryAllocateFromLb(lb, allocated, port, endPort, protocol, holder, portTaken); len(result) > 0 {
				return result, false
			}
		}
	}
	return nil, quotaExceeded
}

// RequestScaleUp 请求扩容，使用 CAS 保证并发安全，只有第一个请求成功。
// 返回 true 表示本次请求设标记成功（应通知 CLBPortPool reconcile），false 表示已有其他请求在先或刚完成扩容。
func (pp *PortPool) RequestScaleUp() bool {
	// 如果刚完成扩容，用 CAS 清除标记并跳过本次请求（给新 CLB 一次机会被使用）
	if pp.scaleUpJustCompleted.CompareAndSwap(true, false) {
		return false
	}
	return pp.scaleUpRequested.CompareAndSwap(false, true)
}

// HasScaleUpRequest 检查是否有扩容请求（只读，不重置标记）。
// 如果刚完成扩容，返回 false 并清除标记，避免刚创建 CLB 后立即再次触发扩容。
func (pp *PortPool) HasScaleUpRequest() bool {
	if pp.scaleUpJustCompleted.CompareAndSwap(true, false) {
		pp.scaleUpRequested.Store(false) // 同时清除扩容请求标记
		return false
	}
	return pp.scaleUpRequested.Load()
}

// ResetScaleUpRequest 重置扩容请求标记
func (pp *PortPool) ResetScaleUpRequest() {
	pp.scaleUpRequested.Store(false)
}

// MarkScaleUpCompleted 标记扩容刚完成，下一次 RequestScaleUp/HasScaleUpRequest 会返回 false（只吸收一轮）
func (pp *PortPool) MarkScaleUpCompleted() {
	pp.scaleUpJustCompleted.Store(true)
}

// 尝试从 lb 中分配端口
func (pp *PortPool) tryAllocateFromLb(lbKey LBKey, allocated map[ProtocolPort]allocation, port, endPort uint16, protocol string, holder Holder, portTaken portTakenFunc) []PortAllocation {
	if allocated == nil { // LB 尚未登记到缓存，不能分配，也不能写 nil map
		return nil
	}
	ports := portsToAllocate(port, endPort, protocol)
	// 确保所有待分配的端口都未被分配，也如果是预创建监听器，确保待分配的端口都在预创建端口范围内
	for _, port := range ports {
		if _, exists := allocated[port.Key()]; exists { // 本池记录中已被占用
			return nil
		}
		// 同一 CLB 上的端口空间由所有端口池共享，池名不同也要视为占用；
		// 否则共用 CLB 的两个池会各自把同一端口分配给不同 Pod。
		if portTaken != nil && portTaken(lbKey, port, pp.Name) {
			return nil
		}
		if pp.maxPort != nil { // 启用了监听器预创建，确保待分配的端口都在预创建端口范围内，否则标记无法分配
			switch port.Protocol {
			case "TCP":
				if pp.maxPort.Tcp > 0 && port.Port > pp.maxPort.Tcp {
					return nil
				}
			case "UDP":
				if pp.maxPort.Udp > 0 && port.Port > pp.maxPort.Udp {
					return nil
				}
			default: // 不可能出现的协议
				panic(fmt.Sprintf("unknown protocol: %s", port.Protocol))
			}
		}
	}
	result := []PortAllocation{}
	record := allocation{holder: holder, poolUID: pp.UID, pending: true, createdAt: time.Now()}
	for _, port := range ports {
		allocated[port.Key()] = record
		pa := PortAllocation{
			PortPool:     pp,
			ProtocolPort: port,
			LBKey:        lbKey,
			Holder:       holder,
		}
		result = append(result, pa)
	}
	return result
}

// 分配指定端口
func (pp *PortPool) AllocatePort(ctx context.Context, quota int64, port, endPort uint16, protocol string, holder Holder, portTaken portTakenFunc) ([]PortAllocation, bool) {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	if len(pp.allocatable) == 0 {
		return nil, true
	}
	quotaExceeded := true
	portNum := 1
	if protocol == constant.ProtocolTCPUDP {
		portNum = 2
	}
	for lbKey, allocated := range pp.getCache() {
		if int64(len(allocated)+portNum) > quota { // 监听器数量已满，换下个 lb
			continue
		}
		quotaExceeded = false
		if result := pp.tryAllocateFromLb(lbKey, allocated, port, endPort, protocol, holder, portTaken); len(result) > 0 {
			return result, false
		}
	}
	// 所有 lb 都无法分配此端口，返回空结果
	return nil, quotaExceeded
}

// RemoveLB 将 LB 从可分配集合中移除，但保留其上的分配记录。
// 已有绑定仍持有这些端口，删掉记录会让端口被重复分配。
func (pp *PortPool) RemoveLB(lbKey LBKey) bool {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	if _, exists := pp.allocatable[lbKey]; !exists {
		return false
	}
	delete(pp.allocatable, lbKey)
	pp.lbList = slices.DeleteFunc(pp.lbList, func(lb LBKey) bool {
		return lb == lbKey
	})
	return true
}

// ReleasePort 释放已分配的端口，只有持有者匹配时才真正删除记录。
// 持有者不匹配说明这次释放来自过期对象（例如被重建的同名 Pod 的旧 cleanup）
// 或已经失效的回滚，此时必须保留原占用，否则该端口会被二次分配。
func (pp *PortPool) ReleasePort(lbKey LBKey, port ProtocolPort, holder Holder) ReleaseResult {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	cache, exists := pp.cache[lbKey]
	if !exists {
		return ReleaseNotFound
	}
	key := port.Key()
	record, exists := cache[key]
	if !exists {
		return ReleaseNotFound
	}
	if !record.holder.SameOwner(holder) {
		ppLog.Info("refuse to release port owned by another holder",
			"pool", pp.Name, "lb", lbKey.LbId, "port", key.Port, "protocol", key.Protocol,
			"owner", record.holder.String(), "requester", holder.String())
		return ReleaseNotOwner
	}
	delete(cache, key)
	return ReleaseOK
}

// Commit 确认某次分配已经写入 binding status。返回 false 表示记录已不存在或已被
// 其它持有者替换（例如对账发现冲突），调用方应视为本次分配失败并重新分配。
func (pp *PortPool) Commit(lbKey LBKey, port ProtocolPort, holder Holder) bool {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	cache, exists := pp.cache[lbKey]
	if !exists {
		return false
	}
	key := port.Key()
	record, exists := cache[key]
	if !exists || !record.holder.SameOwner(holder) {
		return false
	}
	record.pending = false
	record.committedAt = time.Now()
	cache[key] = record
	return true
}

// HolderOf 返回指定端口当前的持有者。
func (pp *PortPool) HolderOf(lbKey LBKey, port ProtocolPort) (Holder, bool) {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	cache, exists := pp.cache[lbKey]
	if !exists {
		return Holder{}, false
	}
	record, exists := cache[port.Key()]
	if !exists {
		return Holder{}, false
	}
	return record.holder, true
}

func (pp *PortPool) AllocatedPorts(lbKey LBKey) uint16 {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	if allocated, exists := pp.cache[lbKey]; exists {
		return uint16(len(allocated))
	}
	return 0
}

// HasPortOnLB 判断该池是否已占用指定 LB 上的某个端口。
func (pp *PortPool) HasPortOnLB(lbKey LBKey, port ProtocolPort) bool {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	if allocated, exists := pp.cache[lbKey]; exists {
		_, ok := allocated[port.Key()]
		return ok
	}
	return false
}

// EnsureLbIds 确保可分配的 LB 集合与期望一致。
// 不在期望列表中的 LB 只是停止新分配，其上的分配记录必须保留：
// LB 可能因为状态短暂异常、黑名单或 spec 调整被临时移出，再次加入时
// 如果建空表会遗忘历史占用，随后同一端口被分配给另一个绑定。
func (pp *PortPool) EnsureLbIds(lbKeys []LBKey) {
	pp.mu.Lock()
	defer pp.mu.Unlock()

	if pp.cache == nil {
		pp.cache = make(map[LBKey]map[ProtocolPort]allocation)
	}
	allocatable := make(map[LBKey]struct{}, len(lbKeys))
	for _, lbKey := range lbKeys {
		allocatable[lbKey] = struct{}{}
		if _, exists := pp.cache[lbKey]; !exists {
			ppLog.Info("add lb", "lb", lbKey, "pool", pp.Name)
			pp.cache[lbKey] = make(map[ProtocolPort]allocation)
		}
	}
	for lbKey := range pp.cache {
		if _, exists := allocatable[lbKey]; exists {
			continue
		}
		if len(pp.cache[lbKey]) > 0 {
			ppLog.Info("lb is no longer allocatable, keep existing allocations",
				"lb", lbKey, "pool", pp.Name, "allocated", len(pp.cache[lbKey]))
		}
	}
	pp.allocatable = allocatable
	pp.lbList = lbKeys
}
