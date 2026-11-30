package controller

import (
	"context"
	"testing"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/multierr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/clbbinding"
	"github.com/tkestack/tke-extend-network-controller/internal/portpool"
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
		{"CR Pending → 不可分配", []client.Object{pending}, true, lifecycleNotAllocatable},
		{"CR Active 且分配器已就绪 → 允许", []client.Object{newActivePool(poolName)}, true, lifecycleOK},
	}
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

// TestSyncPortPoolLifecycle 验证 sync 把生命周期错误映射到对应状态/重试，
// 且不返回错误、不误写 Bound/Failed 状态。
func TestSyncPortPoolLifecycle(t *testing.T) {
	const poolName = "sync-lifecycle-pool"
	deleting := newDeletingPool(poolName)

	tests := []struct {
		name        string
		objs        []client.Object
		state       networkingv1alpha1.CLBBindingState
		wantState   networkingv1alpha1.CLBBindingState
		wantRequeue time.Duration
	}{
		{
			name:      "池已删除 → PortPoolNotFound 状态，不返回错误",
			state:     networkingv1alpha1.CLBBindingStatePortPoolNotFound,
			wantState: networkingv1alpha1.CLBBindingStatePortPoolNotFound,
		},
		{
			name:      "池删除中 → PortPoolNotAllocatable 状态",
			objs:      []client.Object{deleting},
			state:     networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable,
			wantState: networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable,
		},
		{
			name:        "池 CR 有效但分配器未初始化 → 等待就绪重试，不改状态",
			objs:        []client.Object{newActivePool(poolName)},
			state:       networkingv1alpha1.CLBBindingStatePending,
			wantState:   networkingv1alpha1.CLBBindingStatePending,
			wantRequeue: time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			portpool.Allocator.RemovePool(poolName)
			t.Cleanup(func() { portpool.Allocator.RemovePool(poolName) })

			r := newTestBindingReconciler(t, tt.objs...)
			bd := clbbinding.NewCLBPodBinding()
			bd.Name = "binding-sync-test"
			bd.Namespace = "default"
			*bd.GetSpec() = networkingv1alpha1.CLBBindingSpec{
				Ports: []networkingv1alpha1.PortEntry{{Port: 8080, Protocol: "TCP", Pools: []string{poolName}}},
			}
			bd.GetStatus().State = tt.state

			result, err := r.sync(context.Background(), bd)
			if err != nil {
				t.Fatalf("sync should not return a hard error for pool lifecycle, got %v", err)
			}
			if bd.GetStatus().State != tt.wantState {
				t.Fatalf("want state %q, got %q", tt.wantState, bd.GetStatus().State)
			}
			if result.RequeueAfter != tt.wantRequeue {
				t.Fatalf("want RequeueAfter %v, got %v", tt.wantRequeue, result.RequeueAfter)
			}
		})
	}
}
