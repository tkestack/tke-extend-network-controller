package controller

import (
	"context"
	"time"

	"github.com/pkg/errors"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	"github.com/tkestack/tke-extend-network-controller/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type ObjectWrapper interface {
	GetObject() client.Object
}

func Reconcile[T client.Object](ctx context.Context, req ctrl.Request, apiClient client.Client, obj T, sync func(ctx context.Context, obj T) (ctrl.Result, error)) (ctrl.Result, error) {
	if err := apiClient.Get(ctx, req.NamespacedName, obj); err != nil {
		err = client.IgnoreNotFound(err)
		if err != nil {
			return ctrl.Result{}, errors.WithStack(err)
		} else {
			return ctrl.Result{}, nil
		}
	}
	result, err := sync(ctx, obj)
	if err != nil {
		if apierrors.IsConflict(err) {
			if !result.Requeue && result.RequeueAfter == 0 {
				logger := log.FromContext(ctx)
				if logger.GetV() > 2 {
					logger.Info("requeue due to k8s api conflict", "err", err)
				} else {
					logger.Info("requeue due to k8s api conflict")
				}
				result.RequeueAfter = 20 * time.Millisecond
			}
			return result, nil
		}
		return result, errors.WithStack(err)
	}
	return result, nil
}

func ReconcileWithFinalizer[T client.Object](ctx context.Context, req ctrl.Request, apiClient client.Client, obj T, syncFunc func(ctx context.Context, obj T) (ctrl.Result, error), cleanupFunc func(ctx context.Context, obj T) (ctrl.Result, error)) (ctrl.Result, error) {
	result, err := Reconcile(ctx, req, apiClient, obj, func(ctx context.Context, obj T) (ctrl.Result, error) {
		if obj.GetDeletionTimestamp().IsZero() { // 没有删除
			// 确保 finalizer 存在，阻塞资源删除
			if !controllerutil.ContainsFinalizer(obj, constant.Finalizer) {
				if err := patchFinalizer(ctx, apiClient, obj, func(o client.Object) bool {
					return controllerutil.AddFinalizer(o, constant.Finalizer)
				}); err != nil {
					return ctrl.Result{}, errors.WithStack(err)
				}
			}
			// 执行同步函数
			result, err := syncFunc(ctx, obj)
			if err != nil {
				return result, errors.WithStack(err)
			}
			return result, nil
		} else { // 正在删除
			// 如果没有 finalizer，说明已经清理过了，直接返回避免重复清理
			if !controllerutil.ContainsFinalizer(obj, constant.Finalizer) {
				return ctrl.Result{}, nil
			}
			// 执行清理函数
			result, err := cleanupFunc(ctx, obj)
			if err != nil {
				return result, errors.WithStack(err)
			}
			if result.Requeue || result.RequeueAfter > 0 {
				return result, nil
			}
			// 移除 finalizer，让资源最终被删除
			if err = patchFinalizer(ctx, apiClient, obj, func(o client.Object) bool {
				return controllerutil.RemoveFinalizer(o, constant.Finalizer)
			}); err != nil {
				if apierrors.IsNotFound(err) { // 资源已被删除，无需更新
					return result, nil
				}
				return result, errors.WithStack(err)
			}
			return result, nil
		}
	})
	if err != nil {
		return result, errors.WithStack(err)
	}
	return result, nil
}

// patchFinalizer 通过 merge patch 只修改 metadata.finalizers，而不是 Update 整个对象。
//
// ReconcileWithFinalizer 也用于外部 CRD（如 OKG 的 GameServerSet），这些对象在本项目里
// 是以编译期依赖的 Go 结构体反序列化的。若外部 CRD 新增了字段（如 OKG v1.2.0 的
// spec.updateStrategy.rollingUpdate.completionPolicy），而依赖版本的结构体中没有该字段，
// Update 会用缺字段的对象整体覆盖服务端对象，导致用户设置的新字段被静默抹掉。
// Patch 只发送 finalizers 的差异，服务端其它字段保持不变；带乐观锁以保留原 Update 的
// 冲突语义（冲突时由 Reconcile 统一 requeue）。
func patchFinalizer(ctx context.Context, apiClient client.Client, obj client.Object, mutate func(client.Object) bool) error {
	base, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return errors.Errorf("failed to deep copy %T", obj)
	}
	if !mutate(obj) {
		return nil
	}
	return apiClient.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func ReconcilePodWithFinalizer[T client.Object](ctx context.Context, req ctrl.Request, apiClient client.Client, obj T, syncFunc func(ctx context.Context, obj T) (ctrl.Result, error), cleanFunc func(ctx context.Context, obj T) (ctrl.Result, error)) (ctrl.Result, error) {
	result, err := Reconcile(ctx, req, apiClient, obj, func(ctx context.Context, obj T) (ctrl.Result, error) {
		if obj.GetDeletionTimestamp().IsZero() { // 没有删除
			// 确保 finalizer 存在
			if !controllerutil.ContainsFinalizer(obj, constant.Finalizer) {
				if err := kube.AddPodFinalizer(ctx, obj, constant.Finalizer); err != nil {
					return ctrl.Result{}, errors.WithStack(err)
				}
			}
			result, err := syncFunc(ctx, obj)
			if err != nil {
				return result, errors.WithStack(err)
			}
			return result, nil
		} else { // 正在删除
			result, err := cleanFunc(ctx, obj)
			if err != nil {
				return result, errors.WithStack(err)
			}
			// 移除 finalizer
			if err = kube.RemovePodFinalizer(ctx, obj, constant.Finalizer); err != nil {
				return result, errors.WithStack(err)
			}
			return result, nil
		}
	})
	if err != nil {
		return result, errors.WithStack(err)
	}
	return result, nil
}
