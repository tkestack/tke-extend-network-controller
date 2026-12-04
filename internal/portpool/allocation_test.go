package portpool

import (
	"context"
	"testing"
	"time"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const testRegion = "ap-qingdao"

func newTestPool(name string, uid types.UID, lbIds ...string) *PortPool {
	pp := &PortPool{
		Name:        name,
		UID:         uid,
		LbBlacklist: make(map[LBKey]struct{}),
		cache:       make(map[LBKey]map[ProtocolPort]allocation),
		allocatable: make(map[LBKey]struct{}),
	}
	lbKeys := make([]LBKey, 0, len(lbIds))
	for _, lbId := range lbIds {
		lbKeys = append(lbKeys, NewLBKey(lbId, testRegion))
	}
	pp.EnsureLbIds(lbKeys)
	return pp
}

func mustAllocate(t *testing.T, pp *PortPool, end uint16, holder Holder) PortAllocation {
	t.Helper()
	allocs, quotaExceeded := pp.AllocatePortFromRange(context.Background(), 10000, end, 50, 1, "TCP", holder, nil)
	if quotaExceeded {
		t.Fatalf("unexpected quota exceeded when allocating on pool %s", pp.Name)
	}
	if len(allocs) != 1 {
		t.Fatalf("expect 1 allocation, got %d", len(allocs))
	}
	return allocs[0]
}

// 过期 cleanup 释放别人的端口时必须被拒绝，占用记录保留。
func TestReleasePortRejectsNonOwner(t *testing.T) {
	pp := newTestPool("pool-a", "pool-uid-a", "lb-1")
	owner := Holder{UID: "cpb-owner", Kind: "CLBPodBinding", Name: "owner"}
	stale := Holder{UID: "cpb-stale", Kind: "CLBPodBinding", Name: "stale"}

	alloc := mustAllocate(t, pp, 10010, owner)

	if got := pp.ReleasePort(alloc.LBKey, alloc.ProtocolPort, stale); got != ReleaseNotOwner {
		t.Fatalf("expect ReleaseNotOwner, got %v", got)
	}
	holder, ok := pp.HolderOf(alloc.LBKey, alloc.ProtocolPort)
	if !ok || holder.UID != owner.UID {
		t.Fatalf("port record should be kept for owner, got %v (held=%v)", holder, ok)
	}

	if got := pp.ReleasePort(alloc.LBKey, alloc.ProtocolPort, owner); got != ReleaseOK {
		t.Fatalf("expect ReleaseOK, got %v", got)
	}
	if _, ok := pp.HolderOf(alloc.LBKey, alloc.ProtocolPort); ok {
		t.Fatal("port record should be removed after owner released it")
	}
}

// 同一 UID 重新分配后再释放也是幂等的：重复释放不会报错。
func TestReleasePortIdempotent(t *testing.T) {
	pp := newTestPool("pool-a", "pool-uid-a", "lb-1")
	owner := Holder{UID: "cpb-owner"}
	alloc := mustAllocate(t, pp, 10010, owner)

	if got := pp.ReleasePort(alloc.LBKey, alloc.ProtocolPort, owner); got != ReleaseOK {
		t.Fatalf("first release should succeed, got %v", got)
	}
	if got := pp.ReleasePort(alloc.LBKey, alloc.ProtocolPort, owner); got != ReleaseNotFound {
		t.Fatalf("second release should be not found, got %v", got)
	}
}

// LB 被临时移出可分配集合后重新加入，历史占用不能丢，否则端口会被重复分配。
func TestEnsureLbIdsKeepsAllocationWhenLbReAdded(t *testing.T) {
	pp := newTestPool("pool-a", "pool-uid-a", "lb-1")
	owner := Holder{UID: "cpb-owner"}
	alloc := mustAllocate(t, pp, 10002, owner)

	// LB 暂时不可分配
	pp.EnsureLbIds(nil)
	if got := pp.AllocatedPorts(alloc.LBKey); got != 1 {
		t.Fatalf("allocation should be kept after lb removed, got %d", got)
	}
	if pp.IsLbExists(alloc.LBKey) {
		t.Fatal("lb should not be allocatable after removal")
	}

	// LB 重新加入，原端口仍然被占用
	pp.EnsureLbIds([]LBKey{alloc.LBKey})
	if !pp.IsLbExists(alloc.LBKey) {
		t.Fatal("lb should be allocatable after re-added")
	}
	next := mustAllocate(t, pp, 10002, owner)
	if next.Port == alloc.Port {
		t.Fatalf("port %d should not be reallocated", next.Port)
	}
	if next.Port != 10001 {
		t.Fatalf("expect next port 10001, got %d", next.Port)
	}
}

// 未提交的预占在对账重建时要保留，避免与提交中的分配撞端口。
func TestRebuildKeepsPendingAllocation(t *testing.T) {
	pa := NewPortAllocator()
	pool := &networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", UID: "pool-uid-a"}}
	pa.EnsurePool(pool)
	lbKey := NewLBKey("lb-1", testRegion)
	if err := pa.EnsureLbIds(pool.Name, []LBKey{lbKey}); err != nil {
		t.Fatalf("EnsureLbIds: %v", err)
	}

	holder := Holder{UID: "cpb-pending", Kind: "CLBPodBinding", Name: "pending"}
	now := time.Now()
	pp := pa.GetPool(pool.Name)
	pp.mu.Lock()
	pp.cache[lbKey][ProtocolPort{Port: 10000, Protocol: "TCP"}] = allocation{
		holder: holder, poolUID: pool.UID, pending: true, createdAt: now,
	}
	pp.mu.Unlock()

	pa.Rebuild(nil, now, now)
	if got, ok := pa.HolderOf(pool.Name, lbKey, ProtocolPort{Port: 10000, Protocol: "TCP"}); !ok || got.UID != holder.UID {
		t.Fatal("pending allocation should survive rebuild")
	}

	// 超过有效期仍未提交的预占会被回收
	expired := now.Add(pendingAllocationTTL + time.Second)
	pa.Rebuild(nil, expired, expired)
	if _, ok := pa.HolderOf(pool.Name, lbKey, ProtocolPort{Port: 10000, Protocol: "TCP"}); ok {
		t.Fatal("expired pending allocation should be dropped")
	}
}

// 同一端口被两个绑定声明时，保留创建时间更早的一方，另一方作为冲突返回。
func TestRebuildResolvesDuplicateHolders(t *testing.T) {
	pa := NewPortAllocator()
	pool := &networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", UID: "pool-uid-a"}}
	pa.EnsurePool(pool)
	lbKey := NewLBKey("lb-1", testRegion)
	if err := pa.EnsureLbIds(pool.Name, []LBKey{lbKey}); err != nil {
		t.Fatalf("EnsureLbIds: %v", err)
	}

	older := Holder{UID: "cpb-old", Kind: "CLBPodBinding", Name: "old"}
	newer := Holder{UID: "cpb-new", Kind: "CLBPodBinding", Name: "new"}
	conflictPort := ProtocolPort{Port: 10000, Protocol: "TCP"}
	otherPort := ProtocolPort{Port: 10001, Protocol: "TCP"}
	records := []AllocationRecord{
		{Pool: pool.Name, LBKey: lbKey, ProtocolPort: conflictPort, Holder: newer, CreatedAt: 200},
		{Pool: pool.Name, LBKey: lbKey, ProtocolPort: conflictPort, Holder: older, CreatedAt: 100},
		{Pool: pool.Name, LBKey: lbKey, ProtocolPort: otherPort, Holder: newer, CreatedAt: 200},
	}

	now := time.Now()
	conflicts := pa.Rebuild(records, now, now)
	if len(conflicts) != 1 {
		t.Fatalf("expect 1 conflict, got %d: %v", len(conflicts), conflicts)
	}
	if conflicts[0].Winner.UID != older.UID {
		t.Fatalf("earliest binding should win, got %s", conflicts[0].Winner.UID)
	}

	if got, ok := pa.HolderOf(pool.Name, lbKey, conflictPort); !ok || got.UID != older.UID {
		t.Fatalf("conflict port should be held by older binding, got %v (held=%v)", got, ok)
	}
	// 落败方不再是持有者，它的释放请求被拒绝；这正是它需要重新分配的信号
	if got := pa.Release(pool.Name, lbKey, conflictPort, newer); got != ReleaseNotOwner {
		t.Fatalf("loser release should be rejected, got %v", got)
	}
	if got, ok := pa.HolderOf(pool.Name, lbKey, otherPort); !ok || got.UID != newer.UID {
		t.Fatal("non-conflicting port should still belong to the newer binding")
	}
	// 无冲突的端口正常释放
	if got := pa.Release(pool.Name, lbKey, otherPort, newer); got != ReleaseOK {
		t.Fatalf("owner release should succeed, got %v", got)
	}
}

// 两个端口池共用同一 CLB 时，同一端口被两个绑定声明同样视为冲突：
// 池只是逻辑分组，物理端口空间由 CLB 共享。
func TestRebuildDetectsConflictAcrossPools(t *testing.T) {
	pa := NewPortAllocator()
	lbKey := NewLBKey("lb-shared", testRegion)
	for _, name := range []string{"pool-a", "pool-b"} {
		pool := &networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}}
		pa.EnsurePool(pool)
		if err := pa.EnsureLbIds(name, []LBKey{lbKey}); err != nil {
			t.Fatalf("EnsureLbIds: %v", err)
		}
	}

	older := Holder{UID: "cpb-old", Kind: "CLBPodBinding", Name: "old"}
	newer := Holder{UID: "cpb-new", Kind: "CLBPodBinding", Name: "new"}
	port := ProtocolPort{Port: 10000, Protocol: "TCP"}
	records := []AllocationRecord{
		{Pool: "pool-b", LBKey: lbKey, ProtocolPort: port, Holder: newer, CreatedAt: 200},
		{Pool: "pool-a", LBKey: lbKey, ProtocolPort: port, Holder: older, CreatedAt: 100},
	}
	now := time.Now()
	conflicts := pa.Rebuild(records, now, now)
	if len(conflicts) != 1 {
		t.Fatalf("expect 1 cross-pool conflict, got %d", len(conflicts))
	}
	if _, ok := pa.HolderOf("pool-a", lbKey, port); !ok {
		t.Fatal("winner should keep the port in its own pool")
	}
	if _, ok := pa.HolderOf("pool-b", lbKey, port); ok {
		t.Fatal("loser should not keep the port in another pool")
	}
}

// 分配时按 CLB 维度检查所有池的占用，避免共用 CLB 的两个池把同一端口分给不同 Pod。
func TestCrossPoolPortTakenBlocksDuplicate(t *testing.T) {
	pa := NewPortAllocator()
	lbKey := NewLBKey("lb-shared", testRegion)
	poolA := newTestPool("pool-a", "uid-a", "lb-shared")
	poolB := newTestPool("pool-b", "uid-b", "lb-shared")
	pa.mu.Lock()
	pa.pools["pool-a"] = poolA
	pa.pools["pool-b"] = poolB
	pa.mu.Unlock()

	// pool-a 先占用 10000
	mustAllocate(t, poolA, 10010, Holder{UID: "cpb-a"})

	pa.mu.Lock()
	portTaken := pa.portTakenProbeLocked(time.Now())
	taken := portTaken(lbKey, ProtocolPort{Port: 10000, Protocol: "TCP"}, "pool-b")
	pa.mu.Unlock()

	if !taken {
		t.Fatal("port 10000 held by pool-a should be reported as taken")
	}

	// pool-b 再分配同一端口时必须跳过，落到下一个空闲端口
	res, quotaExceeded := poolB.AllocatePortFromRange(context.Background(), 10000, 10010, 50, 1, "TCP", Holder{UID: "cpb-b"}, portTaken)
	if quotaExceeded || len(res) != 1 {
		t.Fatalf("pool-b should allocate a free port, got %v exceeded=%v", res, quotaExceeded)
	}
	if res[0].Port != 10001 {
		t.Fatalf("expect pool-b to skip taken port 10000 and take 10001, got %d", res[0].Port)
	}
}

// 配额只统计本池在同一 LB 上的监听器数量，与同 CLB 上其它池的占用无关。
func TestQuotaCountsPerPoolOnly(t *testing.T) {
	poolA := newTestPool("pool-a", "uid-a", "lb-shared")
	poolB := newTestPool("pool-b", "uid-b", "lb-shared")
	holder := Holder{UID: "cpb-x"}
	const quota = 3

	for i := 0; i < 3; i++ {
		if allocs, exceeded := poolA.AllocatePortFromRange(context.Background(), 10000, 10100, quota, 1, "TCP", holder, nil); exceeded || len(allocs) != 1 {
			t.Fatalf("pool-a allocation %d should succeed: exceeded=%v", i, exceeded)
		}
	}
	// pool-a 已占满自己的配额，不影响同 LB 上的 pool-b
	for i := 0; i < 3; i++ {
		if allocs, exceeded := poolB.AllocatePortFromRange(context.Background(), 10000, 10100, quota, 1, "TCP", holder, nil); exceeded || len(allocs) != 1 {
			t.Fatalf("pool-b allocation %d should succeed: exceeded=%v", i, exceeded)
		}
	}
	// 本池超过配额仍然拒绝
	if _, exceeded := poolB.AllocatePortFromRange(context.Background(), 10000, 10100, quota, 1, "TCP", holder, nil); !exceeded {
		t.Fatal("allocation beyond the pool's own quota should be rejected")
	}
}

// 预创建池的 quota 是本池预创建监听器数量，同样不叠加其它池的占用。
func TestPrecreateQuotaCountsPerPoolOnly(t *testing.T) {
	newPrecreatePool := func(name string) *PortPool {
		pp := newTestPool(name, types.UID("uid-"+name), "lb-shared")
		pp.maxPort = &MaxPort{Tcp: 10002} // 预创建 10000~10002 三个 TCP 监听器
		return pp
	}
	poolA := newPrecreatePool("pool-a")
	poolB := newPrecreatePool("pool-b")
	holder := Holder{UID: "cpb-x"}
	const quota = 3

	for i := 0; i < 3; i++ {
		if allocs, exceeded := poolA.AllocatePortFromRange(context.Background(), 10000, 10002, quota, 1, "TCP", holder, nil); exceeded || len(allocs) != 1 {
			t.Fatalf("precreate pool-a allocation %d should succeed: exceeded=%v", i, exceeded)
		}
	}
	if allocs, exceeded := poolB.AllocatePortFromRange(context.Background(), 10000, 10002, quota, 1, "TCP", holder, nil); exceeded || len(allocs) != 1 {
		t.Fatalf("precreate pool-b should not be limited by pool-a: exceeded=%v", exceeded)
	}
}

// 现场回归：单台 CLB 上其它池已占用 190 个监听器（账号级 TOTAL_LISTENER_QUOTA 为 50），
// 本池仍应能按自己的配额继续分配。配额设计上只按本池统计，任何配置都不跨池汇总。
func TestQuotaNeverCountsCrossPoolUsage(t *testing.T) {
	lbKey := NewLBKey("lb-shared", testRegion)
	poolA := newTestPool("pool-a", "uid-a", "lb-shared")
	poolB := newTestPool("pool-b", "uid-b", "lb-shared")
	owner := Holder{UID: "cpb-a"}
	// pool-a 已在同一 CLB 上占用 190 个端口
	for p := uint16(0); p < 190; p++ {
		port := ProtocolPort{Port: 10000 + p, Protocol: "TCP"}
		poolA.cache[lbKey][port] = allocation{holder: owner}
	}

	allocs, exceeded := poolB.AllocatePortFromRange(context.Background(), 12000, 12100, 50, 1, "TCP", Holder{UID: "cpb-b"}, nil)
	if exceeded || len(allocs) != 1 {
		t.Fatalf("pool-b should still allocate, exceeded=%v", exceeded)
	}
}

// 周期 Rebuild 先从 API Server 采集快照，再加锁替换内存分配表。
// 若在快照采集开始之后、Rebuild 拿锁之前，某个绑定完成了 Allocate + Status Update + Commit（pending 变为 false），
// 该记录不在旧快照中，Rebuild 不能将其抹掉，否则同一端口会被二次分配给其他绑定。
func TestRebuildPreservesAllocationCommittedAfterSnapshotStart(t *testing.T) {
	pa := NewPortAllocator()
	pool := &networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", UID: "pool-uid-a"}}
	pa.EnsurePool(pool)
	lbKey := NewLBKey("lb-1", testRegion)
	if err := pa.EnsureLbIds(pool.Name, []LBKey{lbKey}); err != nil {
		t.Fatalf("EnsureLbIds: %v", err)
	}

	// T0: 快照采集开始（此时 B1 还未写入 status，因此快照为空）
	snapshotStart := time.Now()
	var staleSnapshot []AllocationRecord

	// T1: 在快照采集期间，B1 分配端口并立即 Commit（pending 变为 false）
	pp := pa.GetPool(pool.Name)
	b1 := Holder{UID: "cpb-b1", Kind: "CLBPodBinding", Name: "b1"}
	alloc := mustAllocate(t, pp, 10010, b1)
	if !alloc.Commit() {
		t.Fatal("commit should succeed")
	}

	// T2: Rebuild 用 T0 采集的旧快照重建内存表
	pa.Rebuild(staleSnapshot, snapshotStart, time.Now())

	// B1 的占用必须保留，不能被旧快照抹掉
	got, ok := pa.HolderOf(pool.Name, alloc.LBKey, alloc.ProtocolPort)
	if !ok || !got.SameOwner(b1) {
		t.Fatalf("allocation committed after snapshot start was wiped by Rebuild: held=%v holder=%v", ok, got)
	}
	// 后续 B2 分配时不能再分到 B1 的端口
	b2 := Holder{UID: "cpb-b2", Kind: "CLBPodBinding", Name: "b2"}
	alloc2 := mustAllocate(t, pp, 10010, b2)
	if alloc2.Port == alloc.Port {
		t.Fatalf("duplicate port %d allocated to %s after Rebuild wiped %s", alloc2.Port, b2, b1)
	}
}
