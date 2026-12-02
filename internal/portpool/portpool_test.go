package portpool

import (
	"sync"
	"testing"
	"time"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 池被删除后分配器不再持有实例；IsPrecreateListenerEnabled 被任何遗漏路径以 nil
// 调用时不得 panic（主修复在绑定对账入口停止正常协调，这里做兜底）。
func TestIsPrecreateListenerEnabledNilSafe(t *testing.T) {
	var pp *PortPool
	if pp.IsPrecreateListenerEnabled() {
		t.Fatal("nil pool should report precreate disabled")
	}
	pp = &PortPool{Name: "test-pool"}
	if pp.IsPrecreateListenerEnabled() {
		t.Fatal("pool without maxPort should report precreate disabled")
	}
	pp.maxPort = &MaxPort{Tcp: 10}
	if !pp.IsPrecreateListenerEnabled() {
		t.Fatal("pool with maxPort should report precreate enabled")
	}
}

// TestPortAllocatorRemovePoolWaitsForInFlightOperation 验证 RemovePool 停用目标池并等待
// 其上在途操作结束，等待期间不阻塞其他端口池的 AcquirePool。
func TestPortAllocatorRemovePoolWaitsForInFlightOperation(t *testing.T) {
	pa := NewPortAllocator()
	pa.EnsurePool(&networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}})
	pa.EnsurePool(&networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-b"}})

	poolA, releaseA := pa.AcquirePool("pool-a")
	if poolA == nil || releaseA == nil {
		t.Fatal("expected to acquire pool-a")
	}

	removed := make(chan struct{})
	go func() {
		defer close(removed)
		pa.RemovePool("pool-a")
	}()

	// RemovePool 必须等待 pool-a 的在途操作释放
	select {
	case <-removed:
		t.Fatal("RemovePool returned while pool-a still had an in-flight operation")
	case <-time.After(100 * time.Millisecond):
	}

	// 等待期间不得持有分配器全局锁，pool-b 应能正常获取与释放
	poolB, releaseB := pa.AcquirePool("pool-b")
	if poolB == nil || releaseB == nil {
		t.Fatal("pool-b must remain usable while pool-a is draining")
	}
	releaseB()

	// 释放 pool-a 的在途操作后，RemovePool 应立刻完成
	releaseA()
	select {
	case <-removed:
	case <-time.After(2 * time.Second):
		t.Fatal("RemovePool did not finish after in-flight operation released")
	}

	// 停用后再次 AcquirePool 必须返回 nil，已停用实例不得重新接受操作
	if p, rel := pa.AcquirePool("pool-a"); p != nil || rel != nil {
		t.Fatalf("removed pool must not be acquirable, got %v", p)
	}
	if poolA.BeginOperation() {
		poolA.EndOperation()
		t.Fatal("deactivated pool instance must reject new operations")
	}
}

func TestRequestScaleUp(t *testing.T) {
	t.Run("首次请求成功", func(t *testing.T) {
		pp := &PortPool{Name: "test-pool"}
		if !pp.RequestScaleUp() {
			t.Error("首次 RequestScaleUp() 应返回 true")
		}
	})

	t.Run("重复请求失败", func(t *testing.T) {
		pp := &PortPool{Name: "test-pool"}
		pp.RequestScaleUp()
		if pp.RequestScaleUp() {
			t.Error("重复 RequestScaleUp() 应返回 false")
		}
	})

	t.Run("重置后可以再次请求", func(t *testing.T) {
		pp := &PortPool{Name: "test-pool"}
		pp.RequestScaleUp()
		if !pp.HasScaleUpRequest() {
			t.Error("HasScaleUpRequest() 应返回 true（有请求）")
		}
		pp.ResetScaleUpRequest()
		if pp.HasScaleUpRequest() {
			t.Error("重置后 HasScaleUpRequest() 应返回 false")
		}
		if !pp.RequestScaleUp() {
			t.Error("重置后 RequestScaleUp() 应返回 true")
		}
	})

	t.Run("并发请求只有一个成功", func(t *testing.T) {
		pp := &PortPool{Name: "test-pool"}
		goroutines := 1000
		successCount := 0
		var mu sync.Mutex
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for i := 0; i < goroutines; i++ {
			go func() {
				defer wg.Done()
				if pp.RequestScaleUp() {
					mu.Lock()
					successCount++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if successCount != 1 {
			t.Errorf("并发 %d 个请求，应只有 1 个成功，实际 %d 个成功", goroutines, successCount)
		}
	})

	t.Run("扩容刚完成时RequestScaleUp被吸收一轮", func(t *testing.T) {
		pp := &PortPool{Name: "test-pool"}
		pp.MarkScaleUpCompleted()
		if pp.RequestScaleUp() {
			t.Error("扩容刚完成后首次 RequestScaleUp() 应返回 false（被吸收）")
		}
		// 标记已被消耗，下次请求应该成功
		if !pp.RequestScaleUp() {
			t.Error("吸收一轮后 RequestScaleUp() 应返回 true")
		}
	})

	t.Run("扩容刚完成时HasScaleUpRequest返回false并清除请求标记", func(t *testing.T) {
		pp := &PortPool{Name: "test-pool"}
		pp.scaleUpRequested.Store(true) // 直接设置标记
		pp.MarkScaleUpCompleted()
		if pp.HasScaleUpRequest() {
			t.Error("扩容刚完成后 HasScaleUpRequest() 应返回 false")
		}
		// scaleUpRequested 也应该被清除
		if pp.scaleUpRequested.Load() {
			t.Error("扩容刚完成后 scaleUpRequested 应被清除")
		}
		// 标记已被消耗，后续正常工作
		pp.scaleUpRequested.Store(true)
		if !pp.HasScaleUpRequest() {
			t.Error("标记消耗后 HasScaleUpRequest() 应正常返回 true")
		}
	})
}
