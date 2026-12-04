package portpool

import (
	"context"
	"fmt"
	"testing"
	"time"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// 端口分配决策的基准：13 个端口池共用 2 台 CLB，每池每 LB 预先占用 40 个端口，
// 每次分配都完整走一遍 Allocate 的内存路径（全局锁 + 跨池占用/配额统计），
// 不含云 API 与 CR 读取，用于跟踪分配决策本身的耗时变化。
const benchPools = 13

func setupBenchAllocator() *PortAllocator {
	pa := NewPortAllocator()
	for i := 0; i < benchPools; i++ {
		name := fmt.Sprintf("pool-%d", i)
		pa.EnsurePool(&networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}})
		if err := pa.EnsureLbIds(name, []LBKey{NewLBKey("lb-1", "ap-qingdao"), NewLBKey("lb-2", "ap-qingdao")}); err != nil {
			panic(err)
		}
		pp := pa.GetPool(name)
		for _, lbId := range []string{"lb-1", "lb-2"} {
			lbKey := NewLBKey(lbId, "ap-qingdao")
			for p := uint16(0); p < 40; p++ {
				pp.cache[lbKey][ProtocolPort{Port: 10000 + uint16(i)*100 + p, Protocol: "TCP"}] = allocation{
					holder:  Holder{UID: "seed"},
					poolUID: pp.UID,
				}
			}
		}
	}
	return pa
}

func benchRange(i int) (start, end uint16) {
	start = 10000 + uint16(i)*100
	return start, start + 99
}

func BenchmarkAllocate(b *testing.B) {
	pa := setupBenchAllocator()
	holder := Holder{UID: "bench"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		name := fmt.Sprintf("pool-%d", i%benchPools)
		start, end := benchRange(i % benchPools)

		pa.mu.Lock()
		portTaken := pa.portTakenProbeLocked(time.Now())
		res, _ := pa.pools[name].AllocatePortFromRange(context.Background(), start, end, 5000, 1, "TCP", holder, portTaken)
		pa.mu.Unlock()

		for _, r := range res {
			r.Release()
		}
	}
}

func BenchmarkAllocateParallel(b *testing.B) {
	pa := setupBenchAllocator()
	holder := Holder{UID: "bench"}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			name := fmt.Sprintf("pool-%d", i%benchPools)
			start, end := benchRange(i % benchPools)

			pa.mu.Lock()
			portTaken := pa.portTakenProbeLocked(time.Now())
			res, _ := pa.pools[name].AllocatePortFromRange(context.Background(), start, end, 5000, 1, "TCP", holder, portTaken)
			pa.mu.Unlock()

			for _, r := range res {
				r.Release()
			}
			i++
		}
	})
}
