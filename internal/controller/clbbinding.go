package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"

	"github.com/go-logr/logr"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"go.uber.org/multierr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/pkg/errors"
	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/clbbinding"
	"github.com/tkestack/tke-extend-network-controller/internal/portpool"
	"github.com/tkestack/tke-extend-network-controller/pkg/clb"
	"github.com/tkestack/tke-extend-network-controller/pkg/clusterinfo"
	"github.com/tkestack/tke-extend-network-controller/pkg/kube"
	"github.com/tkestack/tke-extend-network-controller/pkg/util"
	corev1 "k8s.io/api/core/v1"
)

type CLBBindingReconciler[T clbbinding.CLBBinding] struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

type portKey struct {
	Port     uint16
	Protocol string
	Pool     string
}

// bindingResyncInterval 是已 Bound 绑定的周期性校验间隔。
// 监听器被误删、后端被改成其它 Pod、端口被重复分配等漂移状态不会产生
// Kubernetes 事件，只能靠定期重新对账发现并纠正。
const bindingResyncInterval = 10 * time.Minute

// conflictCooldown 是端口因冲突让出后的冷却时间。让出方在这段时间内不会再
// 选中同一端口，避免两个绑定反复抢占同一个监听器。
const conflictCooldown = time.Minute

var (
	// ErrPortNotOwned 表示 binding status 中记录的端口已不属于本对象。
	ErrPortNotOwned = errors.New("port is not owned by this binding")
	// ErrOtherTargetBound 表示监听器上已有其它绑定注册的真实后端，本绑定应让出端口。
	ErrOtherTargetBound = errors.New("listener is bound to another backend")
)

// bindingHolder 返回本绑定的分配持有者身份。使用 UID 区分同名对象的不同代。
func bindingHolder(bd clbbinding.CLBBinding) portpool.Holder {
	obj := bd.GetObject()
	return portpool.Holder{
		UID:       obj.GetUID(),
		Kind:      bd.GetType(),
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
	}
}

// verifyPortOwnership 确认 binding 记录中的端口当前仍由本对象持有。
// 用于拦截「同名对象重建后旧记录残留」「对账冲突中的落败方」以及
// 历史上重复分配遗留的错误绑定。
func (r *CLBBindingReconciler[T]) verifyPortOwnership(bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus) bool {
	owner, held := portpool.Allocator.HolderOf(
		binding.Pool,
		portpool.NewLBKeyFromBinding(binding),
		portpool.NewProtocolPortFromBinding(binding),
	)
	return held && owner.SameOwner(bindingHolder(bd))
}

// releaseOwnPort 在确认本对象是持有者时释放端口记录；不是持有者时什么也不做。
func (r *CLBBindingReconciler[T]) releaseOwnPort(bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus) {
	portpool.Allocator.Release(
		binding.Pool,
		portpool.NewLBKeyFromBinding(binding),
		portpool.NewProtocolPortFromBinding(binding),
		bindingHolder(bd),
	)
}

func (r *CLBBindingReconciler[T]) sync(ctx context.Context, bd T) (result ctrl.Result, err error) {
	spec := bd.GetSpec()
	if spec.Disabled != nil && *spec.Disabled {
		if err := r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStateDisabled); err != nil {
			return result, errors.WithStack(err)
		}
		if err := r.ensureUnbound(ctx, bd); err != nil {
			return result, errors.WithStack(err)
		}
		return
	}
	status := bd.GetStatus()
	// 确保 State 不为空
	if status.State == "" {
		status.State = networkingv1alpha1.CLBBindingStatePending
		if err = r.Status().Update(ctx, bd.GetObject()); err != nil {
			return result, errors.WithStack(err)
		}
	}
	// 确保所有端口都已分配且绑定 obj
	if err := r.ensureCLBBinding(ctx, bd); err != nil {
		// 池生命周期错误可能来自多个 binding 子 goroutine 聚合出的 multierr，
		// errors.Cause 看不到内部单项，逐项识别后再走下面的状态映射，避免被当成
		// 普通失败写回 Bound / Failed 状态。
		if lifecycleErr := portPoolLifecycleCause(err); lifecycleErr != nil {
			err = lifecycleErr
		}
		errCause := errors.Cause(err)
		switch errCause {
		case ErrLBNotFoundInPool: // lb 不存在于端口池中，通常是 lb 扩容了但还未将 lb 信息写入端口池的 status 中，重新入队重试
			log.FromContext(ctx).Info("lb info not found in pool yet, will retry", "err", err)
			result.RequeueAfter = 20 * time.Microsecond
			return result, nil
		case portpool.ErrPortPoolNotAllocatable: // 端口池不可用
			if err := r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable); err != nil {
				return result, errors.WithStack(err)
			}
			return result, nil
		case ErrPortPoolAllocatorNotReady: // 池 CR 有效但分配器缓存尚未初始化，保留记录，等待就绪通知后的重试
			log.FromContext(ctx).Info("port pool allocator not ready yet, will retry", "err", err)
			result.RequeueAfter = time.Second
			return result, nil
		case portpool.ErrNoPortAvailable: // 端口不足
			r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "NoPortAvailable", "no port available in port pool, please add clb to port pool")
			if err := r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStateNoPortAvailable); err != nil {
				return result, errors.WithStack(err)
			}
			return result, nil
		}
		// 分配端口时发现端口池不在分配器缓存中
		if e, ok := errCause.(*portpool.ErrPoolNotFound); ok {
			// 看是否有这个端口池对象
			poolName := e.Pool
			pp := &networkingv1alpha1.CLBPortPool{}
			if err := r.Client.Get(ctx, client.ObjectKey{Name: poolName}, pp); err != nil {
				if apierrors.IsNotFound(err) { // 端口池确实不存在，更新状态和 event
					r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeWarning, "PoolNotFound", "port pool %q not found, please check the port pool name", poolName)
					if err := r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStatePortPoolNotFound); err != nil {
						return result, errors.WithStack(err)
					}
					return result, nil
				}
				return result, errors.WithStack(err)
			} else {
				// 端口池 CR 仍在，但正在删除或尚不可分配：转成 PortPoolNotAllocatable，避免高频重试
				if !pp.DeletionTimestamp.IsZero() || pp.Status.State != networkingv1alpha1.CLBPortPoolStateActive {
					if err := r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable); err != nil {
						return result, errors.WithStack(err)
					}
					return result, nil
				}
				// 端口池存在且 Active，但还没更新到分配器缓存，等待端口池就绪后重试
				log.FromContext(ctx).Info("pool found but not exist in pool allocator yet, will retry", "pool", poolName)
				result.RequeueAfter = time.Second
				return result, nil
			}
		}
		// 如果是被云 API 限流（默认每秒 20 qps 限制），1s 后重新入队
		if clb.IsRequestLimitExceededError(errCause) {
			result.RequeueAfter = time.Second
			log.FromContext(ctx).Info("requeue due to clb api request limit exceeded when reconciling", "err", err)
			return result, nil
		}

		if !apierrors.IsConflict(errCause) { // 其它非资源冲突的错误，将错误记录到 event 和状态中方便排障
			r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "SyncFailed", errCause.Error())
			if status.State != networkingv1alpha1.CLBBindingStateFailed {
				status.State = networkingv1alpha1.CLBBindingStateFailed
				status.Message = errCause.Error()
				if err := r.Status().Update(ctx, bd.GetObject()); err != nil {
					return result, errors.WithStack(err)
				}
			}
			// lb 已不存在，没必要重新入队对账，不返回错误，保持 Failed 状态即可。
			if clb.IsLbIdNotFoundError(errCause) {
				log.FromContext(ctx).Info("lbId not found, ignore")
				return result, nil
			}
		}
		// 其它错误
		return result, errors.WithStack(err)
	}
	// 已 Bound 的绑定定期重新对账：监听器被误删、后端指向其它 Pod、端口归属
	// 变化都不会产生集群事件，只能靠周期对账发现并纠正。
	if bd.GetStatus().State == networkingv1alpha1.CLBBindingStateBound {
		result.RequeueAfter = bindingResyncInterval
	}
	return result, nil
}

func (r *CLBBindingReconciler[T]) ensureUnbound(ctx context.Context, bd clbbinding.CLBBinding) error {
	for _, binding := range bd.GetStatus().PortBindings {
		lisId := binding.ListenerId
		if lisId == "" {
			continue
		}
		// TODO: 改成并发
		if err := clb.DeregisterAllTargetsTryBatch(ctx, binding.Region, binding.LoadbalancerId, lisId); err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

// portPoolLifecycleCause 从可能经过 errors.WithStack / multierr 多层包裹的错误里
// 逐项识别池生命周期错误并返回对应哨兵，供 sync 映射到状态/重试。
func portPoolLifecycleCause(err error) error {
	if err == nil {
		return nil
	}
	root := errors.Cause(err) // 剥掉所有 errors.WithStack 外层
	errs := multierr.Errors(root)
	if len(errs) == 0 {
		errs = []error{root}
	}
	for _, e := range errs {
		cause := errors.Cause(e)
		switch cause {
		case portpool.ErrPortPoolNotAllocatable, ErrPortPoolAllocatorNotReady:
			return cause
		default:
			if _, ok := cause.(*portpool.ErrPoolNotFound); ok {
				return cause
			}
		}
	}
	return nil
}

// checkPortPoolReady 在绑定对账前确认引用的端口池处于可用状态，区分四种情况：
// CR 已删除（NotFound）、CR 删除中 / Deleting、CR 有效但分配器缓存尚未初始化、
// CR 存在但尚不可分配。池不可用时返回可识别错误，由 sync 映射到对应状态 / 重试，
// 调用方据此停止正常分配/对账，不清理 PortBindings 和 ListenerId。
func (r *CLBBindingReconciler[T]) checkPortPoolReady(ctx context.Context, poolName string) error {
	cpp := &networkingv1alpha1.CLBPortPool{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: poolName}, cpp); err != nil {
		if apierrors.IsNotFound(err) {
			return &portpool.ErrPoolNotFound{Pool: poolName}
		}
		return errors.WithStack(err) // 非 NotFound 的 API 错误原样返回，不推断为已删除
	}
	if !cpp.DeletionTimestamp.IsZero() || cpp.Status.State == networkingv1alpha1.CLBPortPoolStateDeleting {
		return portpool.ErrPortPoolNotAllocatable
	}
	if cpp.Status.State != networkingv1alpha1.CLBPortPoolStateActive {
		return portpool.ErrPortPoolNotAllocatable
	}
	// 分配表尚未按现有 CPB/CNB status 完成重建时，不能进入正常对账：
	// 此时在空表上分配端口会与存量绑定重复。
	if !portpool.Allocator.IsReady() {
		return ErrPortPoolAllocatorNotReady
	}
	if portpool.Allocator.GetPool(poolName) == nil {
		return ErrPortPoolAllocatorNotReady
	}
	return nil
}

// checkPortPoolsReady 检查 Spec 引用的池和 Status 中仍持有记录的池，保证 Bound /
// Allocated / Failed 等所有仍引用该池的绑定在池不可用时都停止正常对账。
func (r *CLBBindingReconciler[T]) checkPortPoolsReady(ctx context.Context, bd clbbinding.CLBBinding) error {
	poolNames := make(map[string]struct{})
	for _, port := range bd.GetSpec().Ports {
		for _, name := range port.Pools {
			poolNames[name] = struct{}{}
		}
	}
	for _, binding := range bd.GetStatus().PortBindings {
		poolNames[binding.Pool] = struct{}{}
	}
	names := make([]string, 0, len(poolNames))
	for name := range poolNames {
		names = append(names, name)
	}
	slices.Sort(names) // 固定顺序，保证错误可复现
	for _, name := range names {
		if err := r.checkPortPoolReady(ctx, name); err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

func (r *CLBBindingReconciler[T]) ensureCLBBinding(ctx context.Context, bd clbbinding.CLBBinding) error {
	// 先检查池生命周期，避免池已删除 / 删除中 / 分配器未初始化时继续正常对账：
	// 不重建/收养监听器、不丢 ListenerId、不解引用已移除的池指针。
	if err := r.checkPortPoolsReady(ctx, bd); err != nil {
		return errors.WithStack(err)
	}
	// 确保所有端口都被分配
	if err := r.ensurePortAllocated(ctx, bd); err != nil {
		return errors.WithStack(err)
	}
	// 确保所有监听器都已创建并绑定到 backend
	if len(bd.GetStatus().PortBindings) > 0 { // 确保要分配到了端口
		if err := r.ensureBackendBindings(ctx, bd); err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

var ErrListenerNotExpected = errors.New("listener not expected")

func (r *CLBBindingReconciler[T]) ensureListenerExpected(ctx context.Context, bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus, lis *clb.Listener) (*networkingv1alpha1.PortBindingStatus, error) {
	// 复用「端口上已有监听器」这条路径前必须确认端口仍属于本对象。
	// 否则只要端口号相同就收养别人的监听器，会让两个绑定都显示 Bound，
	// 而先分配方的监听器早已被替换，其对外地址实际打到另一方后端。
	if !r.verifyPortOwnership(bd, binding) {
		msg := fmt.Sprintf(
			"port %s/%s:%d-%d/%s is not owned by this binding, drop the record and reallocate",
			binding.Pool, binding.LoadbalancerId, binding.LoadbalancerPort,
			util.GetValue(binding.LoadbalancerEndPort), binding.Protocol,
		)
		r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "PortOwnershipConflict", msg)
		log.FromContext(ctx).Info(msg)
		r.releaseOwnPort(bd, binding) // 不是持有者时为空操作，保证不会误删他人占用
		return nil, errors.Wrap(ErrPortNotOwned, msg)
	}
	if lis.Port != int64(binding.LoadbalancerPort) || lis.EndPort != int64(util.GetValue(binding.LoadbalancerEndPort)) || lis.Protocol != binding.Protocol { // 不符预期，删除监听器
		if err := clb.DeleteListenerById(ctx, binding.Region, binding.LoadbalancerId, lis.ListenerId); err != nil {
			if clb.IsLoadBalancerNotExistsError(err) { // lb 不存在，删除 binding，清理缓存
				clb.DeleteListenerCache(clb.LBKey{LbId: binding.LoadbalancerId, Region: binding.Region})
				return nil, nil
			} else if clb.IsListenerNotFound(err) { // 监听器不存在，删除binding, 清理缓存
				clb.GetListenerCache(clb.LBKey{LbId: binding.LoadbalancerId, Region: binding.Region}).EnsureRemovedById(ctx, binding.LoadbalancerPort, binding.Protocol, lis.ListenerId)
				return nil, nil
			}
			// 删除失败，返回错误
			return nil, errors.WithStack(err)
		} else {
			// 删除成功，清理缓存（仅删除预期 listenerId 的条目，避免抹掉别人刚写入的缓存）
			clb.GetListenerCache(clb.LBKey{LbId: binding.LoadbalancerId, Region: binding.Region}).EnsureRemovedById(ctx, binding.LoadbalancerPort, binding.Protocol, lis.ListenerId)
		}
		return binding, ErrListenerNotExpected
	}
	// 符合预期
	if binding.ListenerId != lis.ListenerId { // 但监听器 ID 不一样，更新一下
		updateListener(binding, lis.ListenerId)
	}
	return binding, nil
}

func updateListener(binding *networkingv1alpha1.PortBindingStatus, lisId string) {
	binding.ListenerId = lisId
	lis := &clb.Listener{
		Port:         int64(binding.LoadbalancerPort),
		EndPort:      int64(util.GetValue(binding.LoadbalancerEndPort)),
		Protocol:     binding.Protocol,
		ListenerId:   lisId,
		ListenerName: clb.TkeListenerName,
	}
	clb.GetListenerCache(clb.LBKey{LbId: binding.LoadbalancerId, Region: binding.Region}).Set(lis)
}

func (r *CLBBindingReconciler[T]) createListener(ctx context.Context, bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus, log logr.Logger) (*networkingv1alpha1.PortBindingStatus, error) {
	createListener := func() (lisId string, err error) {
		lisId, err = clb.CreateListenerTryBatch(
			ctx,
			binding.Region,
			binding.LoadbalancerId,
			int64(binding.LoadbalancerPort),
			int64(util.GetValue(binding.LoadbalancerEndPort)),
			binding.Protocol,
			binding.CertId,
			"",
		)
		if err != nil {
			log.Error(err, "create listener failed", "listenerId", lisId)
			err = errors.WithStack(err)
		} else {
			log.V(2).Info("create listener success", "listenerId", lisId)
		}
		return
	}
	lisId, err := createListener()
	if err == nil { // 创建成功，记录最新的监听器 ID 并更新监听器缓存
		updateListener(binding, lisId)
		return binding, nil
	}
	// 创建失败，判断错误
	if clb.IsLoadBalancerNotExistsError(err) { // lb 不存在导致创建失败，移除该绑定以便重新分配
		r.Recorder.Eventf(
			bd.GetObject(), corev1.EventTypeWarning, "CLBDeleted",
			"clb %s has been deleted when create listener",
			binding.LoadbalancerId,
		)
		notifyPortPoolReconcile(binding.Pool) // 通知端口池重新对账 lb 状态
		return nil, errors.Wrapf(err, "lb %q not exists when create listener %d/%s", binding.LoadbalancerId, binding.LoadbalancerPort, binding.Protocol)
	}

	// 端口被占用时走回查与归属校验：
	// - InvalidParameter.PortCheckFailed：端口已被其它监听器占用；
	// - InvalidParameter: Dumplicate ports：同批请求里出现重复端口。
	// 两者都不能直接把绑定置 Failed，否则一条脏端口会拖垮同批其它绑定。
	if clb.IsPortCheckFailedError(err) || clb.IsDuplicatePortsError(err) {
		lis, err := clb.GetListenerByPort(ctx, binding.Region, binding.LoadbalancerId, int64(binding.LoadbalancerPort), binding.Protocol)
		if err != nil {
			return binding, errors.WithStack(err)
		}
		if lis == nil { // 不存在，再次尝试创建（一般不可能）
			log.Info("port check failed but no port exists, retry")
			if lisId, err := createListener(); err != nil {
				return binding, errors.WithStack(err)
			} else { // 重试创建成功，记录最新的监听器 ID
				updateListener(binding, lisId)
				log.Info("retry create listener successfully", "listenerId", lisId)
				return binding, nil
			}
		} else { // 存在
			// 检查是否符合预期
			binding, err = r.ensureListenerExpected(ctx, bd, binding, lis)
			if err != nil {
				return binding, errors.WithStack(err)
			}
			return binding, nil
		}
	}
	// 其它错误，直接返回
	return binding, errors.WithStack(err)
}

func (r *CLBBindingReconciler[T]) recordPortBindingRemoved(bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus) {
	r.Recorder.Eventf(
		bd.GetObject(),
		corev1.EventTypeNormal,
		"PortBindingRemoved",
		"lb %q not exists, remove port binding (lbPort:%d protocol:%s)",
		binding.LoadbalancerId,
		binding.LoadbalancerPort,
		binding.Protocol,
	)
}

// poolUnavailableError 在分配器无法取得有效池许可时区分具体生命周期原因。
func (r *CLBBindingReconciler[T]) poolUnavailableError(ctx context.Context, poolName string) error {
	if err := r.checkPortPoolReady(ctx, poolName); err != nil {
		return errors.WithStack(err)
	}
	// CR 有效且 Active，但缓存尚未就绪或刚刚移出（并发删池窗口）：等待重试。
	return errors.WithStack(ErrPortPoolAllocatorNotReady)
}

// 对账单个监听器（自行申请并释放该池的操作许可）
func (r *CLBBindingReconciler[T]) ensureListener(ctx context.Context, bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus) (*networkingv1alpha1.PortBindingStatus, error) {
	pool, release := portpool.Allocator.AcquirePool(binding.Pool)
	if pool == nil {
		return binding, r.poolUnavailableError(ctx, binding.Pool)
	}
	defer release()
	return r.ensureListenerWithPool(ctx, bd, binding, pool)
}

// ensureListenerWithPool 在已持有有效端口池操作许可的前提下对账单个监听器。
func (r *CLBBindingReconciler[T]) ensureListenerWithPool(ctx context.Context, bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus, pool *portpool.PortPool) (*networkingv1alpha1.PortBindingStatus, error) {
	log := log.FromContext(ctx, "binding", binding)
	log.V(5).Info("ensureListener")

	// 池有效：仅在确认 LB 已被移除、且尚未绑定成功时，移除该端口绑定并清理监听器，
	// 等待重新分配端口（配错 lb 导致一直无法绑定成功，更正后可重新分配）。
	if bd.GetStatus().State != networkingv1alpha1.CLBBindingStateBound && !pool.IsLbExists(portpool.NewLBKeyFromBinding(binding)) {
		log.Info("remove allocated clbbinding due to lb not exists")
		r.recordPortBindingRemoved(bd, binding)
		// 池有效，按池实际配置判断预创建模式，不再一律按动态模式删除监听器。
		if err := r.cleanupPortBinding(ctx, bd, binding, log, pool.IsPrecreateListenerEnabled(), nil); err != nil {
			return binding, errors.WithStack(err)
		}
		if portpool.Allocator.ReleaseBinding(binding, bindingHolder(bd)) == portpool.ReleaseOK {
			notifyPortPoolReconcile(binding.Pool)
		}
		return nil, nil
	}

	if binding.ListenerId == "" { // 还没有记录监听器 ID，尝试从缓存中获取（可能之前创建了但记录到 status 时遇到 k8s api 冲突导致失败了）
		lis, err := clb.GetListener(ctx, binding.LoadbalancerId, binding.Region, uint16(binding.LoadbalancerPort), binding.Protocol, true)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if lis != nil { // 可能是之前创建了监听器，但记录到 status 失败了
			binding.ListenerId = lis.ListenerId
		}
	}

	if binding.ListenerId == "" { // 还没创建过监听器，尝试创建
		// 预创建模式下，绑定只能复用预创建的监听器，不能再动态创建。
		// 若该协议未预创建监听器（如配了 tcp 但绑定时用了 udp），直接报明确错误，
		// 避免走动态创建路径撞上 CLB 监听器配额上限，报难以定位的 LimitExceeded。
		if pool.IsPrecreateListenerEnabled() && !pool.IsProtocolPrecreated(binding.Protocol) {
			err := errors.Errorf(
				"protocol %s is not precreated in port pool %s (listenerPrecreate config), "+
					"precreate mode only allows reusing precreated listeners, "+
					"check listenerPrecreate.tcp/udp config to cover the protocol",
				binding.Protocol, binding.Pool,
			)
			log.Error(err, "protocol not precreated, skip creating listener")
			r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeWarning, "ProtocolNotPrecreated",
				"protocol %s is not precreated in port pool %s, cannot create listener in precreate mode",
				binding.Protocol, binding.Pool)
			return binding, errors.WithStack(err)
		}
		log.V(1).Info("no listener id found, try to create listener")
		binding, err := r.createListener(ctx, bd, binding, log)
		if err != nil {
			return binding, errors.WithStack(err)
		}
		log.V(1).Info("listener first time created")
		return binding, nil
	}

	// 已有监听器 ID，对账看是否符合预期
	lis, err := clb.GetListenerById(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId)
	if err != nil {
		if clb.IsLoadBalancerNotExistsError(err) { // lb 已删除，通知关联的端口池重新对账
			r.Recorder.Eventf(
				bd.GetObject(), corev1.EventTypeWarning, "CLBDeleted",
				"clb %s has been deleted when get listener %s",
				binding.LoadbalancerId, binding.ListenerId,
			)
			notifyPortPoolReconcile(binding.Pool)
			// lb 已删除，将此 binding 从 status 中移除
			return nil, errors.WithStack(err)
		}
		return binding, errors.WithStack(err)
	}

	if lis == nil { // 有记录监听器 ID 但没有查到相应的监听器
		log.V(3).Info("listener not found use listenerId")
		// 先通过端口和协议查找是否存在监听器
		lis, err = clb.GetListenerByPort(ctx, binding.Region, binding.LoadbalancerId, int64(binding.LoadbalancerPort), binding.Protocol)
		if err != nil {
			return binding, errors.WithStack(err)
		}
		if lis != nil { // 如果存在，检测已有监听器是否符合预期
			log.V(3).Info("listener found use port and protocol")
			binding, err = r.ensureListenerExpected(ctx, bd, binding, lis)
			if err != nil {
				return binding, errors.WithStack(err)
			}
			return binding, nil
		} else { // 如果不存在，直接尝试新建
			if pool.IsPrecreateListenerEnabled() && !pool.IsProtocolPrecreated(binding.Protocol) {
				err := errors.Errorf(
					"protocol %s is not precreated in port pool %s (listenerPrecreate config), "+
						"precreate mode only allows reusing precreated listeners, "+
						"check listenerPrecreate.tcp/udp config to cover the protocol",
					binding.Protocol, binding.Pool,
				)
				log.Error(err, "protocol not precreated, skip creating listener")
				r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeWarning, "ProtocolNotPrecreated",
					"protocol %s is not precreated in port pool %s, cannot create listener in precreate mode",
					binding.Protocol, binding.Pool)
				return binding, errors.WithStack(err)
			}
			binding, err = r.createListener(ctx, bd, binding, log)
			if err != nil {
				return binding, errors.WithStack(err)
			}
			return binding, nil
		}
	} else { // 通过 ID 查到了监听器，对比是否符合预期
		log.V(3).Info("found listener id, ensureListenerExpected", "lis", lis)
		binding, err = r.ensureListenerExpected(ctx, bd, binding, lis)
		if err != nil {
			return binding, errors.WithStack(err)
		}
		return binding, nil
	}
}

// 确保监听器创建并绑定 rs
func (r *CLBBindingReconciler[T]) ensureBackendBindings(ctx context.Context, bd clbbinding.CLBBinding) error {
	needBind := true
	status := bd.GetStatus()
	backend, err := bd.GetAssociatedObject(ctx, r.Client)
	if err != nil {
		if apierrors.IsNotFound(errors.Cause(err)) { // 后端不存在，一般是网络隔离场景，保持待绑定状态（正常情况 clbbinding 的 OwnerReference 是 pod/node，它们被清理后 clbbinding 也会被 gc 自动清理）
			if err = r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStateNoBackend); err != nil {
				return errors.WithStack(err)
			}
			log.FromContext(ctx).V(1).Info("not bind backend due to backend not found")
			needBind = false
		}
		// 其它错误，直接返回
		return errors.WithStack(err)
	}
	// 获取 rs
	node, err := backend.GetNode(ctx)
	if err != nil {
		if err == clbbinding.ErrNodeNameIsEmpty { // pod 还未调度，更新状态和 event
			r.Recorder.Event(bd.GetObject(), corev1.EventTypeNormal, "WaitBackend", "wait pod to be scheduled")
			if err = r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStateWaitBackend); err != nil {
				return errors.WithStack(err)
			}
			log.FromContext(ctx).V(1).Info("not bind backend due to pod not scheduled")
			needBind = false
		}
		return errors.WithStack(err)
	}

	// rs 后端节点类型校验: 只支持原生节点和超级节点
	if !util.IsNodeTypeSupported(ctx, r.Client, node) {
		if status.State != networkingv1alpha1.CLBBindingStateNodeTypeNotSupported { // 节点类型不支持
			msg := "current node type is not supported, please use super node or native node"
			// 给自定义资源（CLBNodeBinding/CLBPodBinding) 和关联的 K8S 对象（Node/Pod）都发送 event 告知原因
			r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "NodeNotSupported", msg)
			r.Recorder.Event(backend.GetObject(), corev1.EventTypeWarning, "NodeNotSupported", msg)
			// 更新 clbbinding 状态
			status.State = networkingv1alpha1.CLBBindingStateNodeTypeNotSupported
			status.Message = msg
			if err := r.Status().Update(ctx, bd.GetObject()); err != nil {
				return errors.WithStack(err)
			}
		}
		log.FromContext(ctx).Info("not bind backend due to node type not supported")
		needBind = false
	}

	// 如果 rs 还没有分配到 IP，更新状态和 event
	// 双栈集群中 Pod/Node 可能只有 IPv4 或只有 IPv6，需要根据 CLB IP 版本判断
	if !backendHasIP(backend, status.PortBindings) {
		r.Recorder.Event(bd.GetObject(), corev1.EventTypeNormal, "WaitBackend", "wait backend network to be ready")
		if err = r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStateWaitBackend); err != nil {
			return errors.WithStack(err)
		}
		log.FromContext(ctx).V(1).Info("not bind backend due to no pod ip")
		needBind = false
	}

	// rs 准备就绪，确保 CLB 监听器创建并绑定到 rs
	type Result struct {
		Binding *networkingv1alpha1.PortBindingStatus
		Err     error
	}
	result := make(chan Result)
	for i := range status.PortBindings { // 遍历所有 binding
		go func(binding *networkingv1alpha1.PortBindingStatus) {
			// 在整个监听器对账与后端绑定期间持有该池的操作许可，确保并发删池等待本次写操作结束
			// 后再执行池级监听器清理，防止删池完成后残留新建监听器。
			pool, release := portpool.Allocator.AcquirePool(binding.Pool)
			if pool == nil {
				result <- Result{Binding: binding, Err: r.poolUnavailableError(ctx, binding.Pool)}
				return
			}
			defer release()
			// 确保 listener 创建并符合预期
			binding, err := r.ensureListenerWithPool(ctx, bd, binding, pool)
			// 如果 listener 无误、当前 binding 不需要被清理、且 rs 有 IP，那么确保 listener 要绑定到 rs
			if needBind && err == nil && binding != nil {
				binding, err = r.ensurePortBound(ctx, bd, backend, binding)
			}
			result <- Result{Binding: binding, Err: err}
		}(status.PortBindings[i].DeepCopy())
	}

	// 构造对账后的 bindings，如有变化，更新到 status
	bindings := []networkingv1alpha1.PortBindingStatus{}
	for range status.PortBindings {
		r := <-result
		if r.Err != nil {
			err = multierr.Append(err, r.Err)
		}
		if r.Binding != nil {
			bindings = append(bindings, *r.Binding)
		}
	}
	clbbinding.SortPortBindings(bindings)
	if !reflect.DeepEqual(bindings, status.PortBindings) { // 有变化，更新到 status
		err := util.RetryIfPossible(func() error { // 确保更新成功，避免丢失已创建的 listenerId，导致需要更多的查询判断，拖慢速度
			_, err := bd.FetchObject(ctx, r.Client)
			if err != nil {
				return err
			}
			bd.GetStatus().PortBindings = bindings
			return r.Status().Update(ctx, bd.GetObject())
		})
		if err != nil {
			return errors.WithStack(err)
		}
	}
	// 对账 bindings 有一个或多个 error 返回， 直接返回 error
	if err != nil {
		return errors.WithStack(err)
	}
	// 还不需要绑定，不可能更新 Bound 状态和写入注解，直接返回
	if !needBind {
		return nil
	}

	// 所有端口都已绑定成功，更新状态并将绑定信息写入 backend 注解
	if status.State != networkingv1alpha1.CLBBindingStateBound {
		cost := time.Since(bd.GetCreationTimestamp().Time)
		log.FromContext(ctx).V(1).Info("binding performance", "cost", cost.String())
		r.Recorder.Event(bd.GetObject(), corev1.EventTypeNormal, "AllBound", "all targets bound to listener")
		if err := util.RetryIfPossible(func() error {
			_, err := bd.FetchObject(ctx, r.Client)
			if err != nil {
				return err
			}
			status := bd.GetStatus()
			status.State = networkingv1alpha1.CLBBindingStateBound
			status.Message = ""
			return r.Status().Update(ctx, bd.GetObject())
		}); err != nil {
			return errors.WithStack(err)
		}
	}

	// 确保映射的结果写到 backend 资源的注解上
	if err := r.ensureBackendStatusAnnotation(ctx, bd, backend); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

type PortBindingStatus struct {
	networkingv1alpha1.PortBindingStatus `json:",inline"`
	EndPort                              *uint16  `json:"endPort,omitempty"`
	Hostname                             *string  `json:"hostname,omitempty"`
	Ips                                  []string `json:"ips,omitempty"`
	Address                              string   `json:"address"`
}

func lbStatusKey(poolName, lbId string) string {
	return fmt.Sprintf("%s/%s", poolName, lbId)
}

type LBStatusGetter struct {
	cache  map[string]*networkingv1alpha1.LoadBalancerStatus
	client client.Client
}

func NewLBStatusGetter(client client.Client) *LBStatusGetter {
	return &LBStatusGetter{
		cache:  make(map[string]*networkingv1alpha1.LoadBalancerStatus),
		client: client,
	}
}

var ErrLBNotFoundInPool = errors.New("loadbalancer not found in port pool")

func (g *LBStatusGetter) Get(ctx context.Context, poolName, lbId string) (*networkingv1alpha1.LoadBalancerStatus, error) {
	key := lbStatusKey(poolName, lbId)
	status, exists := g.cache[key]
	if exists {
		return status, nil
	}
	pp := &networkingv1alpha1.CLBPortPool{}
	if err := g.client.Get(ctx, client.ObjectKey{Name: poolName}, pp); err != nil {
		return nil, errors.WithStack(err)
	}
	for i := range pp.Status.LoadbalancerStatuses {
		status := &pp.Status.LoadbalancerStatuses[i]
		g.cache[lbStatusKey(poolName, status.LoadbalancerID)] = status
	}
	status, exists = g.cache[key]
	if exists {
		return status, nil
	}
	return nil, errors.Wrapf(ErrLBNotFoundInPool, "loadbalancer %s not found in port pool %s", lbId, poolName)
}

// 确保映射的结果写到 backend 资源的注解上
func (r *CLBBindingReconciler[T]) ensureBackendStatusAnnotation(ctx context.Context, bd clbbinding.CLBBinding, backend clbbinding.Backend) error {
	lbStatuses := NewLBStatusGetter(r.Client)
	statuses := []PortBindingStatus{}
	bdStatus := bd.GetStatus()
	for _, binding := range bdStatus.PortBindings {
		status, err := lbStatuses.Get(ctx, binding.Pool, binding.LoadbalancerId)
		if err != nil {
			return errors.WithStack(err)
		}
		var endPort *uint16
		if !util.IsZero(binding.LoadbalancerEndPort) {
			val := binding.Port + (*binding.LoadbalancerEndPort - binding.LoadbalancerPort)
			endPort = &val
		}
		address := util.GetValue(status.Hostname)
		if address == "" && len(status.Ips) > 0 {
			address = status.Ips[0]
		}
		if address != "" {
			address = fmt.Sprintf("%s:%d", address, binding.LoadbalancerPort)
		}
		statuses = append(statuses, PortBindingStatus{
			PortBindingStatus: binding,
			EndPort:           endPort,
			Hostname:          status.Hostname,
			Ips:               status.Ips,
			Address:           address,
		})
	}
	val, err := json.Marshal(statuses)
	if err != nil {
		return errors.WithStack(err)
	}

	if err := patchResult(ctx, r.Client, backend.GetObject(), string(val), false); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

func patchResult(ctx context.Context, c client.Client, obj client.Object, result string, hostPort bool) error {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	var resultKey, statusKey string
	if hostPort {
		resultKey = constant.CLBHostPortMappingResultKey
		statusKey = constant.CLBHostPortMappingStatuslKey
	} else {
		resultKey = constant.CLBPortMappingResultKey
		statusKey = constant.CLBPortMappingStatuslKey
	}
	if annotations[constant.CLBPortMappingResultKey] != string(result) {
		patchMap := map[string]any{
			"metadata": map[string]any{
				"annotations": map[string]string{
					resultKey: string(result),
					statusKey: "Ready",
				},
			},
		}
		if err := kube.PatchMap(ctx, c, obj, patchMap); err != nil {
			return errors.WithStack(err)
		}
		log.FromContext(ctx).V(1).Info("patch clb port mapping result success", "value", string(result))
	}

	if !clusterinfo.AgonesSupported { // 没安装 agones，不做后续处理
		return nil
	}

	// 如果关联了 agones 的 gameserver，也给把 result 注解 patch 到 gameserver 上
	labels := obj.GetLabels()
	if labels == nil {
		return nil
	}
	if gsName := labels[constant.AgonesGameServerLabelKey]; gsName != "" {
		gs := &agonesv1.GameServer{}
		if err := c.Get(ctx, client.ObjectKey{
			Namespace: obj.GetNamespace(),
			Name:      gsName,
		}, gs); err != nil {
			if apierrors.IsNotFound(err) { // 实际不存在 gameserver，忽略
				return nil
			}
			return errors.WithStack(err)
		}
		// 存在对应的 gameserver，patch result 注解
		gsAnnotations := gs.GetAnnotations()
		if gsAnnotations == nil || gsAnnotations[resultKey] != string(result) {
			patchMap := map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{
						resultKey: string(result),
					},
				},
			}
			if err := kube.PatchMap(ctx, c, gs, patchMap); err != nil {
				return errors.WithStack(err)
			}
		}
		log.FromContext(ctx).V(1).Info("patch clb port mapping result to agones gameserver success", "value", string(result))
	}
	return nil
}

func (r *CLBBindingReconciler[T]) ensurePortBound(ctx context.Context, bd clbbinding.CLBBinding, backend clbbinding.Backend, binding *networkingv1alpha1.PortBindingStatus) (*networkingv1alpha1.PortBindingStatus, error) {
	log := log.FromContext(ctx, "binding", binding)
	log.V(3).Info("ensurePortBound", "binding", *binding)
	targets, err := clb.DescribeTargetsTryBatch(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId)
	if err != nil {
		return binding, errors.WithStack(err)
	}
	// 根据 CLB 的 IP 版本选择后端 IP 地址
	backendIP := backend.GetIP() // 默认使用 IPv4
	// 如果 binding 的 AddressIPVersion 为空（兼容旧数据），查询 CLB 的 IP 版本
	addressIPVersion := binding.AddressIPVersion
	if addressIPVersion == nil {
		addressIPVersion = clb.GetLBAddressIPVersion(ctx, binding.LoadbalancerId, binding.Region)
	}
	if util.IsIPv6LB(addressIPVersion) && backend.GetIPv6() != "" {
		backendIP = backend.GetIPv6()
	}
	backendTarget := clb.Target{
		TargetIP:   backendIP,
		TargetPort: int64(binding.Port),
	}
	targetToDelete := []*clb.Target{}
	alreadyAdded := false
	for _, target := range targets {
		if *target == backendTarget {
			alreadyAdded = true
		} else {
			targetToDelete = append(targetToDelete, target)
		}
	}
	// 清理多余的 rs
	if len(targetToDelete) > 0 {
		for _, target := range targetToDelete {
			ip := target.TargetIP
			other, err := bd.GetAssociatedObjectByIP(ctx, r.Client, ip)
			if err != nil {
				return binding, errors.WithStack(err)
			}
			if other != nil {
				// IP 被另一个对象持有，判断是否通过其自己的 CLBBinding 合法占用了同一监听器
				owned, err := bd.IsListenerOwnedByBackend(ctx, r.Client, other, binding.ListenerId)
				if err != nil {
					return binding, errors.WithStack(err)
				}
				if owned {
					// 对方已通过自己的绑定占用了这个监听器，且其后端正在服务。
					// 不能删除对方 target，也不能把本绑定标记为 Bound：
					// 释放本对象的端口记录并丢弃这条绑定，下一轮重新分配空闲端口。
					msg := fmt.Sprintf("port conflict due to %s:%d/%s is already bound to %s, yield and reallocate",
						binding.LoadbalancerId, binding.LoadbalancerPort, binding.Protocol, other.GetName())
					r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "OtherTargetBound", msg)
					portpool.Allocator.BlockPort(
						portpool.NewLBKeyFromBinding(binding),
						portpool.NewProtocolPortFromBinding(binding),
						conflictCooldown,
					)
					r.releaseOwnPort(bd, binding)
					return nil, errors.Wrap(ErrOtherTargetBound, msg)
				}
				// 非合法占用（IP 被无关对象复用）：记一条事件，放行清理
				r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeNormal, "ReclaimStaleTarget",
					"stale target %s is reused by %s but not bound to this listener, will deregister",
					target.TargetIP, other.GetName())
			}
		}
		r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeNormal, "DeregisterTarget", "remove unexpected target: %v", targetToDelete)
		if err := clb.DeregisterTargetsForListener(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId, targetToDelete...); err != nil {
			return binding, errors.WithStack(err)
		}
	}
	// 绑定后端
	if !alreadyAdded {
		if err := clb.RegisterTarget(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId, backendTarget); err != nil {
			return binding, errors.WithStack(err)
		}
	}
	// 到这里，能确保后端 已绑定到所有 lb 监听器
	return binding, nil
}

var (
	ErrCertIdNotFound = errors.New("no cert id found from secret")
	ErrPoolNotReady   = errors.New("pool not ready")
	// ErrPortPoolAllocatorNotReady 表示端口池 CR 有效，但分配器缓存尚未初始化。
	// 此时应等待就绪通知后重试，不清理绑定记录、不重建/收养监听器。
	ErrPortPoolAllocatorNotReady = errors.New("port pool allocator not ready")
)

// getLBAddressIPVersion 从端口池 status 中获取指定 CLB 的 IP 版本
func (r *CLBBindingReconciler[T]) getLBAddressIPVersion(ctx context.Context, poolName, lbId string) *string {
	pool := &networkingv1alpha1.CLBPortPool{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: poolName}, pool); err != nil {
		return nil
	}
	for _, lbStatus := range pool.Status.LoadbalancerStatuses {
		if lbStatus.LoadbalancerID == lbId {
			return lbStatus.AddressIPVersion
		}
	}
	return nil
}

// backendHasIP 检查后端是否有所需版本的 IP 地址
// 如果没有 AddressIPVersion 信息（旧 binding），检查 IPv4 地址
// 如果 CLB 是 IPv6 类型，检查 IPv6 地址
func backendHasIP(backend clbbinding.Backend, bindings []networkingv1alpha1.PortBindingStatus) bool {
	// 如果没有 binding，默认检查 IPv4
	if len(bindings) == 0 {
		return backend.GetIP() != ""
	}
	for _, binding := range bindings {
		addressIPVersion := binding.AddressIPVersion
		if addressIPVersion == nil {
			// AddressIPVersion 为空，检查 IPv4 和 IPv6 是否都可用
			if backend.GetIP() == "" && backend.GetIPv6() == "" {
				return false
			}
		} else if util.IsIPv6LB(addressIPVersion) {
			if backend.GetIPv6() == "" {
				return false
			}
		} else {
			if backend.GetIP() == "" {
				return false
			}
		}
	}
	return true
}

func (r *CLBBindingReconciler[T]) ensurePortAllocated(ctx context.Context, bd clbbinding.CLBBinding) error {
	status := bd.GetStatus()
	holder := bindingHolder(bd)
	bindings := make(map[portKey]*networkingv1alpha1.PortBindingStatus)
	newBindings := []networkingv1alpha1.PortBindingStatus{}
	for i := range status.PortBindings {
		binding := &status.PortBindings[i]
		// 校验 status 中的端口记录仍然属于本对象。以下情况会在对账时暴露：
		// 同名对象重建后旧记录残留、缓存重建时同一端口被多个绑定声明（落败方）、
		// 以及历史版本留下的重复分配数据。不校验就会一直沿用错误端口。
		if !r.verifyPortOwnership(bd, binding) {
			if pool := portpool.Allocator.GetPool(binding.Pool); pool != nil && !pool.IsLbExists(portpool.NewLBKeyFromBinding(binding)) {
				// LB 已不在池中，保留记录交给 ensureListener 清理监听器，
				// 不能在这里直接丢弃，否则监听器会泄漏。
				key := portKey{Port: binding.Port, Protocol: binding.Protocol, Pool: binding.Pool}
				bindings[key] = binding
				newBindings = append(newBindings, *binding)
				continue
			}
			msg := fmt.Sprintf(
				"port %s/%s:%d-%d/%s is no longer owned by this binding, drop the record and reallocate",
				binding.Pool, binding.LoadbalancerId, binding.LoadbalancerPort,
				util.GetValue(binding.LoadbalancerEndPort), binding.Protocol,
			)
			r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "PortOwnershipConflict", msg)
			log.FromContext(ctx).Info(msg)
			r.releaseOwnPort(bd, binding)
			continue
		}
		key := portKey{
			Port:     binding.Port,
			Protocol: binding.Protocol,
			Pool:     binding.Pool,
		}
		bindings[key] = binding
		newBindings = append(newBindings, *binding)
	}

	var allocatedPorts portpool.PortAllocations
	releasePorts := func() {
		if len(allocatedPorts) > 0 {
			allocatedPorts.Release()
		}
		allocatedPorts = nil
	}
	spec := bd.GetSpec()
	poolsShouldReconcile := make(map[string]struct{})
LOOP_PORT:
	for _, port := range spec.Ports { // 检查 spec 中的端口是否都已分配
		keys := []portKey{}
		for _, pool := range port.Pools {
			if port.Protocol == constant.ProtocolTCPUDP {
				keys = append(keys, portKey{
					Port:     port.Port,
					Protocol: constant.ProtocolTCP,
					Pool:     pool,
				})
				keys = append(keys, portKey{
					Port:     port.Port,
					Protocol: constant.ProtocolUDP,
					Pool:     pool,
				})
			} else {
				keys = append(keys, portKey{
					Port:     port.Port,
					Protocol: port.Protocol,
					Pool:     pool,
				})
			}
		}
		existingCount := 0
		for _, key := range keys {
			if _, exists := bindings[key]; exists {
				existingCount++
			}
		}
		if existingCount == len(keys) { // 该端口期望的所有协议和池都已分配，跳过
			continue LOOP_PORT
		}
		if existingCount > 0 {
			// 同一端口组内仅剩部分记录（例如 TCPUDP 仅剩 UDP，或多池仅剩部分池）：
			// 释放并移除残余的半条记录，由下面整组重新分配，避免绑定缺失部分端口却进入 Bound/Ready。
			dropKeys := make(map[portKey]struct{}, len(keys))
			for _, key := range keys {
				if b, exists := bindings[key]; exists {
					r.releaseOwnPort(bd, b)
					delete(bindings, key)
					dropKeys[key] = struct{}{}
				}
			}
			filtered := newBindings[:0]
			for _, b := range newBindings {
				k := portKey{Port: b.Port, Protocol: b.Protocol, Pool: b.Pool}
				if _, drop := dropKeys[k]; drop {
					continue
				}
				filtered = append(filtered, b)
			}
			newBindings = filtered
		}
		// 未分配端口，先检查证书配置
		var certId *string
		if secretName := port.CertSecretName; secretName != nil && *secretName != "" {
			id, err := kube.GetCertIdFromSecret(ctx, r.Client, client.ObjectKey{
				Namespace: bd.GetNamespace(),
				Name:      *secretName,
			})
			if err != nil {
				releasePorts()
				if apierrors.IsNotFound(errors.Cause(err)) {
					r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeWarning, "CertNotFound", "cert secret %q not found", *secretName)
					return errors.Wrapf(ErrCertIdNotFound, "cert secret %q not found", *secretName)
				}
				return errors.WithStack(err)
			}
			certId = &id
		}
		// 配置无误，执行分配
		// 预创建模式下，绑定只能复用预创建的监听器。若该协议未预创建监听器，
		// 直接报明确错误，不分配端口（避免分配后走动态创建撞 CLB 监听器配额上限）。
		for _, poolName := range port.Pools {
			pool := portpool.Allocator.GetPool(poolName)
			if pool != nil && pool.IsPrecreateListenerEnabled() && !pool.IsProtocolPrecreated(port.Protocol) {
				err := errors.Errorf(
					"protocol %s is not precreated in port pool %s (listenerPrecreate config), "+
						"precreate mode only allows reusing precreated listeners, "+
						"check listenerPrecreate.tcp/udp config to cover the protocol",
					port.Protocol, poolName,
				)
				releasePorts()
				r.Recorder.Eventf(bd.GetObject(), corev1.EventTypeWarning, "ProtocolNotPrecreated",
					"protocol %s is not precreated in port pool %s, cannot allocate port in precreate mode",
					port.Protocol, poolName)
				return errors.WithStack(err)
			}
		}
		before := time.Now()
		allocated, err := portpool.Allocator.Allocate(ctx, port.Pools, port.Protocol, util.GetValue(port.UseSamePortAcrossPools), holder)
		cost := time.Since(before)
		log.FromContext(ctx).V(3).Info("allocate port", "cost", cost.String(), "allocated", allocated.String(), "protocol", port.Protocol, "pools", port.Pools, "useSamePortAcrossPools", util.GetValue(port.UseSamePortAcrossPools), "err", err)
		if err != nil {
			// 本次已分配的端口一并释放，避免分配失败时泄漏占用
			releasePorts()
			return errors.WithStack(err)
		}

		// 要么全部分配成功，要么无法分配
		if len(allocated) > 0 { // 分配成功
			for _, allocatedPort := range allocated {
				poolsShouldReconcile[allocatedPort.Name] = struct{}{}
				binding := networkingv1alpha1.PortBindingStatus{
					Port:             port.Port,
					Protocol:         allocatedPort.Protocol,
					CertId:           certId,
					Pool:             allocatedPort.Name,
					LoadbalancerId:   allocatedPort.LbId,
					LoadbalancerPort: allocatedPort.Port,
					Region:           allocatedPort.Region,
					AddressIPVersion: r.getLBAddressIPVersion(ctx, allocatedPort.Name, allocatedPort.LbId),
				}
				if allocatedPort.EndPort > 0 {
					binding.LoadbalancerEndPort = &allocatedPort.EndPort
				}
				newBindings = append(newBindings, binding)
			}
			allocatedPorts = append(allocatedPorts, allocated...)
		} else { // 只要有一个端口分配失败就认为失败
			releasePorts() // 为保证事务性，释放已分配的端口
			// 尝试请求端口池扩容
			for _, poolName := range port.Pools {
				r.tryRequestScaleUp(ctx, poolName)
			}
			return portpool.ErrNoPortAvailable
		}
	}

	// 将已分配的端口写入 status
	clbbinding.SortPortBindings(newBindings)
	if !reflect.DeepEqual(newBindings, status.PortBindings) {
		status.PortBindings = newBindings
		if len(allocatedPorts) > 0 { // 有分配到端口，更新 state 为 Allocated
			status.State = networkingv1alpha1.CLBBindingStateAllocated
		}
		if err := r.Status().Update(ctx, bd.GetObject()); err != nil {
			// 更新状态失败，释放已分配端口（按持有者校验，不会误删已被他人接管的端口）
			releasePorts()
			return errors.WithStack(err)
		}
		// 端口记录已落盘，把内存预占转为已提交，周期对账时才会以 status 为准。
		for _, allocatedPort := range allocatedPorts {
			if !allocatedPort.Commit() {
				log.FromContext(ctx).Info("allocation record was replaced during commit, will reconcile again",
					"pool", allocatedPort.Name, "lb", allocatedPort.LbId, "port", allocatedPort.Port)
			}
		}
		for _, pool := range allocatedPorts.Pools() {
			notifyPortPoolReconcile(pool)
		}
	}
	return nil
}

// tryRequestScaleUp 尝试请求端口池扩容，检查 CLBPortPool 是否启用了自动创建且未达到上限，
// 使用 CAS 保证并发安全，只有第一个请求成功的才通知 CLBPortPool reconcile。
func (r *CLBBindingReconciler[T]) tryRequestScaleUp(ctx context.Context, poolName string) {
	// CAS 设标记，如果已有请求在先则跳过
	if !portpool.Allocator.RequestScaleUp(poolName) {
		return
	}
	// 检查 CLBPortPool 是否可以扩容
	cpp := &networkingv1alpha1.CLBPortPool{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: poolName}, cpp); err != nil {
		log.FromContext(ctx).Error(err, "failed to get CLBPortPool for scale-up check", "pool", poolName)
		portpool.Allocator.ResetScaleUpRequest(poolName) // 获取失败，重置标记
		return
	}
	if cpp.Spec.AutoCreate == nil || !cpp.Spec.AutoCreate.Enabled {
		portpool.Allocator.ResetScaleUpRequest(poolName) // 未启用自动创建，重置标记
		return
	}
	if cpp.Spec.AutoCreate.MaxLoadBalancers != nil {
		autoCreatedNum := uint16(0)
		for _, lbStatus := range cpp.Status.LoadbalancerStatuses {
			if util.GetValue(lbStatus.AutoCreated) {
				autoCreatedNum++
			}
		}
		if autoCreatedNum >= *cpp.Spec.AutoCreate.MaxLoadBalancers {
			portpool.Allocator.ResetScaleUpRequest(poolName) // 已达到最大 CLB 数量限制，重置标记
			return
		}
	}
	// 满足扩容条件，通知 CLBPortPool reconcile
	notifyPortPoolReconcile(poolName)
}

func (r *CLBBindingReconciler[T]) ensureState(ctx context.Context, bd clbbinding.CLBBinding, state networkingv1alpha1.CLBBindingState) error {
	status := bd.GetStatus()
	if status.State == state {
		return nil
	}
	status.State = state
	status.Message = ""
	log.FromContext(ctx).V(5).Info("ensure state", "state", state)
	if err := r.Status().Update(ctx, bd.GetObject()); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// sameBackendGeneration 判断当前同名后端是否仍是本 binding 对应的那一代对象。
// 滚动更新时旧 Pod 删除、新 Pod 可能复用同一 IP，此时旧 CPB 的 cleanup 不能
// 按 IP 去解绑新一代绑定的 target。没有 ownerReference（例如保留 IP 场景）时
// 无法判断代次，按同一对象处理。
func sameBackendGeneration(bd clbbinding.CLBBinding, backend clbbinding.Backend) bool {
	if backend == nil {
		return false
	}
	refs := bd.GetObject().GetOwnerReferences()
	if len(refs) == 0 {
		return true
	}
	for _, ref := range refs {
		if ref.UID == backend.GetObject().GetUID() {
			return true
		}
	}
	return false
}

// 清理 CLBBinding
func (r *CLBBindingReconciler[T]) cleanup(ctx context.Context, bd T) (result ctrl.Result, err error) {
	anno := bd.GetAnnotations()
	if anno == nil {
		anno = make(map[string]string)
	}
	if anno[constant.FinalizedKey] == "true" {
		return result, nil
	}
	log := log.FromContext(ctx)
	status := bd.GetStatus()
	log.Info("cleanup "+bd.GetType(), "bindings", len(status.PortBindings))
	if err = r.ensureState(ctx, bd, networkingv1alpha1.CLBBindingStateDeleting); err != nil {
		return result, errors.WithStack(err)
	}
	// 预先取出后端对象：解绑 target 时只能解绑本代后端的 target。
	backend, backendErr := bd.GetAssociatedObject(ctx, r.Client)
	if backendErr != nil {
		if !apierrors.IsNotFound(errors.Cause(backendErr)) {
			return result, errors.WithStack(backendErr)
		}
		backend = nil
	}
	ch := make(chan error)
	controllerutil.ContainsFinalizer(bd.GetObject(), constant.Finalizer)
	for i := range status.PortBindings {
		go func(binding *networkingv1alpha1.PortBindingStatus) {
			isListenerPrecreated, modeKnown, err := r.resolvePrecreateModeForCleanup(ctx, binding.Pool)
			if err != nil {
				ch <- err
				return
			}
			if !modeKnown {
				ch <- r.cleanupPortBindingWithoutPool(ctx, bd, binding, log)
				return
			}
			ch <- r.cleanupPortBinding(ctx, bd, binding, log, isListenerPrecreated, backend)
		}(status.PortBindings[i].DeepCopy())
	}
	for range status.PortBindings {
		e := <-ch
		if e != nil {
			err = multierr.Append(err, e)
		}
	}
	if err != nil {
		return result, errors.WithStack(err)
	}
	// 全部解绑完成，打上标记，避免重复释放端口导致冲突（比如刚释放完端口又被其它 pod 分配，然后再次进入cleanup时又被清理，有可能再次分配给其它 pod，导致相同ip:port被重复分配）
	anno[constant.FinalizedKey] = "true"
	bd.SetAnnotations(anno)
	if err := r.Update(ctx, bd.GetObject()); err != nil {
		return result, errors.WithStack(err)
	}
	// 释放已分配端口：只释放仍属于本对象的记录，过期 cleanup 不会抹掉新持有者的占用
	log.V(5).Info("release allocated ports", "bindings", status.PortBindings)
	holder := bindingHolder(bd)
	pools := make(map[string]struct{})
	for _, binding := range status.PortBindings {
		if portpool.Allocator.ReleaseBinding(&binding, holder) == portpool.ReleaseOK {
			pools[binding.Pool] = struct{}{}
		}
	}
	for pool := range pools {
		notifyPortPoolReconcile(pool)
	}
	// 清理完成，检查 obj 是否是正常状态，如果是，通常是手动删除 CLBBinding 场景，此时触发一次 obj 对账，让被删除的 CLBBinding 重新创建出来
	backend, err = bd.GetAssociatedObject(ctx, r.Client)
	if err != nil {
		if apierrors.IsNotFound(err) { // 后端没有重建出来，忽略
			return result, nil
		}
		return result, errors.WithStack(err)
	}
	if !backend.GetDeletionTimestamp().IsZero() { // 忽略正在删除的后端
		return result, nil
	}
	// 新的同名后端已经创建，通知对应 Controller 重新对账，以便让新的 CLBBinding 创建出来
	backend.TriggerReconcile()
	return result, nil
}

// resolvePrecreateModeForCleanup 在显式解绑/删除 CLBBinding 时确认池的预创建模式：
// 优先读分配器缓存；池已移出缓存（删除中/未就绪）时回查 CLBPortPool CR；
// 仅当 CR 明确 NotFound 时返回 modeKnown=false，绝不将缺失元数据静默猜成动态模式。
func (r *CLBBindingReconciler[T]) resolvePrecreateModeForCleanup(ctx context.Context, poolName string) (precreate bool, modeKnown bool, err error) {
	if pool := portpool.Allocator.GetPool(poolName); pool != nil {
		return pool.IsPrecreateListenerEnabled(), true, nil
	}
	cpp := &networkingv1alpha1.CLBPortPool{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: poolName}, cpp); err != nil {
		if apierrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, errors.WithStack(err)
	}
	precreate = cpp.Spec.ListenerPrecreate != nil && cpp.Spec.ListenerPrecreate.Enabled
	return precreate, true, nil
}

// cleanupPortBindingWithoutPool 在端口池 CR 与分配器元数据均缺失时的安全清理路径：
// 禁止猜测动态模式、禁止按端口回查删除可能已被复用的监听器；
// 仅按原 ListenerId 核实资源是否已被池级清理：已不存在则放行，仍存在或无 ListenerId/查询失败则
// 保留记录与 finalizer 并返回可诊断错误与事件。
func (r *CLBBindingReconciler[T]) cleanupPortBindingWithoutPool(ctx context.Context, bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus, log logr.Logger) error {
	if binding.ListenerId == "" {
		msg := fmt.Sprintf(
			"port pool %q not found and binding has no listenerId (clb %s/%s port %d/%s); refuse to delete by port without pool metadata",
			binding.Pool, binding.Region, binding.LoadbalancerId, binding.LoadbalancerPort, binding.Protocol,
		)
		r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "PoolMetadataMissing", msg)
		log.Info(msg)
		return errors.New(msg)
	}
	lis, err := clb.GetListenerById(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId)
	if err != nil {
		if clb.IsLoadBalancerNotExistsError(err) || clb.IsListenerNotFound(err) {
			log.Info("listener or lb already gone when cleaning up binding without pool metadata",
				"pool", binding.Pool, "lbId", binding.LoadbalancerId, "listenerId", binding.ListenerId)
			return nil
		}
		return errors.WithStack(err)
	}
	if lis == nil {
		log.Info("listener already removed when cleaning up binding without pool metadata",
			"pool", binding.Pool, "lbId", binding.LoadbalancerId, "listenerId", binding.ListenerId)
		return nil
	}
	msg := fmt.Sprintf(
		"port pool %q not found while listener %s still exists on clb %s/%s (port %d/%s); cannot confirm listenerPrecreate mode, keep binding and finalizer for manual cleanup",
		binding.Pool, binding.ListenerId, binding.Region, binding.LoadbalancerId, binding.LoadbalancerPort, binding.Protocol,
	)
	r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "PoolMetadataMissing", msg)
	log.Info(msg)
	return errors.New(msg)
}

// 解绑：
// 1）预创建监听器场景：解绑本代后端的 target，监听器保留
// 2）其它：按记录的 listenerId 删除监听器
func (r *CLBBindingReconciler[T]) cleanupPortBinding(ctx context.Context, bd clbbinding.CLBBinding, binding *networkingv1alpha1.PortBindingStatus, log logr.Logger, isListenerPrecreated bool, backend clbbinding.Backend) error {
	log.V(2).Info("cleanupPortBinding")
	if isListenerPrecreated { // 预创建监听器，仅解绑 rs
		if binding.ListenerId == "" {
			return nil
		}
		if !sameBackendGeneration(bd, backend) {
			// 后端已被同名新对象替代（或已删除）：监听器上的 target 属于新一代绑定，
			// 不能调用 DeregisterAllTargets 把对方的后端一起清掉。
			log.Info("skip deregister targets: backend has been replaced or removed",
				"listenerId", binding.ListenerId, "lb", binding.LoadbalancerId)
			return nil
		}
		target := clb.Target{TargetIP: backend.GetIP(), TargetPort: int64(binding.Port)}
		if util.IsIPv6LB(binding.AddressIPVersion) && backend.GetIPv6() != "" {
			target.TargetIP = backend.GetIPv6()
		}
		if target.TargetIP == "" {
			return nil
		}
		if err := clb.DeregisterTargetsForListener(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId, &target); err != nil {
			errCause := errors.Cause(err)
			if clb.IsLoadBalancerNotExistsError(errCause) || clb.IsListenerNotFound(errCause) {
				log.Info("listener or lb not found when deregister target, ignore")
				return nil
			}
			return errors.WithStack(err)
		}
		return nil
	}
	// 非预创建监听器：只能按 status 中记录的 listenerId 删除。
	// 没有 listenerId 时无法证明监听器归属，按端口盲删会删掉后来者刚创建的监听器，
	// 这条路径是「先分配方 listenerId 消失、双方都 Bound」的直接来源。
	if binding.ListenerId == "" {
		msg := fmt.Sprintf(
			"skip deleting listener for %s/%s:%d/%s: listener id is missing, ownership cannot be proven",
			binding.Pool, binding.LoadbalancerId, binding.LoadbalancerPort, binding.Protocol,
		)
		r.Recorder.Event(bd.GetObject(), corev1.EventTypeWarning, "ListenerIdMissing", msg)
		log.Info(msg)
		return nil
	}
	cache := clb.GetListenerCache(clb.LBKey{Region: binding.Region, LbId: binding.LoadbalancerId})
	if err := clb.DeleteListenerById(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId); err != nil {
		errCause := errors.Cause(err)
		switch {
		case clb.IsListenerNotFound(errCause), clb.IsLoadBalancerNotExistsError(errCause):
			log.Info("listener or lb not found when cleanup, ignore")
			cache.EnsureRemovedById(ctx, binding.LoadbalancerPort, binding.Protocol, binding.ListenerId)
			return nil
		case errCause == clb.ErrOtherListenerNotFound:
			// 同批其它监听器已被并发删除导致本批未执行：按自己的 listenerId 重试，
			// 不再按端口反查后删除（那样可能删掉别人的监听器）。
			log.Info("delete listener conflict with other listener not found, retry by listener id")
			if err := clb.DeleteListener(ctx, binding.Region, binding.LoadbalancerId, binding.ListenerId); err != nil {
				if clb.IsListenerNotFound(errors.Cause(err)) || clb.IsLoadBalancerNotExistsError(errors.Cause(err)) {
					cache.EnsureRemovedById(ctx, binding.LoadbalancerPort, binding.Protocol, binding.ListenerId)
					return nil
				}
				return errors.WithStack(err)
			}
			cache.EnsureRemovedById(ctx, binding.LoadbalancerPort, binding.Protocol, binding.ListenerId)
			return nil
		default:
			return errors.WithStack(err)
		}
	}
	cache.EnsureRemovedById(ctx, binding.LoadbalancerPort, binding.Protocol, binding.ListenerId)
	return nil
}

func generatePortsFromAnnotation(anno string) (ports []networkingv1alpha1.PortEntry, err error) {
	rd := bufio.NewReader(strings.NewReader(anno))
	for {
		line, _, err := rd.ReadLine()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		fields := strings.Fields(string(line))
		if len(fields) < 3 {
			return nil, fmt.Errorf("invalid port mapping: %s", string(line))
		}
		portStr := fields[0]
		portUint64, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("bad port number in port mapping: %s", string(line))
		}
		port := uint16(portUint64)
		protocol := fields[1]
		pools := strings.Split(fields[2], ",")
		var useSamePortAcrossPools *bool
		var certSecretName *string
		if len(fields) >= 4 {
			options := fields[3]
			optionList := strings.Split(options, ",")
			for _, option := range optionList {
				kv := strings.Split(option, "=")
				if len(kv) == 1 {
					switch kv[0] {
					case "useSamePortAcrossPools":
						b := true
						useSamePortAcrossPools = &b
					}
				} else if len(kv) == 2 {
					key := kv[0]
					value := kv[1]
					switch key {
					case "certSecret":
						certSecretName = &value
					}
				}
			}
		}
		ports = append(ports, networkingv1alpha1.PortEntry{
			Port:                   port,
			Protocol:               protocol,
			Pools:                  pools,
			UseSamePortAcrossPools: useSamePortAcrossPools,
			CertSecretName:         certSecretName,
		})
	}
	return
}

func generateCLBBindingSpec(anno, enablePortMappings string) (*networkingv1alpha1.CLBBindingSpec, error) {
	ports, err := generatePortsFromAnnotation(anno)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	spec := &networkingv1alpha1.CLBBindingSpec{}
	spec.Ports = ports
	if enablePortMappings == "false" {
		spec.Disabled = util.GetPtr(true)
	}
	return spec, nil
}

func (r *CLBBindingReconciler[T]) syncCLBBinding(ctx context.Context, obj client.Object, binding T) (result ctrl.Result, err error) {
	if !obj.GetDeletionTimestamp().IsZero() { // 忽略正在删除的 Object
		return
	}
	anno := obj.GetAnnotations()

	portMappings := anno[constant.CLBPortMappingsKey]

	bd := binding.GetObject()
	err = r.Get(ctx, client.ObjectKeyFromObject(obj), bd)
	// 获取 obj 的注解
	enablePortMappings := anno[constant.EnableCLBPortMappingsKey]
	switch enablePortMappings {
	case "true", "false": // 确保 CLBBinding 存在且符合预期
		// 获取 obj 对应的 CLBBinding
		if err != nil {
			if apierrors.IsNotFound(err) { // 不存在，自动创建
				// 没有 CLBBinding，自动创建
				bd.SetName(obj.GetName())
				bd.SetNamespace(obj.GetNamespace())
				// 生成期望的 CLBBindingSpec
				spec, err := generateCLBBindingSpec(portMappings, enablePortMappings)
				if err != nil {
					return result, errors.Wrapf(err, "failed to generate %s spec", binding.GetType())
				}
				*binding.GetSpec() = *spec
				// 给 CLBBinding 添加 OwnerReference，让 obj 被删除时，CLBBinding 也被清理，保留 IP 场景除外
				if obj.GetAnnotations()[constant.Ratain] != "true" {
					if err := controllerutil.SetOwnerReference(obj, bd, r.Scheme); err != nil {
						return result, errors.WithStack(err)
					}
				}
				log.FromContext(ctx).V(5).Info("create clbbinding", "binding", bd)
				if err := r.Create(ctx, bd); err != nil {
					if apierrors.IsAlreadyExists(err) { // 已存在，通常是刚刚创建了但 cache 还没更新导致，忽略错误
						return result, nil
					} else {
						r.Recorder.Eventf(obj, corev1.EventTypeWarning, "CreateCLBBinding", "create %s %s failed: %s", binding.GetType(), obj.GetName(), err.Error())
						return result, errors.WithStack(err)
					}
				}
				r.Recorder.Eventf(obj, corev1.EventTypeNormal, "CreateCLBBinding", "create %s %s successfully", binding.GetType(), obj.GetName())
			} else { // 其它错误，直接返回错误
				return result, errors.WithStack(err)
			}
		} else { // 存在
			// 正在删除，重新入队（滚动更新场景，旧的解绑完，确保 CLBBinding 要重建出来）
			if !binding.GetDeletionTimestamp().IsZero() {
				log.FromContext(ctx).Info("wait old clbbinding to be deleted, will retry", "binding", binding)
				result.RequeueAfter = time.Second
				return result, nil
			}
			objRecreated := false
			for _, ref := range binding.GetOwnerReferences() {
				gvk := obj.GetObjectKind().GroupVersionKind()
				if ref.Kind == gvk.Kind && ref.Name == obj.GetName() && ref.APIVersion == gvk.GroupVersion().String() {
					if ref.UID != obj.GetUID() {
						objRecreated = true
					}
					break
				}
			}
			if objRecreated { // 检测到 obj 已被重建，CLBBinding 在等待被 GC 清理，重新入队，以便被 GC 清理后重新对账让新的 CLBBinding 被创建出来
				result.RequeueAfter = 3 * time.Second
				r.Recorder.Event(obj, corev1.EventTypeNormal, "WaitCLBBindingGC", "wait old clbbinding to be deleted")
				return result, nil
			}
			// CLBBinding 存在且没有被删除，对账 spec 是否符合预期
			spec, err := generateCLBBindingSpec(portMappings, enablePortMappings)
			if err != nil {
				return result, errors.Wrap(err, "failed to generate CLBBinding spec")
			}
			actualSpec := binding.GetSpec()
			if !reflect.DeepEqual(*actualSpec, *spec) { // spec 不一致，更新
				log.FromContext(ctx).Info("update clbbinding", "oldSpec", *actualSpec, "newSpec", *spec)
				*actualSpec = *spec
				if err := r.Update(ctx, bd); err != nil {
					r.Recorder.Eventf(obj, corev1.EventTypeWarning, "CLBBindingChanged", "update %s %s failed: %s", binding.GetType(), obj.GetName(), err.Error())
					return result, errors.WithStack(err)
				}
				r.Recorder.Eventf(obj, corev1.EventTypeNormal, "CLBBindingChanged", "update %s %s successfully", binding.GetType(), obj.GetName())
			}
		}
	default:
		// 没有配置注解
		if err == nil { // 没有错误，说明获取 CLBBinding 成功，删除掉这个多余的 CLBBinding
			r.Recorder.Eventf(obj, corev1.EventTypeNormal, "DeleteCLBBinding", "delete %s %s", binding.GetType(), obj.GetName())
			if err := r.Delete(ctx, bd); err != nil {
				return result, errors.WithStack(err)
			}
		}
	}
	if apierrors.IsNotFound(err) {
		return result, nil
	}
	return
}

func shouldNotify(portpool client.Object, spec networkingv1alpha1.CLBBindingSpec, status networkingv1alpha1.CLBBindingStatus) bool {
	if !portpool.GetDeletionTimestamp().IsZero() {
		// 池删除中：通知所有仍引用该池的绑定（含 Bound/Allocated/Failed），让它们
		// 停止正常对账并保留清理记录；普通池更新仍按下面的待分配状态筛选。
		for _, port := range spec.Ports {
			if slices.Contains(port.Pools, portpool.GetName()) {
				return true
			}
		}
		for _, binding := range status.PortBindings {
			if binding.Pool == portpool.GetName() {
				return true
			}
		}
		return false
	}
	switch status.State {
	case "", networkingv1alpha1.CLBBindingStatePending, // 还未分配端口的状态，触发对账分配端口
		networkingv1alpha1.CLBBindingStateNoPortAvailable,        // 分配过端口但当时端口不足，触发一次对账重新分配
		networkingv1alpha1.CLBBindingStatePortPoolNotFound,       // 之前端口池不存在，但现在有了，触发一次对账以便分配端口。通常是 apply yaml 场景，端口池和工作负载同时创建，先后顺序不固定导致
		networkingv1alpha1.CLBBindingStatePortPoolNotAllocatable: // 之前端口池不可分配，但现在可以分配了，触发一次对账以便分配端口。通常是端口池还未就绪，等待就绪后自动触发对账重新分配端口
		for _, port := range spec.Ports {
			if slices.Contains(port.Pools, portpool.GetName()) {
				return true
			}
		}
	}
	return false
}
