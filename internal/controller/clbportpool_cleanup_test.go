package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/pkg/clb"
	"github.com/tkestack/tke-extend-network-controller/pkg/util"
)

func newTestListener(id string, port, endPort int64, name string) *clb.Listener {
	return &clb.Listener{
		ListenerId:   id,
		Port:         port,
		EndPort:      endPort,
		Protocol:     "TCP",
		ListenerName: name,
	}
}

func listenerIDs(list []*clb.Listener) []string {
	ids := make([]string, 0, len(list))
	for _, lis := range list {
		ids = append(ids, lis.ListenerId)
	}
	return ids
}

func sameIDSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	slices.Sort(ac)
	slices.Sort(bc)
	return slices.Equal(ac, bc)
}

func TestPoolPortRange(t *testing.T) {
	tests := []struct {
		name               string
		startPort          uint16
		endPort            *uint16
		listenerQuota      *uint16
		wantStart, wantEnd uint16
	}{
		{"显式端口范围", 30000, util.GetPtr(uint16(30010)), nil, 30000, 30010},
		{"未配置 EndPort 时上界为 65535", 30000, nil, nil, 30000, 65535},
		{"上界不随 ListenerQuota 截断", 30000, nil, util.GetPtr(uint16(5)), 30000, 65535},
		{"EndPort=65535", 100, util.GetPtr(uint16(65535)), nil, 100, 65535},
		{"起始端口为 0", 0, nil, nil, 0, 65535},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := &networkingv1alpha1.CLBPortPool{
				Spec: networkingv1alpha1.CLBPortPoolSpec{
					StartPort:     tt.startPort,
					EndPort:       tt.endPort,
					ListenerQuota: tt.listenerQuota,
				},
			}
			gotStart, gotEnd := poolPortRange(pool)
			if gotStart != tt.wantStart || gotEnd != tt.wantEnd {
				t.Fatalf("want [%d,%d], got [%d,%d]", tt.wantStart, tt.wantEnd, gotStart, gotEnd)
			}
		})
	}
}

func TestListenerPortRange(t *testing.T) {
	tests := []struct {
		name               string
		lis                *clb.Listener
		wantStart, wantEnd uint16
	}{
		{"单端口 EndPort=0 归一为 Port", newTestListener("x", 30000, 0, clb.TkeListenerName), 30000, 30000},
		{"端口段", newTestListener("x", 30000, 30009, clb.TkeListenerName), 30000, 30009},
		{"EndPort 大于 Port", newTestListener("x", 80, 8080, clb.TkeListenerName), 80, 8080},
		{"边界端口 65535", newTestListener("x", 65535, 0, clb.TkeListenerName), 65535, 65535},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotStart, gotEnd := listenerPortRange(tt.lis)
			if gotStart != tt.wantStart || gotEnd != tt.wantEnd {
				t.Fatalf("want [%d,%d], got [%d,%d]", tt.wantStart, tt.wantEnd, gotStart, gotEnd)
			}
		})
	}
}

// TestListenersToCleanup 对应验收标准：两个不重叠池共享 CLB、端口边界、名称过滤、
// 默认上界 65535、端口段完整包含/跨界/范围外，断言精确删除集合与保留集合。
func TestListenersToCleanup(t *testing.T) {
	const tke = clb.TkeListenerName
	tests := []struct {
		name              string
		start, end        uint16
		listeners         []*clb.Listener
		wantDelete        []string
		wantCrossBoundary []string
	}{
		{
			name:  "两池共享同一已有 CLB：只删本池范围内监听器，保留另一池监听器",
			start: 30000, end: 30010,
			listeners: []*clb.Listener{
				newTestListener("a-start", 30000, 0, tke),
				newTestListener("a-mid", 30005, 0, tke),
				newTestListener("a-end", 30010, 0, tke),
				newTestListener("b-start", 40000, 0, tke),
				newTestListener("b-end", 40010, 0, tke),
			},
			wantDelete: []string{"a-start", "a-mid", "a-end"},
		},
		{
			name:  "单端口边界：区间内删、区间外留、范围内其它名称留",
			start: 30000, end: 30010,
			listeners: []*clb.Listener{
				newTestListener("below", 29999, 0, tke),
				newTestListener("start", 30000, 0, tke),
				newTestListener("mid", 30005, 0, tke),
				newTestListener("end", 30010, 0, tke),
				newTestListener("above", 30011, 0, tke),
				newTestListener("other-name-in", 30003, 0, "MANUAL-LISTENER"),
			},
			wantDelete: []string{"start", "mid", "end"},
		},
		{
			name:  "默认上界 65535：40000 与 65535 都在范围内，不按配额截断",
			start: 30000, end: 65535,
			listeners: []*clb.Listener{
				newTestListener("p-30000", 30000, 0, tke),
				newTestListener("p-40000", 40000, 0, tke),
				newTestListener("p-65534", 65534, 0, tke),
				newTestListener("p-65535", 65535, 0, tke),
			},
			wantDelete: []string{"p-30000", "p-40000", "p-65534", "p-65535"},
		},
		{
			name:  "端口段：完整包含/恰好边界删，跨界保留并标记，范围外静默保留",
			start: 30000, end: 30010,
			listeners: []*clb.Listener{
				newTestListener("seg-inside", 30002, 30005, tke),      // 完整包含
				newTestListener("seg-exact", 30000, 30010, tke),       // 恰好等于池范围
				newTestListener("seg-cross-lower", 29998, 30005, tke), // 下跨界
				newTestListener("seg-cross-upper", 30005, 30015, tke), // 上跨界
				newTestListener("seg-cover", 29990, 30020, tke),       // 覆盖整个池
				newTestListener("seg-outside", 40000, 40010, tke),     // 完全在外
			},
			wantDelete:        []string{"seg-inside", "seg-exact"},
			wantCrossBoundary: []string{"seg-cross-lower", "seg-cross-upper", "seg-cover"},
		},
		{
			name:  "单端口 EndPort==0 归一，避免把 0 当上界误判为跨界",
			start: 30000, end: 30010,
			listeners: []*clb.Listener{
				newTestListener("single-30000", 30000, 0, tke),
			},
			wantDelete: []string{"single-30000"},
		},
		{
			name:  "所有监听器名称都不匹配：全部保留",
			start: 30000, end: 30010,
			listeners: []*clb.Listener{
				newTestListener("manual-1", 30001, 0, "MANUAL"),
				newTestListener("manual-2", 30001, 30005, "MANUAL"),
			},
		},
		{
			name:  "池范围无效 start>end：不删任何监听器",
			start: 30010, end: 30000,
			listeners: []*clb.Listener{
				newTestListener("x", 30005, 0, tke),
			},
		},
		{
			name:  "空监听器列表",
			start: 30000, end: 30010,
			listeners: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toDelete, crossBoundary := listenersToCleanup(tt.listeners, tt.start, tt.end)
			if got := listenerIDs(toDelete); !sameIDSet(got, tt.wantDelete) {
				t.Fatalf("toDelete want %v, got %v", tt.wantDelete, got)
			}
			if got := listenerIDs(crossBoundary); !sameIDSet(got, tt.wantCrossBoundary) {
				t.Fatalf("crossBoundary want %v, got %v", tt.wantCrossBoundary, got)
			}
		})
	}
}

// TestShouldNotifyOnPoolDeletion 验证删池事件能唤醒仍引用该池的 Bound/Allocated/Failed
// 绑定（包括 spec 已不再引用、仅 status 仍持有记录的情况），普通池更新仍按原筛选。
func TestShouldNotifyOnPoolDeletion(t *testing.T) {
	const poolName = "pool-a"
	now := metav1.Now()
	deletingPool := &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName, DeletionTimestamp: &now},
	}
	activePool := &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
	}
	specRef := networkingv1alpha1.CLBBindingSpec{
		Ports: []networkingv1alpha1.PortEntry{{Port: 8080, Protocol: "TCP", Pools: []string{poolName}}},
	}
	specOther := networkingv1alpha1.CLBBindingSpec{
		Ports: []networkingv1alpha1.PortEntry{{Port: 8080, Protocol: "TCP", Pools: []string{"other-pool"}}},
	}
	statusWithRecord := networkingv1alpha1.CLBBindingStatus{
		State:        networkingv1alpha1.CLBBindingStateBound,
		PortBindings: []networkingv1alpha1.PortBindingStatus{{Pool: poolName, ListenerId: "lis-1"}},
	}
	statusNoRecord := networkingv1alpha1.CLBBindingStatus{
		State: networkingv1alpha1.CLBBindingStateBound,
	}

	tests := []struct {
		name   string
		pool   client.Object
		spec   networkingv1alpha1.CLBBindingSpec
		status networkingv1alpha1.CLBBindingStatus
		want   bool
	}{
		{"删池中 + Bound 且 spec/status 均引用 → 通知", deletingPool, specRef, statusWithRecord, true},
		{"删池中 + Pending 且 spec 引用 → 通知", deletingPool, specRef, networkingv1alpha1.CLBBindingStatus{State: networkingv1alpha1.CLBBindingStatePending}, true},
		{"删池中 + Bound 但仅 status 持有记录 → 通知", deletingPool, specOther, statusWithRecord, true},
		{"删池中 + Allocated 且 spec 引用 → 通知", deletingPool, specRef, networkingv1alpha1.CLBBindingStatus{State: networkingv1alpha1.CLBBindingStateAllocated}, true},
		{"删池中 + 无关绑定 → 不通知", deletingPool, specOther, statusNoRecord, false},
		{"普通池更新 + Bound → 不通知（沿用原待分配筛选）", activePool, specRef, statusWithRecord, false},
		{"普通池更新 + Pending → 通知", activePool, specRef, networkingv1alpha1.CLBBindingStatus{State: networkingv1alpha1.CLBBindingStatePending}, true},
		{"普通池更新 + PortPoolNotFound → 通知", activePool, specRef, networkingv1alpha1.CLBBindingStatus{State: networkingv1alpha1.CLBBindingStatePortPoolNotFound}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldNotify(tt.pool, tt.spec, tt.status); got != tt.want {
				t.Fatalf("want %v, got %v", tt.want, got)
			}
		})
	}
}

// TestCleanupExistedLBListenersWithFakeCLB 通过本地 fake HTTP Transport 端到端验证
// cleanupExistedLBListeners：精确断言 DeleteListener 调用集合、跨界 Warning 事件发出、
// 以及本地监听器缓存的同步清理。
func TestCleanupExistedLBListenersWithFakeCLB(t *testing.T) {
	const region = "ap-test-cleanup-existed"
	const lbId = "lb-shared-existed"

	lbKey := clb.LBKey{Region: region, LbId: lbId}
	clb.DeleteListenerCache(lbKey)
	t.Cleanup(func() { clb.DeleteListenerCache(lbKey) })

	// 预置本地监听器缓存，验证删除后缓存同步清理
	lisCache := clb.GetListenerCache(lbKey)
	lisCache.Set(&clb.Listener{ListenerId: "a-in", Port: 30005, Protocol: "TCP", ListenerName: clb.TkeListenerName})
	lisCache.Set(&clb.Listener{ListenerId: "b-out", Port: 40005, Protocol: "TCP", ListenerName: clb.TkeListenerName})

	var mu sync.Mutex
	var deletedIDs []string
	installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
		action := req.Header.Get("X-TC-Action")
		raw, _ := io.ReadAll(req.Body)
		switch action {
		case "DescribeListeners":
			return testJSONHTTPResponse(`{"Response":{"TotalCount":5,"Listeners":[` +
				`{"ListenerId":"a-in","Port":30005,"EndPort":0,"Protocol":"TCP","ListenerName":"TKE-LISTENER"},` +
				`{"ListenerId":"a-seg","Port":30000,"EndPort":30010,"Protocol":"TCP","ListenerName":"TKE-LISTENER"},` +
				`{"ListenerId":"cross-seg","Port":30008,"EndPort":30015,"Protocol":"TCP","ListenerName":"TKE-LISTENER"},` +
				`{"ListenerId":"manual-in","Port":30003,"EndPort":0,"Protocol":"TCP","ListenerName":"MANUAL"},` +
				`{"ListenerId":"b-out","Port":40005,"EndPort":0,"Protocol":"TCP","ListenerName":"TKE-LISTENER"}` +
				`],"RequestId":"req-desc"}}`), nil
		case "DeleteListener":
			var payload struct {
				ListenerId string `json:"ListenerId"`
			}
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			deletedIDs = append(deletedIDs, payload.ListenerId)
			mu.Unlock()
			return testJSONHTTPResponse(`{"Response":{"RequestId":"req-del"}}`), nil
		case "DescribeTaskStatus":
			return testJSONHTTPResponse(`{"Response":{"Status":0,"RequestId":"req-task"}}`), nil
		default:
			return testJSONHTTPResponse(`{"Response":{"RequestId":"req-other"}}`), nil
		}
	})

	pool := &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
		Spec: networkingv1alpha1.CLBPortPoolSpec{
			Region:    util.GetPtr(region),
			StartPort: 30000,
			EndPort:   util.GetPtr(uint16(30010)),
		},
	}
	rec := record.NewFakeRecorder(16)
	r := &CLBPortPoolReconciler{Recorder: rec}

	if err := r.cleanupExistedLBListeners(context.Background(), region, lbId, pool); err != nil {
		t.Fatalf("cleanupExistedLBListeners failed: %v", err)
	}

	mu.Lock()
	gotDeleted := append([]string(nil), deletedIDs...)
	mu.Unlock()
	if !sameIDSet(gotDeleted, []string{"a-in", "a-seg"}) {
		t.Fatalf("want deleted [a-in a-seg], got %v", gotDeleted)
	}

	// 验证跨界段发出 Warning 事件
	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, "ListenerRangeCrossBoundary") || !strings.Contains(ev, "cross-seg") {
			t.Fatalf("unexpected cross-boundary event: %q", ev)
		}
	default:
		t.Fatal("expected ListenerRangeCrossBoundary event for cross-seg, got none")
	}

	// 验证已删监听器的本地缓存已清理，池外监听器的本地缓存仍保留
	if got, err := clb.GetListener(context.Background(), lbId, region, 30005, "TCP", true); err != nil || got != nil {
		t.Fatalf("deleted listener cache should be removed, got=%+v err=%v", got, err)
	}
	if got, err := clb.GetListener(context.Background(), lbId, region, 40005, "TCP", true); err != nil || got == nil || got.ListenerId != "b-out" {
		t.Fatalf("pool-b listener cache should be preserved, got=%+v err=%v", got, err)
	}
}
