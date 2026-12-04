package controller

import (
	"context"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/clbbinding"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"github.com/tkestack/tke-extend-network-controller/internal/portpool"
	"github.com/tkestack/tke-extend-network-controller/pkg/clb"
	"github.com/tkestack/tke-extend-network-controller/pkg/eventsource"
	"github.com/tkestack/tke-extend-network-controller/pkg/kube"
)

type fakeManager struct {
	ctrl.Manager
	c client.Client
}

func (f fakeManager) GetClient() client.Client    { return f.c }
func (f fakeManager) GetAPIReader() client.Reader { return f.c }

// 动态模式清理时，若目标监听器已被外部或并发删除，批量删除接口会返回 clb.ErrListenerNotFound。
// cleanup 必须将其视为已清理成功并释放端口，而不能持续报错导致对象卡在 Deleting 状态。
func TestCleanupPortBindingIgnoresBatchListenerNotFound(t *testing.T) {
	const (
		poolName   = "cleanup-notfound-pool"
		region     = "ap-test-cleanup-notfound"
		lbId       = "lb-cleanup-nf"
		listenerId = "lbl-already-gone"
	)

	poolObj := &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName, UID: "pool-uid-nf"},
		Spec:       networkingv1alpha1.CLBPortPoolSpec{StartPort: 30000, Region: &[]string{region}[0]},
		Status:     networkingv1alpha1.CLBPortPoolStatus{State: networkingv1alpha1.CLBPortPoolStateActive, Quota: 50},
	}
	portpool.Allocator.RemovePool(poolName)
	t.Cleanup(func() { portpool.Allocator.RemovePool(poolName) })
	portpool.Allocator.EnsurePool(poolObj)
	lbKey := portpool.NewLBKey(lbId, region)
	if err := portpool.Allocator.EnsureLbIds(poolName, []portpool.LBKey{lbKey}); err != nil {
		t.Fatalf("EnsureLbIds: %v", err)
	}

	// 模拟批量删除接口返回「目标监听器不存在」，startDeleteListenerProccessor 会将其转换为 clb.ErrListenerNotFound
	installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
		switch req.Header.Get("X-TC-Action") {
		case "DeleteLoadBalancerListeners":
			return testJSONHTTPResponse(`{"Response":{"Error":{"Code":"InvalidParameter","Message":"some ListenerId [lbl-already-gone] not found"},"RequestId":"req-del-nf"}}`), nil
		default:
			return testJSONHTTPResponse(`{"Response":{"RequestId":"req-other"}}`), nil
		}
	})

	pb := &networkingv1alpha1.CLBPodBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "pb-gone-listener",
			Namespace:  "default",
			UID:        types.UID("cpb-uid-nf"),
			Finalizers: []string{constant.Finalizer},
		},
		Status: networkingv1alpha1.CLBBindingStatus{
			State: networkingv1alpha1.CLBBindingStateBound,
			PortBindings: []networkingv1alpha1.PortBindingStatus{
				{
					Pool:             poolName,
					Region:           region,
					LoadbalancerId:   lbId,
					LoadbalancerPort: 30000,
					Protocol:         constant.ProtocolTCP,
					ListenerId:       listenerId,
				},
			},
		},
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&networkingv1alpha1.CLBPodBinding{}, &networkingv1alpha1.CLBPortPool{}).
		WithObjects(poolObj, pb).
		Build()
	r := &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
		Client:   c,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(32),
	}

	if _, err := r.cleanup(context.Background(), clbbinding.WrapCLBPodBinding(pb)); err != nil {
		t.Fatalf("cleanup should ignore ErrListenerNotFound and finish, got error: %v", err)
	}
	if pb.Annotations[constant.FinalizedKey] != "true" {
		t.Fatalf("expected FinalizedKey=true after cleanup, got %v", pb.Annotations)
	}
}

// TCPUDP 绑定在冲突对账中仅丢弃其中一条协议（如 TCP）时，ensurePortAllocated
// 不能因为另一条协议（UDP）仍在 bindings 中就跳过重分配，否则绑定会永久缺失 TCP 端口却进入 Bound/Ready。
func TestEnsurePortAllocatedReallocatesWhenTCPUDPPartiallyDropped(t *testing.T) {
	const (
		poolName = "tcpudp-partial-pool"
		region   = "ap-test-tcpudp"
		lbId     = "lb-tcpudp"
	)
	regionCopy := region
	endPort := uint16(10020)
	poolObj := &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName, UID: "pool-uid-tcpudp"},
		Spec: networkingv1alpha1.CLBPortPoolSpec{
			StartPort: 10000,
			EndPort:   &endPort,
			Region:    &regionCopy,
		},
		Status: networkingv1alpha1.CLBPortPoolStatus{
			State: networkingv1alpha1.CLBPortPoolStateActive,
			Quota: 50,
			LoadbalancerStatuses: []networkingv1alpha1.LoadBalancerStatus{
				{LoadbalancerID: lbId, State: networkingv1alpha1.LoadBalancerStateRunning},
			},
		},
	}

	cpb := &networkingv1alpha1.CLBPodBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pb-tcpudp",
			Namespace: "default",
			UID:       types.UID("cpb-uid-self"),
		},
		Spec: networkingv1alpha1.CLBBindingSpec{
			Ports: []networkingv1alpha1.PortEntry{
				{Port: 8080, Protocol: constant.ProtocolTCPUDP, Pools: []string{poolName}},
			},
		},
		Status: networkingv1alpha1.CLBBindingStatus{
			State: networkingv1alpha1.CLBBindingStateBound,
			PortBindings: []networkingv1alpha1.PortBindingStatus{
				{Port: 8080, Protocol: constant.ProtocolTCP, Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 10000},
				{Port: 8080, Protocol: constant.ProtocolUDP, Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 10000},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&networkingv1alpha1.CLBPodBinding{}, &networkingv1alpha1.CLBPortPool{}).
		WithObjects(poolObj, cpb).
		Build()
	kube.Init(fakeManager{c: c})

	portpool.Allocator.RemovePool(poolName)
	portpool.Allocator.SetReady(true)
	t.Cleanup(func() {
		portpool.Allocator.RemovePool(poolName)
		portpool.Allocator.SetReady(false)
		clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})
	})
	portpool.Allocator.EnsurePool(poolObj)
	lbKey := portpool.NewLBKey(lbId, region)
	if err := portpool.Allocator.EnsureLbIds(poolName, []portpool.LBKey{lbKey}); err != nil {
		t.Fatalf("EnsureLbIds: %v", err)
	}

	// 构造冲突状态：10000/TCP 被他人持有，10000/UDP 仍由本绑定持有
	other := portpool.Holder{UID: "cpb-uid-other", Kind: "CLBPodBinding", Name: "other"}
	self := portpool.Holder{UID: cpb.UID, Kind: "CLBPodBinding", Namespace: cpb.Namespace, Name: cpb.Name}
	now := metav1.Now().Time
	portpool.Allocator.Rebuild([]portpool.AllocationRecord{
		{Pool: poolName, LBKey: lbKey, ProtocolPort: portpool.ProtocolPort{Port: 10000, Protocol: constant.ProtocolTCP}, Holder: other, CreatedAt: 100},
		{Pool: poolName, LBKey: lbKey, ProtocolPort: portpool.ProtocolPort{Port: 10000, Protocol: constant.ProtocolUDP}, Holder: self, CreatedAt: 200},
	}, now, now)

	r := &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
		Client:   c,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(32),
	}

	drainCtx, stopDrain := context.WithCancel(context.Background())
	go func() {
		for {
			select {
			case <-drainCtx.Done():
				return
			case <-eventsource.PortPool:
			}
		}
	}()
	t.Cleanup(stopDrain)

	if err := r.ensurePortAllocated(context.Background(), clbbinding.WrapCLBPodBinding(cpb)); err != nil {
		t.Fatalf("ensurePortAllocated failed: %v", err)
	}

	var hasTCP, hasUDP bool
	var tcpPort, udpPort uint16
	for _, b := range cpb.Status.PortBindings {
		switch b.Protocol {
		case constant.ProtocolTCP:
			hasTCP = true
			tcpPort = b.LoadbalancerPort
		case constant.ProtocolUDP:
			hasUDP = true
			udpPort = b.LoadbalancerPort
		}
	}
	if !hasTCP || !hasUDP {
		t.Fatalf("TCPUDP binding lost protocol after partial conflict drop: bindings=%+v", cpb.Status.PortBindings)
	}
	if tcpPort == 10000 {
		t.Fatalf("reallocated TCP port must not reuse conflicting port 10000")
	}
	if tcpPort != udpPort {
		t.Fatalf("TCPUDP should allocate matching TCP/UDP ports, got tcp=%d udp=%d", tcpPort, udpPort)
	}
	// 原来残余的 10000/UDP 应被释放，避免端口泄漏
	if holder, ok := portpool.Allocator.HolderOf(poolName, lbKey, portpool.ProtocolPort{Port: 10000, Protocol: constant.ProtocolUDP}); ok && holder.SameOwner(self) {
		t.Fatalf("stale 10000/UDP allocation should have been released when reallocating TCPUDP")
	}
}
