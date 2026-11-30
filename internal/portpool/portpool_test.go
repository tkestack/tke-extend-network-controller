package portpool

import (
	"sync"
	"testing"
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
