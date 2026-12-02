package portpool

import (
	"testing"

	"github.com/pkg/errors"
	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type allocatableWant int

const (
	wantOK allocatableWant = iota
	wantNotAllocatable
	wantPoolNotFound
	wantRawError
)

// TestCheckPortPoolAllocatable 覆盖「先判 err 再读 Status」的修复及池生命周期分支：
// 查询失败时 cpp 可能为 nil，直接读 Status 会 panic 或把错误误判为池不可分配。
func TestCheckPortPoolAllocatable(t *testing.T) {
	const poolName = "pool-a"
	now := metav1.Now()
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "networking.cloud.tencent.com", Resource: "clbportpools"}, poolName)
	apiErr := errors.New("api unavailable")

	activePool := func() *networkingv1alpha1.CLBPortPool {
		return &networkingv1alpha1.CLBPortPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName},
			Status:     networkingv1alpha1.CLBPortPoolStatus{State: networkingv1alpha1.CLBPortPoolStateActive},
		}
	}
	deletingTimestampPool := func() *networkingv1alpha1.CLBPortPool {
		p := activePool()
		p.DeletionTimestamp = &now
		return p
	}
	statePool := func(state networkingv1alpha1.CLBPortPoolState) *networkingv1alpha1.CLBPortPool {
		p := activePool()
		p.Status.State = state
		return p
	}

	tests := []struct {
		name    string
		cpp     *networkingv1alpha1.CLBPortPool
		err     error
		want    allocatableWant
		wantRaw error
	}{
		{"查询成功且 Active → 允许分配", activePool(), nil, wantOK, nil},
		{"NotFound 转成带池名的 ErrPoolNotFound（cpp 为 nil，不读 Status）", nil, notFound, wantPoolNotFound, nil},
		{"非 NotFound 的 API 错误原样返回（cpp 为 nil）", nil, apiErr, wantRawError, apiErr},
		{"cpp 有效但查询仍返回错误时，错误优先于 Status", activePool(), apiErr, wantRawError, apiErr},
		{"cpp 为 nil 且 err 为 nil → ErrPoolNotFound", nil, nil, wantPoolNotFound, nil},
		{"DeletionTimestamp 非空 → 不可分配（优先于 Active）", deletingTimestampPool(), nil, wantNotAllocatable, nil},
		{"State=Deleting → 不可分配", statePool(networkingv1alpha1.CLBPortPoolStateDeleting), nil, wantNotAllocatable, nil},
		{"State=Pending → 不可分配", statePool(networkingv1alpha1.CLBPortPoolStatePending), nil, wantNotAllocatable, nil},
		{"State=Scaling → 不可分配", statePool(networkingv1alpha1.CLBPortPoolStateScaling), nil, wantNotAllocatable, nil},
		{"State 为空 → 不可分配", statePool(""), nil, wantNotAllocatable, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkPortPoolAllocatable(tt.cpp, tt.err, poolName)
			switch tt.want {
			case wantOK:
				if got != nil {
					t.Fatalf("want nil, got %v", got)
				}
			case wantNotAllocatable:
				if errors.Cause(got) != ErrPortPoolNotAllocatable {
					t.Fatalf("want ErrPortPoolNotAllocatable, got %v", got)
				}
			case wantPoolNotFound:
				e, ok := errors.Cause(got).(*ErrPoolNotFound)
				if !ok {
					t.Fatalf("want *ErrPoolNotFound, got %T: %v", got, got)
				}
				if e.Pool != poolName {
					t.Fatalf("want pool %q, got %q", poolName, e.Pool)
				}
			case wantRawError:
				if errors.Cause(got) != tt.wantRaw {
					t.Fatalf("want raw error %v, got %v", tt.wantRaw, got)
				}
			}
		})
	}
}
