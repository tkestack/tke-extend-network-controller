package portpool

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	"github.com/pkg/errors"
	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"github.com/tkestack/tke-extend-network-controller/pkg/util"
)

// PortAllocator 管理多个端口池
type PortAllocator struct {
	mu    sync.RWMutex
	pools PortPools // 端口池名称到实例的映射
}

// NewPortAllocator 创建新的端口分配器
func NewPortAllocator() *PortAllocator {
	return &PortAllocator{
		pools: make(PortPools),
	}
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
	pa.mu.Lock()
	pool, exists := pa.pools[name]
	pa.mu.Unlock()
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
	pa.mu.Lock()
	pool, exists := pa.pools[name]
	pa.mu.Unlock()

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

	if !exists {
		p = &PortPool{
			Name:        pool.Name,
			LbBlacklist: make(map[LBKey]struct{}),
			cache:       make(map[LBKey]map[ProtocolPort]struct{}),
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
	return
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
	pa.mu.RLock()
	defer pa.mu.RUnlock()
	pp, err := pa.pools.Sub(pools...)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return pp, nil
}

// Allocate 分配一个端口
func (pa *PortAllocator) Allocate(ctx context.Context, pools []string, protocol string, useSamePortAcrossPools bool) (PortAllocations, error) {
	portPools, err := pa.getPortPools(pools)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if ports, err := portPools.AllocatePort(ctx, protocol, useSamePortAcrossPools); err != nil {
		return nil, errors.WithStack(err)
	} else {
		return ports, nil
	}
}

func (pa *PortAllocator) ReleaseBinding(binding *networkingv1alpha1.PortBindingStatus) bool {
	return pa.Release(binding.Pool, NewLBKeyFromBinding(binding), NewProtocolPortFromBinding(binding))
}

// Release 释放一个端口
func (pa *PortAllocator) Release(pool string, lbKey LBKey, port ProtocolPort) bool {
	if pp := pa.GetPool(pool); pp != nil {
		return pp.ReleasePort(lbKey, port)
	}
	return false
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

func (pa *PortAllocator) MarkAllocated(poolName string, lbKey LBKey, port uint16, endPort *uint16, protocol string) {
	pa.mu.Lock()
	defer pa.mu.Unlock()

	pool, ok := pa.pools[poolName]
	if !ok {
		return
	}
	finalEndPort := uint16(0)
	if endPort != nil {
		finalEndPort = *endPort
	}
	if lb := pool.cache[lbKey]; lb != nil {
		lb[ProtocolPort{Port: port, EndPort: finalEndPort, Protocol: protocol}] = struct{}{}
	}
}
