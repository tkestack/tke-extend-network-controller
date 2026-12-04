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

package v1alpha1

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
)

var _ = Describe("CLBPortPool Webhook", func() {
	var (
		obj       *networkingv1alpha1.CLBPortPool
		oldObj    *networkingv1alpha1.CLBPortPool
		validator CLBPortPoolCustomValidator
		defaulter CLBPortPoolCustomDefaulter
	)

	BeforeEach(func() {
		obj = &networkingv1alpha1.CLBPortPool{}
		oldObj = &networkingv1alpha1.CLBPortPool{}
		validator = CLBPortPoolCustomValidator{}
		Expect(validator).NotTo(BeNil(), "Expected validator to be initialized")
		defaulter = CLBPortPoolCustomDefaulter{}
		Expect(defaulter).NotTo(BeNil(), "Expected defaulter to be initialized")
		Expect(oldObj).NotTo(BeNil(), "Expected oldObj to be initialized")
		Expect(obj).NotTo(BeNil(), "Expected obj to be initialized")
		// TODO (user): Add any setup logic common to all tests
	})

	AfterEach(func() {
		// TODO (user): Add any teardown logic common to all tests
	})

	Context("When creating CLBPortPool under Defaulting Webhook", func() {
		// TODO (user): Add logic for defaulting webhooks
		// Example:
		// It("Should apply defaults when a required field is empty", func() {
		//     By("simulating a scenario where defaults should be applied")
		//     obj.SomeFieldWithDefault = ""
		//     By("calling the Default method to apply defaults")
		//     defaulter.Default(ctx, obj)
		//     By("checking that the default values are set")
		//     Expect(obj.SomeFieldWithDefault).To(Equal("default_value"))
		// })
	})

	Context("When creating or updating CLBPortPool under Validating Webhook", func() {
	})

})

func TestCLBPortPoolValidator_ListenerQuotaAndEndPort(t *testing.T) {
	validator := CLBPortPoolCustomValidator{}
	ctx := context.Background()

	t.Run("允许同时配置 listenerQuota 和 endPort（关闭 autoCreate）", func(t *testing.T) {
		endPort := uint16(10799)
		quota := uint16(200)
		pool := &networkingv1alpha1.CLBPortPool{}
		pool.Name = "pool-quota-and-endport"
		pool.Spec = networkingv1alpha1.CLBPortPoolSpec{
			StartPort:               10700,
			EndPort:                 &endPort,
			ListenerQuota:           &quota,
			ExsistedLoadBalancerIDs: []string{"lb-3fd8n80c"},
			AutoCreate:              &networkingv1alpha1.AutoCreateConfig{Enabled: false},
		}
		if _, err := validator.ValidateCreate(ctx, pool); err != nil {
			t.Fatalf("ValidateCreate should allow listenerQuota + endPort, got: %v", err)
		}
		if _, err := validator.ValidateUpdate(ctx, &networkingv1alpha1.CLBPortPool{}, pool); err != nil {
			t.Fatalf("ValidateUpdate should allow listenerQuota + endPort, got: %v", err)
		}
	})

	t.Run("endPort 小于等于 startPort 仍被拒绝", func(t *testing.T) {
		endPort := uint16(10700)
		quota := uint16(200)
		pool := &networkingv1alpha1.CLBPortPool{}
		pool.Name = "pool-invalid-endport"
		pool.Spec = networkingv1alpha1.CLBPortPoolSpec{
			StartPort:               10700,
			EndPort:                 &endPort,
			ListenerQuota:           &quota,
			ExsistedLoadBalancerIDs: []string{"lb-3fd8n80c"},
		}
		if _, err := validator.ValidateCreate(ctx, pool); err == nil {
			t.Fatal("ValidateCreate should reject endPort <= startPort")
		}
	})

	t.Run("仍拒绝同时配置 listenerQuota 和 autoCreate.enabled=true", func(t *testing.T) {
		endPort := uint16(10799)
		quota := uint16(200)
		pool := &networkingv1alpha1.CLBPortPool{}
		pool.Name = "pool-quota-and-autocreate"
		pool.Spec = networkingv1alpha1.CLBPortPoolSpec{
			StartPort:               10700,
			EndPort:                 &endPort,
			ListenerQuota:           &quota,
			ExsistedLoadBalancerIDs: []string{"lb-3fd8n80c"},
			AutoCreate:              &networkingv1alpha1.AutoCreateConfig{Enabled: true},
		}
		_, err := validator.ValidateCreate(ctx, pool)
		if err == nil {
			t.Fatal("ValidateCreate should reject listenerQuota + autoCreate.enabled=true")
		}
		if !strings.Contains(err.Error(), "autoCreate should not be enabled if listenerQuota is specified") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
