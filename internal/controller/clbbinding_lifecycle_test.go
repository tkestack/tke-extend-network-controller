package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/multierr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/clbbinding"
	"github.com/tkestack/tke-extend-network-controller/internal/portpool"
	"github.com/tkestack/tke-extend-network-controller/pkg/clb"
	"github.com/tkestack/tke-extend-network-controller/pkg/cloudapi"
	"github.com/tkestack/tke-extend-network-controller/pkg/util"
)

const (
	lifecycleOK                = "ok"
	lifecycleNotAllocatable    = "not-allocatable"
	lifecyclePoolNotFound      = "pool-not-found"
	lifecycleAllocatorNotReady = "allocator-not-ready"
)

func newTestBindingReconciler(t *testing.T, objs ...client.Object) *CLBBindingReconciler[*clbbinding.CLBPodBinding] {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
		Client:   c,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(32),
	}
}

func newActivePool(name string) *networkingv1alpha1.CLBPortPool {
	return &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       networkingv1alpha1.CLBPortPoolSpec{StartPort: 30000},
		Status:     networkingv1alpha1.CLBPortPoolStatus{State: networkingv1alpha1.CLBPortPoolStateActive},
	}
}

// fake client 拒绝「有 deletionTimestamp 但无 finalizer」的对象，删池场景需带 finalizer。
func newDeletingPool(name string) *networkingv1alpha1.CLBPortPool {
	p := newActivePool(name)
	now := metav1.Now()
	p.DeletionTimestamp = &now
	p.Finalizers = []string{"test/finalizer"}
	return p
}

// TestPortPoolLifecycleCause 验证 errors.WithStack + multierr 多层包裹下的逐项识别，
// 保证任何一条子 goroutine 的生命周期错误都不会被当成普通失败写回 Bound/Failed。
func TestPortPoolLifecycleCause(t *testing.T) {
	const poolName = "pool-a"
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"单错误：不可分配", errors.WithStack(portpool.ErrPortPoolNotAllocatable), lifecycleNotAllocatable},
		{"单错误：分配器未就绪", errors.WithStack(ErrPortPoolAllocatorNotReady), lifecycleAllocatorNotReady},
		{"单错误：池不存在（经 WithStack）", errors.WithStack(&portpool.ErrPoolNotFound{Pool: poolName}), lifecyclePoolNotFound},
		{"聚合错误中含不可分配", multierr.Append(errors.New("cloud api error"), errors.WithStack(portpool.ErrPortPoolNotAllocatable)), lifecycleNotAllocatable},
		{"聚合错误中含分配器未就绪", multierr.Append(errors.New("cloud api error"), errors.WithStack(ErrPortPoolAllocatorNotReady)), lifecycleAllocatorNotReady},
		{"聚合错误中含池不存在", multierr.Append(errors.New("cloud api error"), errors.WithStack(&portpool.ErrPoolNotFound{Pool: poolName})), lifecyclePoolNotFound},
		{"双层 WithStack 包裹聚合错误", errors.WithStack(multierr.Append(errors.New("other"), errors.WithStack(ErrPortPoolAllocatorNotReady))), lifecycleAllocatorNotReady},
		{"普通云 API 错误不误判", errors.WithStack(errors.New("cloud api error")), ""},
		{"nil", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := portPoolLifecycleCause(tt.err)
			kind := ""
			switch c := errors.Cause(got); c {
			case portpool.ErrPortPoolNotAllocatable:
				kind = lifecycleNotAllocatable
			case ErrPortPoolAllocatorNotReady:
				kind = lifecycleAllocatorNotReady
			default:
				if e, ok := c.(*portpool.ErrPoolNotFound); ok {
					kind = lifecyclePoolNotFound
					if e.Pool != poolName {
						t.Fatalf("want pool %q, got %q", poolName, e.Pool)
					}
				}
			}
			if kind != tt.want {
				t.Fatalf("want %q, got %q (cause %v)", tt.want, kind, errors.Cause(got))
			}
		})
	}
}

// TestCheckPortPoolsReady 区分「池真正不存在」「删除中/Deleting」「CR 有效但分配器
// 未初始化」「池存在但尚不可分配」四种情况，返回对应可识别错误。
func TestCheckPortPoolsReady(t *testing.T) {
	const poolName = "lifecycle-pool"
	deletingTimestamp := newDeletingPool(poolName)
	deletingState := newActivePool(poolName)
	deletingState.Status.State = networkingv1alpha1.CLBPortPoolStateDeleting
	pending := newActivePool(poolName)
	pending.Status.State = networkingv1alpha1.CLBPortPoolStatePending

	tests := []struct {
		name              string
		objs              []client.Object
		registerAllocator bool
		want              string
	}{
		{"CR 不存在 → ErrPoolNotFound", nil, false, lifecyclePoolNotFound},
		{"CR 有删除标记 → 不可分配", []client.Object{deletingTimestamp}, true, lifecycleNotAllocatable},
		{"CR State=Deleting → 不可分配", []client.Object{deletingState}, true, lifecycleNotAllocatable},
		{"CR Active 但分配器未初始化 → 等待就绪", []client.Object{newActivePool(poolName)}, false, lifecycleAllocatorNotReady},
		{"CR Pending 且已入分配器 → 不可分配", []client.Object{pending}, true, lifecycleNotAllocatable},
		{"CR Pending 且未入分配器 → 不可分配（不误判为分配器未就绪）", []client.Object{pending}, false, lifecycleNotAllocatable},
		{"CR Active 且分配器已就绪 → 允许", []client.Object{newActivePool(poolName)}, true, lifecycleOK},
	}
	portpool.Allocator.SetReady(true)
	t.Cleanup(func() { portpool.Allocator.SetReady(false) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			portpool.Allocator.RemovePool(poolName)
			if tt.registerAllocator {
				portpool.Allocator.EnsurePool(newActivePool(poolName))
			}
			t.Cleanup(func() { portpool.Allocator.RemovePool(poolName) })

			r := newTestBindingReconciler(t, tt.objs...)
			bd := clbbinding.NewCLBPodBinding()
			bd.Name = "binding-check-ready"
			*bd.GetSpec() = networkingv1alpha1.CLBBindingSpec{
				Ports: []networkingv1alpha1.PortEntry{{Port: 8080, Protocol: "TCP", Pools: []string{poolName}}},
			}
			got := r.checkPortPoolsReady(context.Background(), bd)
			kind := ""
			switch c := errors.Cause(got); c {
			case nil:
				kind = lifecycleOK
			case portpool.ErrPortPoolNotAllocatable:
				kind = lifecycleNotAllocatable
			case ErrPortPoolAllocatorNotReady:
				kind = lifecycleAllocatorNotReady
			default:
				if e, ok := c.(*portpool.ErrPoolNotFound); ok {
					kind = lifecyclePoolNotFound
					if e.Pool != poolName {
						t.Fatalf("want pool %q, got %q", poolName, e.Pool)
					}
				}
			}
			if kind != tt.want {
				t.Fatalf("want %q, got %q (cause %v)", tt.want, kind, errors.Cause(got))
			}
		})
	}
}

// TestCheckPortPoolReadyNonNotFoundAPIError 验证 API 查询失败且非 NotFound 时原样返回，
// 不推断为池已删除。
func TestCheckPortPoolReadyNonNotFoundAPIError(t *testing.T) {
	const poolName = "api-error-pool"
	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	wantErr := errors.New("api unavailable")
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return wantErr
		},
	}).Build()
	r := &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
		Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(8),
	}
	got := r.checkPortPoolReady(context.Background(), poolName)
	if errors.Cause(got) != wantErr {
		t.Fatalf("want raw API error %v, got %v", wantErr, got)
	}
}

// TestCheckPortPoolsReadyIncludesStatusRecords 验证 spec 已不再引用、但 status 仍持有
// 记录的池也会被检查（Bound 绑定在删池后仍持有 ListenerId 的场景）。
func TestCheckPortPoolsReadyIncludesStatusRecords(t *testing.T) {
	const livePool = "aaa-live-pool"
	const gonePool = "zzz-gone-pool"
	portpool.Allocator.SetReady(true)
	portpool.Allocator.RemovePool(livePool)
	portpool.Allocator.RemovePool(gonePool)
	portpool.Allocator.EnsurePool(newActivePool(livePool))
	t.Cleanup(func() {
		portpool.Allocator.RemovePool(livePool)
		portpool.Allocator.RemovePool(gonePool)
	})

	r := newTestBindingReconciler(t, newActivePool(livePool)) // gonePool 的 CR 不存在
	bd := clbbinding.NewCLBPodBinding()
	bd.Name = "binding-status-only"
	*bd.GetSpec() = networkingv1alpha1.CLBBindingSpec{
		Ports: []networkingv1alpha1.PortEntry{{Port: 8080, Protocol: "TCP", Pools: []string{livePool}}},
	}
	bd.GetStatus().State = networkingv1alpha1.CLBBindingStateBound
	bd.GetStatus().PortBindings = []networkingv1alpha1.PortBindingStatus{
		{Pool: gonePool, ListenerId: "lis-1"},
	}

	got := r.checkPortPoolsReady(context.Background(), bd)
	e, ok := errors.Cause(got).(*portpool.ErrPoolNotFound)
	if !ok {
		t.Fatalf("want *ErrPoolNotFound for status-held pool, got %T: %v", got, got)
	}
	if e.Pool != gonePool {
		t.Fatalf("want pool %q, got %q", gonePool, e.Pool)
	}
}

// TestEnsureListenerKeepsBindingWhenPoolMissing 回归原 panic 栈
// portpool.go:IsPrecreateListenerEnabled <- clbbinding.go:ensureListener：
// 池缺失时不 panic、不返回 nil binding、不丢 ListenerId。Bound 与未绑定状态均覆盖。
func TestEnsureListenerKeepsBindingWhenPoolMissing(t *testing.T) {
	const poolName = "regression-deleted-pool"
	deleting := newDeletingPool(poolName)

	tests := []struct {
		name  string
		objs  []client.Object
		state networkingv1alpha1.CLBBindingState
		want  string
	}{
		{"Bound + 池已删除 → ErrPoolNotFound，保留 ListenerId", nil, networkingv1alpha1.CLBBindingStateBound, lifecyclePoolNotFound},
		{"未绑定 + 池已删除 → ErrPoolNotFound，不清理记录", nil, networkingv1alpha1.CLBBindingStateAllocated, lifecyclePoolNotFound},
		{"Bound + 池删除中 → ErrPortPoolNotAllocatable", []client.Object{deleting}, networkingv1alpha1.CLBBindingStateBound, lifecycleNotAllocatable},
		{"Bound + 池 CR 有效但缓存未就绪 → ErrPortPoolAllocatorNotReady", []client.Object{newActivePool(poolName)}, networkingv1alpha1.CLBBindingStateBound, lifecycleAllocatorNotReady},
	}
	portpool.Allocator.SetReady(true)
	t.Cleanup(func() { portpool.Allocator.SetReady(false) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			portpool.Allocator.RemovePool(poolName)
			t.Cleanup(func() { portpool.Allocator.RemovePool(poolName) })

			r := newTestBindingReconciler(t, tt.objs...)
			bd := clbbinding.NewCLBPodBinding()
			bd.Name = "binding-regression"
			bd.GetStatus().State = tt.state
			binding := &networkingv1alpha1.PortBindingStatus{
				Pool:             poolName,
				ListenerId:       "lis-must-keep",
				LoadbalancerId:   "lb-x",
				LoadbalancerPort: 30000,
				Region:           "ap-guangzhou",
				Protocol:         "TCP",
			}

			got, err := r.ensureListener(context.Background(), bd, binding)
			if err == nil {
				t.Fatal("expected a port pool lifecycle error")
			}
			if got == nil {
				t.Fatal("binding must be preserved (not dropped)")
			}
			if got.ListenerId != "lis-must-keep" {
				t.Fatalf("ListenerId must be preserved, got %q", got.ListenerId)
			}
			kind := ""
			switch c := errors.Cause(err); c {
			case portpool.ErrPortPoolNotAllocatable:
				kind = lifecycleNotAllocatable
			case ErrPortPoolAllocatorNotReady:
				kind = lifecycleAllocatorNotReady
			default:
				if e, ok := c.(*portpool.ErrPoolNotFound); ok {
					kind = lifecyclePoolNotFound
					if e.Pool != poolName {
						t.Fatalf("want pool %q, got %q", poolName, e.Pool)
					}
				}
			}
			if kind != tt.want {
				t.Fatalf("want %q, got %q (cause %v)", tt.want, kind, errors.Cause(err))
			}
		})
	}
}

type testRoundTripFunc func(*http.Request) (*http.Response, error)

func (f testRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testJSONHTTPResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func installTestCLBTransport(t *testing.T, region string, fn testRoundTripFunc) {
	t.Helper()
	cloudapi.Init("test-secret-id", "test-secret-key")
	c := clb.GetClient(region)
	c.WithHttpTransport(fn)
	t.Cleanup(func() {
		c.WithHttpTransport(cloudapi.NewHTTPTransport("clb"))
	})
}

// TestSyncPortPoolLifecycle 验证 sync 从真实的 Bound 状态迁移到目标生命周期状态，
// 持久化 Status.State 更新，且保留 PortBindings 与 ListenerId。
func TestSyncPortPoolLifecycle(t *testing.T) {
	const poolName = "sync-lifecycle-pool"
	deleting := newDeletingPool(poolName)

	tests := []struct {
		name        string
		objs        []client.Object
		initState   networkingv1alpha1.CLBBindingState
		wantState   networkingv1alpha1.CLBBindingState
		wantRequeue time.Duration
		wantEvent   string
	}{
		{
			name:      "Bound + 池已删除 → 迁移到 PortPoolNotFound，保留 ListenerId 并发出 PoolNotFound 事件",
			initState: networkingv1alpha1.CLBBindingStateBound,
			wantState: networkingv1alpha1.CLBBindingStatePortPoolNotFound,
			wantEvent: "PoolNotFound",
		},
		{
			name:      "Bound + 池删除中 → 迁移到 PortPoolNotAllocatable，保留 ListenerId",
			objs:      []client.Object{deleting},
			initState: networkingv1alpha1.CLBBindingStateBound,
			wantState: networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable,
		},
		{
			name:        "Bound + 池 CR Active 但分配器未初始化 → 等待就绪重试，不改状态、保留 ListenerId",
			objs:        []client.Object{newActivePool(poolName)},
			initState:   networkingv1alpha1.CLBBindingStateBound,
			wantState:   networkingv1alpha1.CLBBindingStateBound,
			wantRequeue: time.Second,
		},
	}
	portpool.Allocator.SetReady(true)
	t.Cleanup(func() { portpool.Allocator.SetReady(false) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			portpool.Allocator.RemovePool(poolName)
			t.Cleanup(func() { portpool.Allocator.RemovePool(poolName) })

			pb := &networkingv1alpha1.CLBPodBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding-sync-test", Namespace: "default"},
				Spec: networkingv1alpha1.CLBBindingSpec{
					Ports: []networkingv1alpha1.PortEntry{{Port: 8080, Protocol: "TCP", Pools: []string{poolName}}},
				},
				Status: networkingv1alpha1.CLBBindingStatus{
					State: tt.initState,
					PortBindings: []networkingv1alpha1.PortBindingStatus{
						{Pool: poolName, LoadbalancerId: "lb-1", LoadbalancerPort: 30000, Protocol: "TCP", ListenerId: "lis-must-keep"},
					},
				},
			}
			scheme := runtime.NewScheme()
			if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatalf("AddToScheme: %v", err)
			}
			allObjs := append([]client.Object{pb}, tt.objs...)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pb).WithObjects(allObjs...).Build()
			recorder := record.NewFakeRecorder(16)
			r := &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
				Client:   c,
				Scheme:   scheme,
				Recorder: recorder,
			}

			result, err := r.sync(context.Background(), clbbinding.WrapCLBPodBinding(pb))
			if err != nil {
				t.Fatalf("sync should not return a hard error for pool lifecycle, got %v", err)
			}
			if result.RequeueAfter != tt.wantRequeue {
				t.Fatalf("want RequeueAfter %v, got %v", tt.wantRequeue, result.RequeueAfter)
			}

			persisted := &networkingv1alpha1.CLBPodBinding{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(pb), persisted); err != nil {
				t.Fatalf("Get persisted CLBPodBinding: %v", err)
			}
			if persisted.Status.State != tt.wantState {
				t.Fatalf("want persisted state %q, got %q", tt.wantState, persisted.Status.State)
			}
			if len(persisted.Status.PortBindings) != 1 || persisted.Status.PortBindings[0].ListenerId != "lis-must-keep" {
				t.Fatalf("PortBindings/ListenerId must be preserved, got %+v", persisted.Status.PortBindings)
			}
			if tt.wantEvent != "" {
				select {
				case ev := <-recorder.Events:
					if !strings.Contains(ev, tt.wantEvent) {
						t.Fatalf("want event containing %q, got %q", tt.wantEvent, ev)
					}
				default:
					t.Fatalf("expected event %q, got none", tt.wantEvent)
				}
			}
		})
	}
}

// TestSyncNodeBindingPortPoolLifecycle 验证 CLBNodeBinding 在池已删/删除中时不 panic、
// 正确迁移持久化状态并保留 ListenerId。
func TestSyncNodeBindingPortPoolLifecycle(t *testing.T) {
	const poolName = "node-sync-lifecycle-pool"
	deleting := newDeletingPool(poolName)

	tests := []struct {
		name      string
		objs      []client.Object
		wantState networkingv1alpha1.CLBBindingState
	}{
		{"NodeBinding + 池已删除 → PortPoolNotFound", nil, networkingv1alpha1.CLBBindingStatePortPoolNotFound},
		{"NodeBinding + 池删除中 → PortPoolNotAllocatable", []client.Object{deleting}, networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			portpool.Allocator.RemovePool(poolName)
			t.Cleanup(func() { portpool.Allocator.RemovePool(poolName) })

			nb := &networkingv1alpha1.CLBNodeBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "node-binding-sync-test"},
				Spec: networkingv1alpha1.CLBBindingSpec{
					Ports: []networkingv1alpha1.PortEntry{{Port: 9000, Protocol: "UDP", Pools: []string{poolName}}},
				},
				Status: networkingv1alpha1.CLBBindingStatus{
					State: networkingv1alpha1.CLBBindingStateBound,
					PortBindings: []networkingv1alpha1.PortBindingStatus{
						{Pool: poolName, LoadbalancerId: "lb-node", LoadbalancerPort: 31000, Protocol: "UDP", ListenerId: "lis-node-keep"},
					},
				},
			}
			scheme := runtime.NewScheme()
			if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatalf("AddToScheme: %v", err)
			}
			allObjs := append([]client.Object{nb}, tt.objs...)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nb).WithObjects(allObjs...).Build()
			r := &CLBBindingReconciler[*clbbinding.CLBNodeBinding]{
				Client:   c,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(16),
			}

			if _, err := r.sync(context.Background(), clbbinding.WrapCLBNodeBinding(nb)); err != nil {
				t.Fatalf("sync returned unexpected error: %v", err)
			}
			persisted := &networkingv1alpha1.CLBNodeBinding{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(nb), persisted); err != nil {
				t.Fatalf("Get persisted CLBNodeBinding: %v", err)
			}
			if persisted.Status.State != tt.wantState {
				t.Fatalf("want persisted state %q, got %q", tt.wantState, persisted.Status.State)
			}
			if len(persisted.Status.PortBindings) != 1 || persisted.Status.PortBindings[0].ListenerId != "lis-node-keep" {
				t.Fatalf("PortBindings/ListenerId must be preserved, got %+v", persisted.Status.PortBindings)
			}
		})
	}
}

// TestCleanupBindingWithoutPoolMetadata 验证显式解绑/删除 CLBBinding 时的池元数据保护：
// - 池 CR 已删且原 ListenerId 仍在 CLB 上：不得猜测动态模式删除监听器，保留 finalizer 并打事件；
// - 池 CR 已删且原 ListenerId 已不存在：可安全完成清理；
// - 池 CR 已删且无 ListenerId：不得按端口回查并误删复用监听器，保留 finalizer 并打事件；
// - 池 CR 仍在（删除中）且启用预创建：读取 CR 配置仅解绑后端，不删监听器。
func TestCleanupBindingWithoutPoolMetadata(t *testing.T) {
	const region = "ap-test-cleanup-meta"
	const poolName = "cleanup-meta-pool"
	const lbId = "lb-cleanup-meta"

	newCleanupReconciler := func(t *testing.T, pb *networkingv1alpha1.CLBPodBinding, extraObjs ...client.Object) (*CLBBindingReconciler[*clbbinding.CLBPodBinding], *record.FakeRecorder) {
		t.Helper()
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = networkingv1alpha1.AddToScheme(scheme)
		objs := append([]client.Object{pb}, extraObjs...)
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pb).WithObjects(objs...).Build()
		rec := record.NewFakeRecorder(16)
		return &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
			Client:   c,
			Scheme:   scheme,
			Recorder: rec,
		}, rec
	}

	t.Run("池已删且原ListenerId仍在_不删监听器且保留finalizer", func(t *testing.T) {
		portpool.Allocator.RemovePool(poolName)
		clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})

		var mu sync.Mutex
		var deleteCalls []string
		installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("X-TC-Action")
			switch action {
			case "DescribeListeners":
				return testJSONHTTPResponse(`{"Response":{"TotalCount":1,"Listeners":[{"ListenerId":"lbl-still-exists","Port":30000,"Protocol":"TCP","ListenerName":"TKE-LISTENER"}],"RequestId":"req-desc"}}`), nil
			case "DeleteListener", "DeleteLoadBalancerListeners":
				mu.Lock()
				deleteCalls = append(deleteCalls, action)
				mu.Unlock()
				return testJSONHTTPResponse(`{"Response":{"RequestId":"req-del"}}`), nil
			default:
				return testJSONHTTPResponse(`{"Response":{"RequestId":"req-other"}}`), nil
			}
		})

		pb := &networkingv1alpha1.CLBPodBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-still-exists", Namespace: "default", Finalizers: []string{"test/fin"}},
			Status: networkingv1alpha1.CLBBindingStatus{
				State: networkingv1alpha1.CLBBindingStatePortPoolNotFound,
				PortBindings: []networkingv1alpha1.PortBindingStatus{
					{Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 30000, Protocol: "TCP", ListenerId: "lbl-still-exists"},
				},
			},
		}
		r, rec := newCleanupReconciler(t, pb)

		_, err := r.cleanup(context.Background(), clbbinding.WrapCLBPodBinding(pb))
		if err == nil {
			t.Fatal("expected diagnosable error when pool metadata is missing and listener still exists")
		}
		mu.Lock()
		if len(deleteCalls) > 0 {
			t.Fatalf("must not call delete API when pool metadata is missing, got %v", deleteCalls)
		}
		mu.Unlock()
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "PoolMetadataMissing") {
				t.Fatalf("want PoolMetadataMissing event, got %q", ev)
			}
		default:
			t.Fatal("expected PoolMetadataMissing event, got none")
		}
	})

	t.Run("池已删且原ListenerId已被池级清理_允许完成清理", func(t *testing.T) {
		portpool.Allocator.RemovePool(poolName)
		clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})

		var mu sync.Mutex
		var deleteCalls []string
		installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("X-TC-Action")
			switch action {
			case "DescribeListeners":
				return testJSONHTTPResponse(`{"Response":{"TotalCount":0,"Listeners":[],"RequestId":"req-desc"}}`), nil
			case "DeleteListener", "DeleteLoadBalancerListeners":
				mu.Lock()
				deleteCalls = append(deleteCalls, action)
				mu.Unlock()
				return testJSONHTTPResponse(`{"Response":{"RequestId":"req-del"}}`), nil
			default:
				return testJSONHTTPResponse(`{"Response":{"RequestId":"req-other"}}`), nil
			}
		})

		pb := &networkingv1alpha1.CLBPodBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-already-gone", Namespace: "default", Finalizers: []string{"test/fin"}},
			Status: networkingv1alpha1.CLBBindingStatus{
				State: networkingv1alpha1.CLBBindingStatePortPoolNotFound,
				PortBindings: []networkingv1alpha1.PortBindingStatus{
					{Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 30000, Protocol: "TCP", ListenerId: "lbl-already-deleted"},
				},
			},
		}
		r, _ := newCleanupReconciler(t, pb)

		if _, err := r.cleanup(context.Background(), clbbinding.WrapCLBPodBinding(pb)); err != nil {
			t.Fatalf("cleanup should succeed when listener is already removed, got %v", err)
		}
		mu.Lock()
		if len(deleteCalls) > 0 {
			t.Fatalf("must not call delete API when listener is already gone, got %v", deleteCalls)
		}
		mu.Unlock()
	})

	t.Run("池已删且无ListenerId_不按端口回查删除并保留finalizer", func(t *testing.T) {
		portpool.Allocator.RemovePool(poolName)
		clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})

		var mu sync.Mutex
		var actions []string
		installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("X-TC-Action")
			mu.Lock()
			actions = append(actions, action)
			mu.Unlock()
			return testJSONHTTPResponse(`{"Response":{"TotalCount":1,"Listeners":[{"ListenerId":"lbl-reused","Port":30000,"Protocol":"TCP","ListenerName":"TKE-LISTENER"}],"RequestId":"req-desc"}}`), nil
		})

		pb := &networkingv1alpha1.CLBPodBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-no-lid", Namespace: "default", Finalizers: []string{"test/fin"}},
			Status: networkingv1alpha1.CLBBindingStatus{
				State: networkingv1alpha1.CLBBindingStatePortPoolNotFound,
				PortBindings: []networkingv1alpha1.PortBindingStatus{
					{Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 30000, Protocol: "TCP", ListenerId: ""},
				},
			},
		}
		r, rec := newCleanupReconciler(t, pb)

		if _, err := r.cleanup(context.Background(), clbbinding.WrapCLBPodBinding(pb)); err == nil {
			t.Fatal("expected error when pool metadata is missing and listenerId is empty")
		}
		mu.Lock()
		if len(actions) > 0 {
			t.Fatalf("must not query or delete by port when listenerId is empty, got actions %v", actions)
		}
		mu.Unlock()
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "PoolMetadataMissing") {
				t.Fatalf("want PoolMetadataMissing event, got %q", ev)
			}
		default:
			t.Fatal("expected PoolMetadataMissing event, got none")
		}
	})

	t.Run("池删除中但CR仍在且为预创建模式_仅解绑后端不删监听器", func(t *testing.T) {
		portpool.Allocator.RemovePool(poolName)
		clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})

		var mu sync.Mutex
		var deleteCalls []string
		installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("X-TC-Action")
			switch action {
			case "DescribeTargets":
				return testJSONHTTPResponse(`{"Response":{"Listeners":[],"RequestId":"req-targets"}}`), nil
			case "DeleteListener", "DeleteLoadBalancerListeners":
				mu.Lock()
				deleteCalls = append(deleteCalls, action)
				mu.Unlock()
				return testJSONHTTPResponse(`{"Response":{"RequestId":"req-del"}}`), nil
			default:
				return testJSONHTTPResponse(`{"Response":{"RequestId":"req-other"}}`), nil
			}
		})

		precreatePool := newDeletingPool(poolName)
		precreatePool.Spec.ListenerPrecreate = &networkingv1alpha1.ListenerPrecreateConfig{
			Enabled: true,
			TCP:     util.GetPtr(uint16(10)),
		}
		pb := &networkingv1alpha1.CLBPodBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-precreate-deleting", Namespace: "default", Finalizers: []string{"test/fin"}},
			Status: networkingv1alpha1.CLBBindingStatus{
				State: networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable,
				PortBindings: []networkingv1alpha1.PortBindingStatus{
					{Pool: poolName, Region: region, LoadbalancerId: lbId, LoadbalancerPort: 30000, Protocol: "TCP", ListenerId: "lbl-precreated"},
				},
			},
		}
		r, _ := newCleanupReconciler(t, pb, precreatePool)

		if _, err := r.cleanup(context.Background(), clbbinding.WrapCLBPodBinding(pb)); err != nil {
			t.Fatalf("cleanup for deleting precreate pool should succeed, got %v", err)
		}
		mu.Lock()
		if len(deleteCalls) > 0 {
			t.Fatalf("must not delete precreated listener when pool CR specifies ListenerPrecreate.Enabled=true, got %v", deleteCalls)
		}
		mu.Unlock()
	})
}

// TestConcurrentPoolDeletionWaitsForInFlightEnsureListener 验证按池停用/排空保护：
// 1. ensureListener 在持有池操作许可期间触发 CLBPortPoolReconciler.cleanup；
// 2. cleanup 的 RemovePool 会等待在途 ensureListener 完成 CreateListener 后再执行 cleanupExistedLBListeners；
// 3. cleanupExistedLBListeners 看到并清理了该新建监听器，不会在删池完成后残留孤儿监听器；
// 4. 删池完成后再次调用 ensureListener 会被拒绝，不再发起 CreateListener。
func TestConcurrentPoolDeletionWaitsForInFlightEnsureListener(t *testing.T) {
	const region = "ap-test-concurrent"
	const poolName = "concurrent-drain-pool"
	const lbId = "lb-concurrent-drain"

	portpool.Allocator.RemovePool(poolName)
	clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})

	poolObj := &networkingv1alpha1.CLBPortPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
		Spec: networkingv1alpha1.CLBPortPoolSpec{
			Region:                  util.GetPtr(region),
			StartPort:               30000,
			EndPort:                 util.GetPtr(uint16(30010)),
			ExsistedLoadBalancerIDs: []string{lbId},
		},
		Status: networkingv1alpha1.CLBPortPoolStatus{
			State: networkingv1alpha1.CLBPortPoolStateActive,
			LoadbalancerStatuses: []networkingv1alpha1.LoadBalancerStatus{
				{LoadbalancerID: lbId, AutoCreated: util.GetPtr(false), State: networkingv1alpha1.LoadBalancerStateRunning},
			},
		},
	}
	portpool.Allocator.EnsurePool(poolObj)
	_ = portpool.Allocator.EnsureLbIds(poolName, []portpool.LBKey{portpool.NewLBKey(lbId, region)})
	t.Cleanup(func() {
		portpool.Allocator.RemovePool(poolName)
		clb.DeleteListenerCache(clb.LBKey{Region: region, LbId: lbId})
	})

	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var once sync.Once

	var mu sync.Mutex
	listenersOnCLB := map[string]int64{}
	var deletedIDs []string
	createCount := 0

	installTestCLBTransport(t, region, func(req *http.Request) (*http.Response, error) {
		action := req.Header.Get("X-TC-Action")
		raw, _ := io.ReadAll(req.Body)
		switch action {
		case "DescribeLoadBalancers":
			first := false
			once.Do(func() { first = true })
			if first {
				close(inFlightEntered)
				<-releaseInFlight
			}
			return testJSONHTTPResponse(`{"Response":{"TotalCount":1,"LoadBalancerSet":[{"LoadBalancerId":"lb-concurrent-drain","LoadBalancerName":"conc-lb","AddressIPVersion":"IPV4"}],"RequestId":"req-dlb"}}`), nil
		case "CreateListener":
			mu.Lock()
			createCount++
			listenersOnCLB["lbl-inflight-30005"] = 30005
			mu.Unlock()
			return testJSONHTTPResponse(`{"Response":{"ListenerIds":["lbl-inflight-30005"],"RequestId":"req-create"}}`), nil
		case "DescribeListeners":
			mu.Lock()
			list := make([]map[string]any, 0, len(listenersOnCLB))
			for id, port := range listenersOnCLB {
				list = append(list, map[string]any{
					"ListenerId":   id,
					"Port":         port,
					"Protocol":     "TCP",
					"ListenerName": clb.TkeListenerName,
				})
			}
			mu.Unlock()
			respBody, _ := json.Marshal(map[string]any{
				"Response": map[string]any{
					"TotalCount": len(list),
					"Listeners":  list,
					"RequestId":  "req-desc",
				},
			})
			return testJSONHTTPResponse(string(respBody)), nil
		case "DeleteListener":
			var payload struct {
				ListenerId string `json:"ListenerId"`
			}
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			delete(listenersOnCLB, payload.ListenerId)
			deletedIDs = append(deletedIDs, payload.ListenerId)
			mu.Unlock()
			return testJSONHTTPResponse(`{"Response":{"RequestId":"req-del"}}`), nil
		case "DescribeTaskStatus":
			return testJSONHTTPResponse(`{"Response":{"Status":0,"RequestId":"req-task"}}`), nil
		default:
			return testJSONHTTPResponse(`{"Response":{"RequestId":"req-other"}}`), nil
		}
	})

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = networkingv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(poolObj).WithObjects(poolObj).Build()

	bindingReconciler := &CLBBindingReconciler[*clbbinding.CLBPodBinding]{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(16),
	}
	poolReconciler := &CLBPortPoolReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(16),
	}

	bd := clbbinding.NewCLBPodBinding()
	bd.Name = "bd-concurrent-drain"
	bd.GetStatus().State = networkingv1alpha1.CLBBindingStateAllocated
	binding := &networkingv1alpha1.PortBindingStatus{
		Pool:             poolName,
		Region:           region,
		LoadbalancerId:   lbId,
		LoadbalancerPort: 30005,
		Protocol:         "TCP",
	}

	// 1. 启动在途 ensureListener 并暂停在云 API 调用中
	ensureDone := make(chan struct{})
	go func() {
		defer close(ensureDone)
		_, _ = bindingReconciler.ensureListener(context.Background(), bd, binding)
	}()

	select {
	case <-inFlightEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight ensureListener")
	}

	// 2. 启动并发删池 cleanup：它必须阻塞等待在途 ensureListener 结束，不能提前返回
	cleanupDone := make(chan error, 1)
	go func() {
		_, err := poolReconciler.cleanup(context.Background(), poolObj)
		cleanupDone <- err
	}()

	select {
	case err := <-cleanupDone:
		t.Fatalf("pool cleanup must wait for in-flight ensureListener before completing, but returned early (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
		// 预期：cleanup 正在等待在途操作结束
	}

	// 3. 放行在途 ensureListener，双方均应顺利结束，且新建的监听器被 cleanup 清理干净
	close(releaseInFlight)
	select {
	case <-ensureDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ensureListener")
	}
	select {
	case err := <-cleanupDone:
		if err != nil {
			t.Fatalf("pool cleanup failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for pool cleanup")
	}

	mu.Lock()
	remaining := len(listenersOnCLB)
	gotDeleted := append([]string(nil), deletedIDs...)
	countBeforeSecondCall := createCount
	mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 orphan listeners after pool cleanup, remaining=%d deleted=%v", remaining, gotDeleted)
	}
	if len(gotDeleted) != 1 || gotDeleted[0] != "lbl-inflight-30005" {
		t.Fatalf("expected cleanup to delete in-flight listener lbl-inflight-30005, got %v", gotDeleted)
	}

	// 4. 删池完成后再次调用 ensureListener 必须被拒绝且不发起新的 CreateListener
	if _, err := bindingReconciler.ensureListener(context.Background(), bd, binding); err == nil {
		t.Fatal("expected ensureListener after pool removal to return lifecycle error")
	}
	mu.Lock()
	if createCount != countBeforeSecondCall {
		t.Fatalf("must not call CreateListener after pool removal (before=%d after=%d)", countBeforeSecondCall, createCount)
	}
	mu.Unlock()
}
