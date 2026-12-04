package app

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"github.com/tkestack/tke-extend-network-controller/internal/portpool"
)

// cleanup 完成并写上 FinalizedKey=true 后端口已释放，但对象在移除 finalizer 前仍短暂停留。
// collectAllocationRecords 必须跳过这些已 finalized 的绑定，否则 Rebuild 会用创建时间更早的
// 旧绑定反过来挤掉已经复用该端口的新绑定。
func TestCollectAllocationRecordsSkipsFinalizedBinding(t *testing.T) {
	const (
		poolName = "pool-a"
		region   = "ap-qingdao"
		lbId     = "lb-1"
	)
	now := time.Now()
	oldCPB := &networkingv1alpha1.CLBPodBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-old",
			Namespace:         "default",
			UID:               types.UID("cpb-old"),
			CreationTimestamp: metav1.NewTime(now.Add(-5 * time.Minute)),
			Annotations:       map[string]string{constant.FinalizedKey: "true"},
		},
		Status: networkingv1alpha1.CLBBindingStatus{
			State: networkingv1alpha1.CLBBindingStateDeleting,
			PortBindings: []networkingv1alpha1.PortBindingStatus{
				{Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 10000, Protocol: constant.ProtocolTCP},
			},
		},
	}
	newCPB := &networkingv1alpha1.CLBPodBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-new",
			Namespace:         "default",
			UID:               types.UID("cpb-new"),
			CreationTimestamp: metav1.NewTime(now),
		},
		Status: networkingv1alpha1.CLBBindingStatus{
			State: networkingv1alpha1.CLBBindingStateBound,
			PortBindings: []networkingv1alpha1.PortBindingStatus{
				{Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 10000, Protocol: constant.ProtocolTCP},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(oldCPB, newCPB).Build()
	records, err := collectAllocationRecords(context.Background(), c)
	if err != nil {
		t.Fatalf("collectAllocationRecords: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("expect only 1 active record (skip finalized), got %d: %+v", len(records), records)
	}
	if records[0].Holder.UID != newCPB.UID {
		t.Fatalf("expect active binding %s, got %s", newCPB.UID, records[0].Holder.UID)
	}

	pa := portpool.NewPortAllocator()
	pa.EnsurePool(&networkingv1alpha1.CLBPortPool{ObjectMeta: metav1.ObjectMeta{Name: poolName, UID: "pool-uid"}})
	lbKey := portpool.NewLBKey(lbId, region)
	_ = pa.EnsureLbIds(poolName, []portpool.LBKey{lbKey})
	conflicts := pa.Rebuild(records, now, now)
	if len(conflicts) != 0 {
		t.Fatalf("finalized binding should not cause conflict, got %v", conflicts)
	}
	holder, ok := pa.HolderOf(poolName, lbKey, portpool.ProtocolPort{Port: 10000, Protocol: constant.ProtocolTCP})
	if !ok || holder.UID != newCPB.UID {
		t.Fatalf("new binding should own port 10000, got held=%v holder=%v", ok, holder)
	}
}
