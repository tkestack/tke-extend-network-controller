package app

import (
	"context"
	"os"
	"time"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"github.com/tkestack/tke-extend-network-controller/internal/portpool"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

var scheme = runtime.NewScheme()

func init() {
	// Add API to schema
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))     // k8s native resources
	utilruntime.Must(networkingv1alpha1.AddToScheme(scheme)) // tke-extend-network-controller CRDs
	// utilruntime.Must(kruisegamev1alpha1.AddToScheme(scheme)) // OKG CRDs
	// utilruntime.Must(agonesv1.AddToScheme(scheme))           // Agones CRDs
}

// allocationReconcileInterval 是全量对账端口分配表的周期。
// 单次分配、释放是增量维护的，这里用 CPB/CNB status 周期性重建，
// 修正进程内状态与持久化状态之间的偏差。
const allocationReconcileInterval = 5 * time.Minute

func SetupManager(mgr ctrl.Manager, opts manager.Options) {
	if err := mgr.Add(&initCache{mgr.GetAPIReader(), mgr.GetEventRecorderFor("clbportpool-controller")}); err != nil {
		setupLog.Error(err, "problem add init cache")
		os.Exit(1)
	}

	SetupControllers(mgr)
	SetupWebhooks(mgr)

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
}

// initCache 负责在 leader 选举成功后重建端口分配表，并周期性对账。
//
// 分配表是进程内的加速索引，事实源是 CPB/CNB 的 status.portBindings。
// 重建完成前分配器保持未就绪，绑定对账会等待，避免在空表上分配端口与存量绑定冲突。
type initCache struct {
	// 直接从 API Server 读取，避免重建分配表时读到滞后的 informer 缓存，
	// 把刚写入 status 的端口当作空闲。
	reader client.Reader
	record.EventRecorder
}

func (i *initCache) NeedLeaderElection() bool {
	return true
}

func (i *initCache) Start(ctx context.Context) error {
	setupLog.Info("starting init cache")
	defer func() {
		// 丢失 leader 后本进程不再分配端口，标记未就绪；
		// 重新选主时会再次执行重建。
		portpool.Allocator.SetReady(false)
		setupLog.Info("end init cache")
	}()

	for {
		if err := i.rebuild(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			setupLog.Error(err, "failed to build port allocation snapshot, retry later")
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
			}
			continue
		}
		break
	}
	portpool.Allocator.SetReady(true)
	setupLog.Info("port allocation snapshot is ready")

	ticker := time.NewTicker(allocationReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := i.rebuild(ctx); err != nil {
				setupLog.Error(err, "failed to reconcile port allocation snapshot")
			}
		}
	}
}

// rebuild 用端口池 status 与 CPB/CNB status 重建内存分配表。
func (i *initCache) rebuild(ctx context.Context) error {
	// 初始化端口池
	ppl := &networkingv1alpha1.CLBPortPoolList{}
	if err := i.reader.List(ctx, ppl); err != nil {
		return err
	}
	pools := make(map[string]*networkingv1alpha1.CLBPortPool, len(ppl.Items))
	for index := range ppl.Items {
		pp := &ppl.Items[index]
		pools[pp.Name] = pp
		portpool.Allocator.EnsurePool(pp)

		lbKeys := []portpool.LBKey{}
		for _, lbStatus := range pp.Status.LoadbalancerStatuses {
			if lbStatus.State != networkingv1alpha1.LoadBalancerStateNotFound {
				lbKeys = append(lbKeys, portpool.NewLBKey(lbStatus.LoadbalancerID, pp.GetRegion()))
			}
		}
		if err := portpool.Allocator.EnsureLbIds(pp.Name, lbKeys); err != nil {
			return err
		}
	}

	snapshotStart := time.Now()
	records, err := collectAllocationRecords(ctx, i.reader)
	if err != nil {
		return err
	}
	conflicts := portpool.Allocator.Rebuild(records, snapshotStart, time.Now())
	for _, conflict := range conflicts {
		setupLog.Info("port is declared by multiple bindings, keep the earliest one and reallocate the others",
			"pool", conflict.Pool, "lb", conflict.LBKey.LbId, "port", conflict.ProtocolPort.Port,
			"protocol", conflict.ProtocolPort.Protocol,
			"winner", conflict.Winner.String(), "losers", len(conflict.Losers))
		if pool, ok := pools[conflict.Pool]; ok {
			i.EventRecorder.Eventf(pool, corev1.EventTypeWarning, "PortAllocationConflict",
				"port %s:%d-%d/%s is declared by multiple bindings, keep %s and reallocate others",
				conflict.LBKey.LbId, conflict.ProtocolPort.Port, conflict.ProtocolPort.EndPort,
				conflict.ProtocolPort.Protocol, conflict.Winner.String())
		}
	}
	return nil
}

// collectAllocationRecords 汇总所有 CPB/CNB status 中已分配的端口。
// 持有者身份用对象 UID，创建时间用于同一端口被多个绑定声明时确定保留方。
func collectAllocationRecords(ctx context.Context, reader client.Reader) ([]portpool.AllocationRecord, error) {
	records := []portpool.AllocationRecord{}

	pbl := &networkingv1alpha1.CLBPodBindingList{}
	if err := reader.List(ctx, pbl); err != nil {
		return nil, err
	}
	for index := range pbl.Items {
		cpb := &pbl.Items[index]
		if cpb.Annotations[constant.FinalizedKey] == "true" {
			continue
		}
		holder := portpool.Holder{
			UID:       cpb.UID,
			Kind:      "CLBPodBinding",
			Namespace: cpb.Namespace,
			Name:      cpb.Name,
		}
		for j := range cpb.Status.PortBindings {
			binding := &cpb.Status.PortBindings[j]
			records = append(records, portpool.AllocationRecord{
				Pool:         binding.Pool,
				LBKey:        portpool.NewLBKeyFromBinding(binding),
				ProtocolPort: portpool.NewProtocolPortFromBinding(binding),
				Holder:       holder,
				CreatedAt:    cpb.CreationTimestamp.UnixNano(),
			})
		}
	}

	npbl := &networkingv1alpha1.CLBNodeBindingList{}
	if err := reader.List(ctx, npbl); err != nil {
		return nil, err
	}
	for index := range npbl.Items {
		cnb := &npbl.Items[index]
		if cnb.Annotations[constant.FinalizedKey] == "true" {
			continue
		}
		holder := portpool.Holder{
			UID:  cnb.UID,
			Kind: "CLBNodeBinding",
			Name: cnb.Name,
		}
		for j := range cnb.Status.PortBindings {
			binding := &cnb.Status.PortBindings[j]
			records = append(records, portpool.AllocationRecord{
				Pool:         binding.Pool,
				LBKey:        portpool.NewLBKeyFromBinding(binding),
				ProtocolPort: portpool.NewProtocolPortFromBinding(binding),
				Holder:       holder,
				CreatedAt:    cnb.CreationTimestamp.UnixNano(),
			})
		}
	}
	return records, nil
}
