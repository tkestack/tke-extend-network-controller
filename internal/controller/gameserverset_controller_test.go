/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	gamekruiseiov1alpha1 "github.com/openkruise/kruise-game/apis/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/tkestack/tke-extend-network-controller/internal/constant"
)

var gssGVK = schema.GroupVersionKind{Group: "game.kruise.io", Version: "v1alpha1", Kind: "GameServerSet"}

// newGSSWithCompletionPolicy 用 unstructured 创建 GSS，模拟用户通过 kubectl 提交的对象。
// completionPolicy 是 OKG v1.2.0 新增字段，本项目依赖的 kruise-game 结构体中没有它。
func newGSSWithCompletionPolicy(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gssGVK)
	u.SetNamespace("default")
	u.SetName(name)
	Expect(unstructured.SetNestedField(u.Object, int64(1), "spec", "replicas")).To(Succeed())
	Expect(unstructured.SetNestedField(u.Object, map[string]any{
		"maxUnavailable":  int64(2),
		"podUpdatePolicy": "InPlaceIfPossible",
		"completionPolicy": map[string]any{
			"serviceQualities": []any{
				map[string]any{"name": "ugc-a", "state": true, "result": "Ready"},
			},
		},
	}, "spec", "updateStrategy", "rollingUpdate")).To(Succeed())
	return u
}

func getGSSUnstructured(ctx context.Context, key types.NamespacedName) *unstructured.Unstructured {
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(gssGVK)
	Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
	return got
}

func hasCompletionPolicy(u *unstructured.Unstructured) bool {
	_, found, err := unstructured.NestedMap(u.Object, "spec", "updateStrategy", "rollingUpdate", "completionPolicy")
	Expect(err).NotTo(HaveOccurred())
	return found
}

var _ = Describe("GameServerSet Controller", func() {
	noop := func(context.Context, *gamekruiseiov1alpha1.GameServerSet) (ctrl.Result, error) {
		return ctrl.Result{}, nil
	}

	Context("When managing the finalizer", func() {
		It("should keep spec fields unknown to the compiled GameServerSet type", func() {
			ctx := context.Background()
			key := types.NamespacedName{Namespace: "default", Name: "gss-finalizer-keep-fields"}
			Expect(k8sClient.Create(ctx, newGSSWithCompletionPolicy(key.Name))).To(Succeed())

			By("adding the finalizer")
			_, err := ReconcileWithFinalizer(ctx, ctrl.Request{NamespacedName: key}, k8sClient, &gamekruiseiov1alpha1.GameServerSet{}, noop, noop)
			Expect(err).NotTo(HaveOccurred())

			got := getGSSUnstructured(ctx, key)
			Expect(got.GetFinalizers()).To(ContainElement(constant.Finalizer))
			Expect(hasCompletionPolicy(got)).To(BeTrue(), "completionPolicy should survive adding the finalizer")
			ru, _, err := unstructured.NestedMap(got.Object, "spec", "updateStrategy", "rollingUpdate")
			Expect(err).NotTo(HaveOccurred())
			Expect(ru).To(HaveKeyWithValue("maxUnavailable", BeNumerically("==", 2)))

			By("removing the finalizer on deletion")
			Expect(k8sClient.Delete(ctx, got)).To(Succeed())
			_, err = ReconcileWithFinalizer(ctx, ctrl.Request{NamespacedName: key}, k8sClient, &gamekruiseiov1alpha1.GameServerSet{}, noop, noop)
			Expect(err).NotTo(HaveOccurred())

			deleted := &unstructured.Unstructured{}
			deleted.SetGroupVersionKind(gssGVK)
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key, deleted))
			}).Should(BeTrue())
		})

		// 对照组：证明测试环境复现了生产问题——用依赖版本的结构体做全量 Update 会抹掉新字段。
		// 若这里不再丢字段（例如升级了 kruise-game 依赖），上面的用例将无法覆盖原问题，需要同步调整。
		It("control: a typed full Update drops the unknown field", func() {
			ctx := context.Background()
			key := types.NamespacedName{Namespace: "default", Name: "gss-typed-update-drops-fields"}
			Expect(k8sClient.Create(ctx, newGSSWithCompletionPolicy(key.Name))).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(context.Background(), &gamekruiseiov1alpha1.GameServerSet{
					ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
				})
			})

			typed := &gamekruiseiov1alpha1.GameServerSet{}
			Expect(k8sClient.Get(ctx, key, typed)).To(Succeed())
			typed.Labels = map[string]string{"touched": "true"}
			Expect(k8sClient.Update(ctx, typed)).To(Succeed())

			Expect(hasCompletionPolicy(getGSSUnstructured(ctx, key))).To(BeFalse(),
				"expected typed Update to drop completionPolicy; if not, the regression test above no longer reproduces the bug")
		})
	})
})
