/*
Copyright 2026 jr42.
Copyright 2026 PKizzle.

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
	"net/netip"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	dynamicprefixiov1alpha1 "github.com/jr42/dynamic-prefix-operator/api/v1alpha1"
)

var _ = Describe("PoolSync Controller", func() {
	const (
		timeout  = time.Second * 10
		interval = time.Millisecond * 250
	)

	Context("When reconciling a CiliumLoadBalancerIPPool", func() {
		const (
			poolName   = "test-pool"
			dpName     = testDPName
			subnetName = testLBPoolName
			// Expected CIDR is calculated from base prefix 2001:db8::/48 with offset 0 and prefixLength 64
			subnetCIDR = testPrefixLen64
		)

		ctx := context.Background()

		BeforeEach(func() {
			createSubnetDynamicPrefix(ctx, dpName, subnetName, subnetCIDR)

			// Create CiliumLoadBalancerIPPool
			pool := &unstructured.Unstructured{}
			pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
			pool.SetName(poolName)
			pool.SetAnnotations(map[string]string{
				AnnotationName:   dpName,
				AnnotationSubnet: subnetName,
			})
			// Set required spec fields
			Expect(unstructured.SetNestedField(pool.Object, []interface{}{}, fieldSpec, fieldBlocks)).To(Succeed())

			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		})

		AfterEach(func() {
			// Cleanup
			pool := &unstructured.Unstructured{}
			pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
			pool.SetName(poolName)
			_ = k8sClient.Delete(ctx, pool)

			dp := &dynamicprefixiov1alpha1.DynamicPrefix{}
			dp.Name = dpName
			_ = k8sClient.Delete(ctx, dp)
		})

		It("should update pool spec.blocks with subnet CIDR", func() {
			recorder := events.NewFakeRecorder(4)
			reconciler := &PoolSyncReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: recorder,
			}

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: poolName},
			})
			Expect(err).NotTo(HaveOccurred())

			// Fetch updated pool
			pool := &unstructured.Unstructured{}
			pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName}, pool)).To(Succeed())

			// Check spec.blocks
			blocks, found, err := unstructured.NestedSlice(pool.Object, fieldSpec, fieldBlocks)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(blocks).To(HaveLen(1))

			block := blocks[0].(map[string]interface{})
			Expect(block[fieldCIDR]).To(Equal(subnetCIDR))

			// Check last-sync annotation
			annotations := pool.GetAnnotations()
			Expect(annotations).To(HaveKey(AnnotationLastSync))
			Eventually(func() string {
				select {
				case event := <-recorder.Events:
					return event
				default:
					return ""
				}
			}, timeout, interval).Should(ContainSubstring(eventReasonPoolUpdated))
			lastSync := annotations[AnnotationLastSync]
			resourceVersion := pool.GetResourceVersion()

			// A steady-state reconcile must not write the pool again.
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: poolName},
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName}, pool)).To(Succeed())
			Expect(pool.GetResourceVersion()).To(Equal(resourceVersion))
			Expect(pool.GetAnnotations()[AnnotationLastSync]).To(Equal(lastSync))
		})
	})

	Context("When reconciling a CiliumCIDRGroup", func() {
		const (
			groupName  = "test-cidr-group"
			dpName     = "test-dp-cidr"
			subnetName = "egress"
			// Expected CIDR is calculated from base prefix 2001:db8::/48 with offset 0 and prefixLength 64
			subnetCIDR = testPrefixLen64
		)

		ctx := context.Background()

		BeforeEach(func() {
			createSubnetDynamicPrefix(ctx, dpName, subnetName, subnetCIDR)

			// Create CiliumCIDRGroup
			group := &unstructured.Unstructured{}
			group.SetGroupVersionKind(DefaultCiliumCIDRGroupGVK)
			group.SetName(groupName)
			group.SetAnnotations(map[string]string{
				AnnotationName:   dpName,
				AnnotationSubnet: subnetName,
			})
			// Set required spec fields
			Expect(unstructured.SetNestedField(group.Object, []interface{}{}, fieldSpec, fieldExternalCIDRs)).To(Succeed())

			Expect(k8sClient.Create(ctx, group)).To(Succeed())
		})

		AfterEach(func() {
			// Cleanup
			group := &unstructured.Unstructured{}
			group.SetGroupVersionKind(DefaultCiliumCIDRGroupGVK)
			group.SetName(groupName)
			_ = k8sClient.Delete(ctx, group)

			dp := &dynamicprefixiov1alpha1.DynamicPrefix{}
			dp.Name = dpName
			_ = k8sClient.Delete(ctx, dp)
		})

		It("should update group spec.externalCIDRs with subnet CIDR", func() {
			reconciler := &PoolSyncReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: groupName},
			})
			Expect(err).NotTo(HaveOccurred())

			// Fetch updated group
			group := &unstructured.Unstructured{}
			group.SetGroupVersionKind(DefaultCiliumCIDRGroupGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: groupName}, group)).To(Succeed())

			// Check spec.externalCIDRs
			cidrs, found, err := unstructured.NestedStringSlice(group.Object, fieldSpec, fieldExternalCIDRs)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(cidrs).To(HaveLen(1))
			Expect(cidrs[0]).To(Equal(subnetCIDR))

			// Check last-sync annotation
			annotations := group.GetAnnotations()
			Expect(annotations).To(HaveKey(AnnotationLastSync))
			lastSync := annotations[AnnotationLastSync]
			resourceVersion := group.GetResourceVersion()

			// A steady-state reconcile must not write the CIDRGroup again.
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: groupName},
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: groupName}, group)).To(Succeed())
			Expect(group.GetResourceVersion()).To(Equal(resourceVersion))
			Expect(group.GetAnnotations()[AnnotationLastSync]).To(Equal(lastSync))
		})
	})

	Context("When DynamicPrefix has no subnet specified", func() {
		const (
			poolName      = "test-pool-main"
			dpName        = "test-dp-main"
			currentPrefix = testPrefixABCDLen48
		)

		ctx := context.Background()

		BeforeEach(func() {
			// Create DynamicPrefix without subnets
			dp := &dynamicprefixiov1alpha1.DynamicPrefix{
				ObjectMeta: metav1.ObjectMeta{
					Name: dpName,
				},
				Spec: dynamicprefixiov1alpha1.DynamicPrefixSpec{
					Acquisition: dynamicprefixiov1alpha1.AcquisitionSpec{
						RouterAdvertisement: &dynamicprefixiov1alpha1.RouterAdvertisementSpec{
							Interface: testInterface,
							Enabled:   ptr.To(true),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dp)).To(Succeed())

			// Update DynamicPrefix status with just current prefix
			dp.Status = dynamicprefixiov1alpha1.DynamicPrefixStatus{
				CurrentPrefix: currentPrefix,
			}
			Expect(k8sClient.Status().Update(ctx, dp)).To(Succeed())

			// Create CiliumLoadBalancerIPPool without subnet annotation
			pool := &unstructured.Unstructured{}
			pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
			pool.SetName(poolName)
			pool.SetAnnotations(map[string]string{
				AnnotationName: dpName,
				// No AnnotationSubnet - should use main prefix
			})
			Expect(unstructured.SetNestedField(pool.Object, []interface{}{}, fieldSpec, fieldBlocks)).To(Succeed())

			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		})

		AfterEach(func() {
			pool := &unstructured.Unstructured{}
			pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
			pool.SetName(poolName)
			_ = k8sClient.Delete(ctx, pool)

			dp := &dynamicprefixiov1alpha1.DynamicPrefix{}
			dp.Name = dpName
			_ = k8sClient.Delete(ctx, dp)
		})

		It("should use the main prefix when no subnet is specified", func() {
			reconciler := &PoolSyncReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: poolName},
			})
			Expect(err).NotTo(HaveOccurred())

			// Fetch updated pool
			pool := &unstructured.Unstructured{}
			pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName}, pool)).To(Succeed())

			// Check spec.blocks uses main prefix
			blocks, found, err := unstructured.NestedSlice(pool.Object, fieldSpec, fieldBlocks)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(blocks).To(HaveLen(1))

			block := blocks[0].(map[string]interface{})
			Expect(block[fieldCIDR]).To(Equal(currentPrefix))
		})
	})
})

func TestAnnotationConstants(t *testing.T) {
	tests := []struct {
		name     string
		constant string
		expected string
	}{
		{
			name:     "AnnotationName",
			constant: AnnotationName,
			expected: testAnnotationNameKey,
		},
		{
			name:     "AnnotationSubnet",
			constant: AnnotationSubnet,
			expected: "dynamic-prefix.io/subnet",
		},
		{
			name:     "AnnotationLastSync",
			constant: AnnotationLastSync,
			expected: "dynamic-prefix.io/last-sync",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.constant != tt.expected {
				t.Errorf("%s = %q, want %q", tt.name, tt.constant, tt.expected)
			}
		})
	}
}

// TestCiliumPoolWithoutBlocksIsFilled covers the manifest the docs recommend for
// ArgoCD: spec.blocks is left out of Git, so a sync never resets it. The operator
// has to add the field itself.
func TestCiliumPoolWithoutBlocksIsFilled(t *testing.T) {
	ctx := context.Background()
	scheme := newPoolBackendTestScheme(t)

	pool := &unstructured.Unstructured{
		Object: map[string]interface{}{
			keyMetadata: map[string]interface{}{keyName: "no-blocks"},
			fieldSpec:   map[string]interface{}{},
		},
	}
	pool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pool).Build()
	reconciler := &PoolSyncReconciler{Client: fakeClient, Scheme: scheme}
	backend := ciliumLoadBalancerIPPoolBackend{resourceGVK: DefaultCiliumLBIPPoolGVK}

	updated, err := backend.update(ctx, reconciler, pool, []poolConfiguration{{cidr: testPrefix3Len64}}, nil)
	if err != nil || !updated {
		t.Fatalf("backend.update() = %v, %v, want true, nil", updated, err)
	}

	fetched := &unstructured.Unstructured{}
	fetched.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "no-blocks"}, fetched); err != nil {
		t.Fatalf("failed to fetch pool: %v", err)
	}
	blocks, _, err := unstructured.NestedSlice(fetched.Object, fieldSpec, "blocks")
	if err != nil || len(blocks) != 1 || blockKeyOf(blocks[0]) != "cidr="+testPrefix3Len64 {
		t.Fatalf("spec.blocks = %v (err %v), want the one block for %s", blocks, err, testPrefix3Len64)
	}
}

func TestMetalLBIPAddressPoolBackendUpdate(t *testing.T) {
	ctx := context.Background()
	scheme := newPoolBackendTestScheme(t)

	pool := &unstructured.Unstructured{
		Object: map[string]interface{}{
			keyAPIVersion: APIVersion(DefaultMetalLBIPAddressPoolGVK),
			keyKind:       kindMetalLBIPAddressPool,
			keyMetadata: map[string]interface{}{
				keyName: "metallb-pool",
			},
			fieldSpec: map[string]interface{}{
				"addresses": []interface{}{
					"198.51.100.1-198.51.100.10",
					testULAPrefix,
					testPoolPrefix,
				},
				"autoAssign": false,
			},
		},
	}
	pool.SetGroupVersionKind(DefaultMetalLBIPAddressPoolGVK)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pool).Build()
	reconciler := &PoolSyncReconciler{Client: fakeClient, Scheme: scheme}
	backend := metalLBIPAddressPoolBackend{resourceGVK: DefaultMetalLBIPAddressPoolGVK}
	configs := []poolConfiguration{
		{useAddressRange: true, start: "2001:db8:2::1", end: "2001:db8:2::ff"},
		{cidr: testPrefix3Len64},
	}
	managedPrefixes := []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}

	updated, err := backend.update(ctx, reconciler, pool, configs, managedPrefixes)
	if err != nil {
		t.Fatalf("backend.update() unexpected error: %v", err)
	}
	if !updated {
		t.Fatal("backend.update() updated = false, want true")
	}

	fetched := &unstructured.Unstructured{}
	fetched.SetGroupVersionKind(DefaultMetalLBIPAddressPoolGVK)
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "metallb-pool"}, fetched); err != nil {
		t.Fatalf("failed to fetch updated MetalLB pool: %v", err)
	}

	addresses, found, err := unstructured.NestedStringSlice(fetched.Object, fieldSpec, "addresses")
	if err != nil || !found {
		t.Fatalf("failed to read spec.addresses: found=%v err=%v", found, err)
	}
	expected := []string{
		"198.51.100.1-198.51.100.10",
		testULAPrefix,
		"2001:db8:2::1-2001:db8:2::ff",
		testPrefix3Len64,
	}
	if strings.Join(addresses, ",") != strings.Join(expected, ",") {
		t.Fatalf("spec.addresses = %v, want %v", addresses, expected)
	}
	if _, ok := fetched.GetAnnotations()[AnnotationLastSync]; !ok {
		t.Fatal("last-sync annotation was not set")
	}
	autoAssign, found, err := unstructured.NestedBool(fetched.Object, fieldSpec, "autoAssign")
	if err != nil || !found || autoAssign {
		t.Fatalf("spec.autoAssign = %v found=%v err=%v, want false", autoAssign, found, err)
	}

	updated, err = backend.update(ctx, reconciler, fetched, configs, managedPrefixes)
	if err != nil {
		t.Fatalf("second backend.update() unexpected error: %v", err)
	}
	if updated {
		t.Fatal("second backend.update() updated = true, want false")
	}
}

func TestCalicoIPPoolBackendUpdateCIDR(t *testing.T) {
	ctx := context.Background()
	scheme := newPoolBackendTestScheme(t)

	pool := &unstructured.Unstructured{
		Object: map[string]interface{}{
			keyAPIVersion: APIVersion(DefaultCalicoIPPoolGVK),
			keyKind:       "IPPool",
			keyMetadata: map[string]interface{}{
				keyName: testCalicoPoolName,
			},
			fieldSpec: map[string]interface{}{
				fieldCIDR:      testPoolPrefix,
				"blockSize":    int64(122),
				"nodeSelector": "all()",
				"allowedUses":  []interface{}{"LoadBalancer"},
			},
		},
	}
	pool.SetGroupVersionKind(DefaultCalicoIPPoolGVK)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pool).Build()
	reconciler := &PoolSyncReconciler{Client: fakeClient, Scheme: scheme}
	backend := calicoIPPoolBackend{resourceGVK: DefaultCalicoIPPoolGVK}
	configs := []poolConfiguration{{cidr: testPrefix2Len64}}

	updated, err := backend.update(ctx, reconciler, pool, configs, nil)
	if err != nil {
		t.Fatalf("backend.update() unexpected error: %v", err)
	}
	if !updated {
		t.Fatal("backend.update() updated = false, want true")
	}

	fetched := &unstructured.Unstructured{}
	fetched.SetGroupVersionKind(DefaultCalicoIPPoolGVK)
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: testCalicoPoolName}, fetched); err != nil {
		t.Fatalf("failed to fetch updated Calico pool: %v", err)
	}

	cidr, _, err := unstructured.NestedString(fetched.Object, fieldSpec, fieldCIDR)
	if err != nil || cidr != testPrefix2Len64 {
		t.Fatalf("spec.cidr = %q err=%v, want 2001:db8:2::/64", cidr, err)
	}
	blockSize, _, err := unstructured.NestedInt64(fetched.Object, fieldSpec, "blockSize")
	if err != nil || blockSize != 122 {
		t.Fatalf("spec.blockSize = %d err=%v, want 122", blockSize, err)
	}
	if _, ok := fetched.GetAnnotations()[AnnotationLastSync]; !ok {
		t.Fatal("last-sync annotation was not set")
	}
}

func TestCalicoCIDRForConfigRejectsNonExactAddressRange(t *testing.T) {
	_, err := calicoCIDRForConfig(poolConfiguration{
		useAddressRange: true,
		start:           testAddr,
		end:             testAddr3,
	})
	if err == nil {
		t.Fatal("calicoCIDRForConfig() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "CIDR-aligned") {
		t.Fatalf("calicoCIDRForConfig() error = %q, want CIDR-aligned", err.Error())
	}
}

func newPoolBackendTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add client-go scheme: %v", err)
	}
	if err := dynamicprefixiov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add DynamicPrefix scheme: %v", err)
	}
	scheme.AddKnownTypeWithName(DefaultMetalLBIPAddressPoolGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(DefaultCalicoIPPoolGVK, &unstructured.Unstructured{})
	return scheme
}

func TestGVKConstants(t *testing.T) {
	if DefaultCiliumLBIPPoolGVK.Group != ciliumAPIGroup {
		t.Errorf("DefaultCiliumLBIPPoolGVK.Group = %q, want %q", DefaultCiliumLBIPPoolGVK.Group, ciliumAPIGroup)
	}
	if DefaultCiliumLBIPPoolGVK.Version != "v2" {
		t.Errorf("DefaultCiliumLBIPPoolGVK.Version = %q, want %q", DefaultCiliumLBIPPoolGVK.Version, "v2")
	}
	if DefaultCiliumLBIPPoolGVK.Kind != kindCiliumLoadBalancerIPPool {
		t.Errorf("DefaultCiliumLBIPPoolGVK.Kind = %q, want %q", DefaultCiliumLBIPPoolGVK.Kind, kindCiliumLoadBalancerIPPool)
	}

	if DefaultCiliumCIDRGroupGVK.Group != ciliumAPIGroup {
		t.Errorf("DefaultCiliumCIDRGroupGVK.Group = %q, want %q", DefaultCiliumCIDRGroupGVK.Group, ciliumAPIGroup)
	}
	if DefaultCiliumCIDRGroupGVK.Version != "v2" {
		t.Errorf("DefaultCiliumCIDRGroupGVK.Version = %q, want %q", DefaultCiliumCIDRGroupGVK.Version, "v2")
	}
	if DefaultCiliumCIDRGroupGVK.Kind != kindCiliumCIDRGroup {
		t.Errorf("DefaultCiliumCIDRGroupGVK.Kind = %q, want %q", DefaultCiliumCIDRGroupGVK.Kind, kindCiliumCIDRGroup)
	}
}

func TestIsIPv4Block(t *testing.T) {
	tests := []struct {
		name     string
		block    map[string]interface{}
		expected bool
	}{
		{
			name:     "IPv4 CIDR block",
			block:    map[string]interface{}{fieldCIDR: "198.51.100.224/28"},
			expected: true,
		},
		{
			name:     "IPv6 CIDR block",
			block:    map[string]interface{}{fieldCIDR: testPrefixLen48},
			expected: false,
		},
		{
			name:     "IPv4 start/stop block",
			block:    map[string]interface{}{fieldStart: "198.51.100.224", fieldStop: "198.51.100.254"},
			expected: true,
		},
		{
			name:     "IPv6 start/stop block",
			block:    map[string]interface{}{fieldStart: "2001:db8::f000:0:0:0", fieldStop: "2001:db8::ffff:ffff:ffff:ffff"},
			expected: false,
		},
		{
			name:     "empty block",
			block:    map[string]interface{}{},
			expected: false,
		},
		{
			name:     "mixed - IPv4 start with IPv6 stop (edge case)",
			block:    map[string]interface{}{fieldStart: testIPv4Addr},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isIPv4Block(tt.block)
			if result != tt.expected {
				t.Errorf("isIPv4Block(%v) = %v, want %v", tt.block, result, tt.expected)
			}
		})
	}
}

func TestIsManagedBlock(t *testing.T) {
	managedPrefixes := []netip.Prefix{
		netip.MustParsePrefix(testPrefix1Len48),
		netip.MustParsePrefix(testPrefix2Len48),
	}

	tests := []struct {
		name     string
		block    map[string]interface{}
		expected bool
	}{
		{
			name:     "IPv4 CIDR — never managed",
			block:    map[string]interface{}{fieldCIDR: "198.51.100.0/24"},
			expected: false,
		},
		{
			name:     "IPv6 within managed prefix (CIDR)",
			block:    map[string]interface{}{fieldCIDR: "2001:db8:1:0:f000::/80"},
			expected: true,
		},
		{
			name:     "IPv6 outside managed prefix (CIDR)",
			block:    map[string]interface{}{fieldCIDR: testULAPrefix},
			expected: false,
		},
		{
			name:     "IPv6 within managed prefix (start/stop)",
			block:    map[string]interface{}{fieldStart: "2001:db8:1::f000:0:0:0", fieldStop: "2001:db8:1::ffff:ffff:ffff:ffff"},
			expected: true,
		},
		{
			name:     "IPv6 outside managed prefix (start/stop)",
			block:    map[string]interface{}{fieldStart: testULAAddr, fieldStop: "fd00::ff"},
			expected: false,
		},
		{
			name:     "IPv4 start/stop — never managed",
			block:    map[string]interface{}{fieldStart: testIPv4Addr, fieldStop: "10.0.0.254"},
			expected: false,
		},
		{
			name:     "historical prefix — also managed",
			block:    map[string]interface{}{fieldCIDR: testPrefix2Len64},
			expected: true,
		},
		{
			name:     "empty block",
			block:    map[string]interface{}{},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isManagedBlock(tt.block, managedPrefixes)
			if result != tt.expected {
				t.Errorf("isManagedBlock(%v) = %v, want %v", tt.block, result, tt.expected)
			}
		})
	}
}

func TestCollectManagedPrefixes(t *testing.T) {
	dp := &dynamicprefixiov1alpha1.DynamicPrefix{
		Status: dynamicprefixiov1alpha1.DynamicPrefixStatus{
			CurrentPrefix: testPrefix1Len48,
			History: []dynamicprefixiov1alpha1.PrefixHistoryEntry{
				{Prefix: testPrefix2Len48},
				{Prefix: testPrefix3Len48},
			},
		},
	}

	prefixes := collectManagedPrefixes(dp)

	if len(prefixes) != 3 {
		t.Fatalf("collectManagedPrefixes returned %d prefixes, want 3", len(prefixes))
	}
	expected := []string{testPrefix1Len48, testPrefix2Len48, testPrefix3Len48}
	for i, p := range prefixes {
		if p.String() != expected[i] {
			t.Errorf("prefix[%d] = %q, want %q", i, p.String(), expected[i])
		}
	}
}

// =============================================================================
// Battle tests: invalid, malformed, and edge-case input for pool helpers
// =============================================================================

func TestIsManagedBlock_MalformedInput(t *testing.T) {
	managedPrefixes := []netip.Prefix{
		netip.MustParsePrefix("2001:db8::/32"),
	}

	tests := []struct {
		name     string
		block    map[string]interface{}
		expected bool
	}{
		{
			name:     "garbage CIDR string",
			block:    map[string]interface{}{fieldCIDR: "not-a-cidr"},
			expected: false,
		},
		{
			name:     "bare address in CIDR field (no /nn)",
			block:    map[string]interface{}{fieldCIDR: testAddr},
			expected: false, // ParsePrefix fails
		},
		{
			name:     "garbage start address",
			block:    map[string]interface{}{fieldStart: testGarbage, fieldStop: testAddrFF},
			expected: false,
		},
		{
			name:     "numeric value in CIDR field (wrong type)",
			block:    map[string]interface{}{fieldCIDR: 12345},
			expected: false,
		},
		{
			name:     "nil value in CIDR field",
			block:    map[string]interface{}{fieldCIDR: nil},
			expected: false,
		},
		{
			name:     "empty CIDR string",
			block:    map[string]interface{}{fieldCIDR: ""},
			expected: false,
		},
		{
			name:     "empty start string",
			block:    map[string]interface{}{fieldStart: "", fieldStop: testAddrFF},
			expected: false,
		},
		{
			name:     "only stop field (no start or cidr)",
			block:    map[string]interface{}{fieldStop: testAddrFF},
			expected: false,
		},
		{
			name:     "IPv4 CIDR string in managed IPv6 context",
			block:    map[string]interface{}{fieldCIDR: "10.0.0.0/8"},
			expected: false,
		},
		{
			name:     "nil managed prefixes — nothing is managed",
			block:    map[string]interface{}{fieldCIDR: testPrefixLen48},
			expected: false, // tested with nil below
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefixes := managedPrefixes
			if tt.name == "nil managed prefixes — nothing is managed" {
				prefixes = nil
			}
			result := isManagedBlock(tt.block, prefixes)
			if result != tt.expected {
				t.Errorf("isManagedBlock(%v) = %v, want %v", tt.block, result, tt.expected)
			}
		})
	}
}

func TestIsIPv4Block_MalformedInput(t *testing.T) {
	tests := []struct {
		name     string
		block    map[string]interface{}
		expected bool
	}{
		{
			name:     "garbage CIDR",
			block:    map[string]interface{}{fieldCIDR: "not-a-cidr"},
			expected: false,
		},
		{
			name:     "numeric CIDR (wrong type)",
			block:    map[string]interface{}{fieldCIDR: 42},
			expected: false,
		},
		{
			name:     "nil block values",
			block:    map[string]interface{}{fieldCIDR: nil, fieldStart: nil, fieldStop: nil},
			expected: false,
		},
		{
			name:     "empty strings everywhere",
			block:    map[string]interface{}{fieldCIDR: "", fieldStart: "", fieldStop: ""},
			expected: false,
		},
		{
			name:     "IPv4 with port in start field",
			block:    map[string]interface{}{fieldStart: "192.168.1.1:80"},
			expected: false, // ParseAddr fails
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isIPv4Block(tt.block)
			if result != tt.expected {
				t.Errorf("isIPv4Block(%v) = %v, want %v", tt.block, result, tt.expected)
			}
		})
	}
}

func TestIsPrefixSubsetOfManaged_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		managed  []netip.Prefix
		expected bool
	}{
		{
			name:     "nil managed list",
			prefix:   testPrefixLen48,
			managed:  nil,
			expected: false,
		},
		{
			name:     "empty managed list",
			prefix:   testPrefixLen48,
			managed:  []netip.Prefix{},
			expected: false,
		},
		{
			name:     "exact same prefix",
			prefix:   testPrefixLen48,
			managed:  []netip.Prefix{netip.MustParsePrefix(testPrefixLen48)},
			expected: true,
		},
		{
			name:     "child prefix inside managed parent",
			prefix:   testPoolPrefix,
			managed:  []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")},
			expected: true,
		},
		{
			// A user pinning the whole delegation while the operator manages a
			// subnet of it is ordinary. Claiming the supernet would delete that
			// pin on the no-record fallback path -- once per object, silently,
			// on the first reconcile after an upgrade.
			name:     "parent prefix containing a managed child is NOT ours",
			prefix:   "2001:db8::/32",
			managed:  []netip.Prefix{netip.MustParsePrefix(testPrefix1Len48)},
			expected: false,
		},
		{
			name:     "sibling prefix sharing a parent is not ours",
			prefix:   testPrefix2Len48,
			managed:  []netip.Prefix{netip.MustParsePrefix(testPrefix1Len48)},
			expected: false,
		},
		{
			name:     "completely disjoint",
			prefix:   testULAPrefix,
			managed:  []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := netip.MustParsePrefix(tt.prefix)
			result := isPrefixSubsetOfManaged(p, tt.managed)
			if result != tt.expected {
				t.Errorf("isPrefixSubsetOfManaged(%s) = %v, want %v", tt.prefix, result, tt.expected)
			}
		})
	}
}

// A reconcile.Request carries only name and namespace, so getPool has to work
// out which backend it belongs to. Probing every backend in order and taking
// the first hit is wrong: the API server ignores the namespace when reading a
// cluster-scoped resource, so a request for the namespaced MetalLB
// IPAddressPool matches a same-named cluster-scoped Cilium pool instead, and
// the MetalLB pool is then never synced, silently, since the wrong Get
// succeeded. The repo's own config/samples ship exactly this name collision.
//
// The fake client keys everything by the namespace it is handed, so it does not
// reproduce that on its own. The interceptor below supplies the missing API
// server behaviour: for a cluster-scoped kind the namespace is dropped before
// the lookup. It also records which kinds were probed, which is what pins the
// fix -- a mismatched backend must not be consulted at all.
func TestGetPoolDiscriminatesBackendsByScope(t *testing.T) {
	ctx := context.Background()
	scheme := newPoolBackendTestScheme(t)
	scheme.AddKnownTypeWithName(DefaultCiliumLBIPPoolGVK, &unstructured.Unstructured{})

	const sharedName = "ipv6-loadbalancers"

	ciliumPool := &unstructured.Unstructured{}
	ciliumPool.SetGroupVersionKind(DefaultCiliumLBIPPoolGVK)
	ciliumPool.SetName(sharedName) // cluster-scoped: no namespace

	metalLBPool := &unstructured.Unstructured{}
	metalLBPool.SetGroupVersionKind(DefaultMetalLBIPAddressPoolGVK)
	metalLBPool.SetName(sharedName)
	metalLBPool.SetNamespace("metallb-system")

	for _, tt := range []struct {
		name        string
		key         types.NamespacedName
		wantBackend string
		wantProbed  []string
	}{
		{
			name:        "namespaced request resolves to the namespaced backend",
			key:         types.NamespacedName{Namespace: "metallb-system", Name: sharedName},
			wantBackend: "metallb-ip-address-pool",
			wantProbed:  []string{kindMetalLBIPAddressPool},
		},
		{
			name:        "cluster-scoped request resolves to the cluster-scoped backend",
			key:         types.NamespacedName{Name: sharedName},
			wantBackend: testBackendCiliumLBIPPool,
			wantProbed:  []string{kindCiliumLoadBalancerIPPool},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var probed []string
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(ciliumPool, metalLBPool).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
						obj client.Object, opts ...client.GetOption) error {
						kind := obj.GetObjectKind().GroupVersionKind().Kind
						probed = append(probed, kind)
						// Cilium's pool is cluster-scoped: the API server
						// discards the namespace, so a namespaced key still
						// finds it.
						if kind == DefaultCiliumLBIPPoolGVK.Kind {
							key.Namespace = ""
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()

			reconciler := &PoolSyncReconciler{
				Client: fakeClient,
				Scheme: scheme,
				// Cilium first, so an unscoped probe hits it before MetalLB.
				BackendGVKs: []schema.GroupVersionKind{
					DefaultCiliumLBIPPoolGVK,
					DefaultMetalLBIPAddressPoolGVK,
				},
			}

			matches, err := reconciler.getPools(ctx, tt.key)
			if err != nil {
				t.Fatalf("getPools() unexpected error: %v", err)
			}
			if len(matches) != 1 {
				t.Fatalf("getPools() returned %d matches, want 1", len(matches))
			}
			pool, backend := matches[0].pool, matches[0].backend
			if backend.name() != tt.wantBackend {
				t.Fatalf("getPools() backend = %q, want %q", backend.name(), tt.wantBackend)
			}
			if pool.GetNamespace() != tt.key.Namespace {
				t.Fatalf("getPools() returned an object in namespace %q, want %q",
					pool.GetNamespace(), tt.key.Namespace)
			}
			if strings.Join(probed, ",") != strings.Join(tt.wantProbed, ",") {
				t.Fatalf("getPools() probed kinds %v, want %v", probed, tt.wantProbed)
			}
		})
	}
}

// createSubnetDynamicPrefix creates a DynamicPrefix with one /64 subnet at
// offset 0 and records that subnet's CIDR in its status, as the DynamicPrefix
// controller would once a 2001:db8::/48 prefix was received.
func createSubnetDynamicPrefix(ctx context.Context, dpName, subnetName, subnetCIDR string) {
	GinkgoHelper()
	dp := &dynamicprefixiov1alpha1.DynamicPrefix{
		ObjectMeta: metav1.ObjectMeta{
			Name: dpName,
		},
		Spec: dynamicprefixiov1alpha1.DynamicPrefixSpec{
			Acquisition: dynamicprefixiov1alpha1.AcquisitionSpec{
				RouterAdvertisement: &dynamicprefixiov1alpha1.RouterAdvertisementSpec{
					Interface: testInterface,
					Enabled:   ptr.To(true),
				},
			},
			Subnets: []dynamicprefixiov1alpha1.SubnetSpec{
				{
					Name:         subnetName,
					Offset:       0, // First /64 subnet
					PrefixLength: 64,
				},
			},
		},
	}
	Expect(k8sClient.Create(ctx, dp)).To(Succeed())

	dp.Status = dynamicprefixiov1alpha1.DynamicPrefixStatus{
		CurrentPrefix: testPrefixLen48,
		Subnets: []dynamicprefixiov1alpha1.SubnetStatus{
			{
				Name: subnetName,
				CIDR: subnetCIDR,
			},
		},
	}
	Expect(k8sClient.Status().Update(ctx, dp)).To(Succeed())
}
