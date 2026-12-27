/*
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
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	dynamicprefixiov1alpha1 "github.com/pkizzle/dynamic-prefix-operator/api/v1alpha1"
)

const (
	testPrefixListNamespace = "network"
	testPrefixListName      = "lan-prefixes"
	testPrefixListKey       = "lan-ipv6.lst"
	testPrefixListComment   = "# keep\n"
)

func prefixListConfigMap(key string, data map[string]string) *unstructured.Unstructured {
	values := make(map[string]interface{}, len(data))
	for k, v := range data {
		values[k] = v
	}
	annotations := map[string]interface{}{AnnotationName: testDynamicPrefixName}
	if key != "" {
		annotations[AnnotationPrefixListKey] = key
	}
	cm := &unstructured.Unstructured{Object: map[string]interface{}{
		keyAPIVersion: "v1",
		keyKind:       "ConfigMap",
		keyMetadata: map[string]interface{}{
			keyName:        testPrefixListName,
			keyAnnotations: annotations,
		},
		"data": values,
	}}
	cm.SetGroupVersionKind(KubevipConfigMapGVK)
	cm.SetNamespace(testPrefixListNamespace)
	return cm
}

var testPrefixListBackend = prefixListConfigMapBackend{namespaces: []string{testPrefixListNamespace}}

// syncPrefixList runs one update and reads the ConfigMap back.
func syncPrefixList(
	t *testing.T, cm *unstructured.Unstructured, configs []poolConfiguration,
) (*unstructured.Unstructured, bool, error) {
	t.Helper()
	scheme := newPoolBackendTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	r := &PoolSyncReconciler{Client: fakeClient, Scheme: scheme}

	changed, err := testPrefixListBackend.update(context.Background(), r, cm, configs, nil)
	if err != nil {
		return nil, false, err
	}
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(KubevipConfigMapGVK)
	key := types.NamespacedName{Namespace: testPrefixListNamespace, Name: testPrefixListName}
	if err := fakeClient.Get(context.Background(), key, got); err != nil {
		t.Fatalf("reading the ConfigMap back: %v", err)
	}
	return got, changed, nil
}

func TestPrefixListWritesOneCanonicalCIDRPerLine(t *testing.T) {
	cm := prefixListConfigMap(testPrefixListKey, map[string]string{testPrefixListKey: ""})
	got, _, err := syncPrefixList(t, cm, []poolConfiguration{
		{cidr: "2001:DB8:1::5/64"},
		{cidr: testPrefix2Len64},
		{cidr: testPoolPrefix},
	})
	if err != nil {
		t.Fatalf("update() = %v", err)
	}
	if value := dataValue(t, got, testPrefixListKey); value != "2001:db8:1::/64\n2001:db8:2::/64\n" {
		t.Errorf("value = %q, want masked, deduplicated CIDRs, one per line", value)
	}
}

func TestPrefixListPreservesLinesItDoesNotOwn(t *testing.T) {
	user := "# LAN\n192.0.2.0/24\n2001:db8:ffff::/48\n"
	cm := prefixListConfigMap(testPrefixListKey, map[string]string{testPrefixListKey: user, "other.lst": "10.0.0.0/8\n"})

	got, _, err := syncPrefixList(t, cm, []poolConfiguration{{cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("update() = %v", err)
	}
	if value := dataValue(t, got, testPrefixListKey); value != user+testPoolPrefix+"\n" {
		t.Errorf("value = %q, want the user's lines kept in order and the prefix appended", value)
	}
	if value := dataValue(t, got, "other.lst"); value != "10.0.0.0/8\n" {
		t.Errorf("other.lst = %q, want it untouched", value)
	}
}

// Without a record nothing is the operator's, even a line inside the prefix.
func TestPrefixListDoesNotClaimAUsersLineWithoutARecord(t *testing.T) {
	cm := prefixListConfigMap(testPrefixListKey, map[string]string{testPrefixListKey: "2001:db8:1::1/128\n"})
	got, _, err := syncPrefixList(t, cm, []poolConfiguration{{cidr: testPrefix2Len64}})
	if err != nil {
		t.Fatalf("update() = %v", err)
	}
	if value := dataValue(t, got, testPrefixListKey); value != "2001:db8:1::1/128\n"+testPrefix2Len64+"\n" {
		t.Errorf("value = %q, want the user's line kept", value)
	}
}

// A reader that reloads on every content change must not see a write when
// nothing changed.
func TestPrefixListDoesNotWriteWhenNothingChanged(t *testing.T) {
	configs := []poolConfiguration{{cidr: testPoolPrefix}, {cidr: testPrefix2Len64}}
	got, _, err := syncPrefixList(t, prefixListConfigMap(testPrefixListKey, nil), configs)
	if err != nil {
		t.Fatalf("first update() = %v", err)
	}
	version := got.GetResourceVersion()

	again, changed, err := syncPrefixList(t, got, configs)
	if err != nil {
		t.Fatalf("second update() = %v", err)
	}
	if changed || again.GetResourceVersion() != version {
		t.Error("a resync with the same prefixes wrote the ConfigMap")
	}
}

func TestPrefixListDoesNotLeakEntriesAcrossRotations(t *testing.T) {
	cm := prefixListConfigMap(testPrefixListKey, map[string]string{testPrefixListKey: testPrefixListComment})
	got, _, err := syncPrefixList(t, cm, []poolConfiguration{{cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("first rotation: %v", err)
	}
	got, _, err = syncPrefixList(t, got, []poolConfiguration{{cidr: testPrefix2Len64}, {cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("second rotation: %v", err)
	}
	got, _, err = syncPrefixList(t, got, []poolConfiguration{{cidr: testPrefix3Len64}, {cidr: testPrefix2Len64}})
	if err != nil {
		t.Fatalf("third rotation: %v", err)
	}
	if value := dataValue(t, got, testPrefixListKey); value != "# keep\n2001:db8:3::/64\n2001:db8:2::/64\n" {
		t.Errorf("value = %q, want the comment, the current prefix and the one still draining", value)
	}
}

func TestPrefixListRejectsWhatIsNotACIDR(t *testing.T) {
	cm := prefixListConfigMap(testPrefixListKey, map[string]string{testPrefixListKey: testPrefixListComment})
	configs := []poolConfiguration{{cidr: testPoolPrefix}, {cidr: "2001:db8::/129"}}
	if _, _, err := syncPrefixList(t, cm, configs); err == nil {
		t.Fatal("update() accepted an entry that is not a CIDR")
	}
}

func TestPrefixListRequiresAValidKey(t *testing.T) {
	for _, key := range []string{"", "a/b"} {
		cm := prefixListConfigMap(key, nil)
		if _, _, err := syncPrefixList(t, cm, []poolConfiguration{{cidr: testPoolPrefix}}); err == nil {
			t.Errorf("update() accepted the key %q", key)
		}
	}
}

func TestPrefixListMovesItsEntriesWhenTheKeyChanges(t *testing.T) {
	cm := prefixListConfigMap(testPrefixListKey, map[string]string{testPrefixListKey: testPrefixListComment})
	got, _, err := syncPrefixList(t, cm, []poolConfiguration{{cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	annotations := got.GetAnnotations()
	annotations[AnnotationPrefixListKey] = "moved.lst"
	got.SetAnnotations(annotations)

	moved, _, err := syncPrefixList(t, got, []poolConfiguration{{cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("update after re-pointing: %v", err)
	}
	if value := dataValue(t, moved, testPrefixListKey); value != testPrefixListComment {
		t.Errorf("old key = %q, want only the user's line left", value)
	}
	if value := dataValue(t, moved, "moved.lst"); value != testPoolPrefix+"\n" {
		t.Errorf("new key = %q, want the prefix", value)
	}
}

// Release keeps the key, even emptied: a reader loading it as a file fails on
// a missing file.
func TestPrefixListReleaseKeepsTheKeyAndTheUsersLines(t *testing.T) {
	got, _, err := syncPrefixList(t, prefixListConfigMap(testPrefixListKey, map[string]string{
		testPrefixListKey: testPrefixListComment, "only-ours.lst": "",
	}), []poolConfiguration{{cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}

	changed, err := testPrefixListBackend.release(context.Background(), nil, got)
	if err != nil || !changed {
		t.Fatalf("release() = %v, %v; want a change", changed, err)
	}
	if value := dataValue(t, got, testPrefixListKey); value != testPrefixListComment {
		t.Errorf("value = %q, want the user's line kept and the operator's removed", value)
	}
	if _, ok := got.GetAnnotations()[AnnotationManagedPrefixListEntries]; ok {
		t.Error("the ownership record survived the release")
	}

	emptied, _, err := syncPrefixList(t, prefixListConfigMap(testPrefixListKey, nil),
		[]poolConfiguration{{cidr: testPoolPrefix}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := testPrefixListBackend.release(context.Background(), nil, emptied); err != nil {
		t.Fatalf("release() = %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(emptied.Object, "data")
	if value, ok := data[testPrefixListKey]; !ok || value != "" {
		t.Errorf("key = %q (present %v), want it kept and empty", value, ok)
	}
}

// Both ConfigMap backends share a GVK; each claims only its own objects, and
// a DynamicPrefix change reaches the prefix list ConfigMaps through a
// namespaced list.
func TestConfigMapBackendsClaimTheirOwnObjects(t *testing.T) {
	scheme := newPoolBackendTestScheme(t)
	prefixList := prefixListConfigMap(testPrefixListKey, nil)
	kubevip := kubevipConfigMap(t, testKubevipKey, nil)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(prefixList, kubevip).Build()
	r := &PoolSyncReconciler{
		Client:               fakeClient,
		Scheme:               scheme,
		BackendGVKs:          []schema.GroupVersionKind{KubevipConfigMapGVK},
		PrefixListNamespaces: []string{testPrefixListNamespace},
	}

	for _, tc := range []struct {
		name types.NamespacedName
		want string
	}{
		{types.NamespacedName{Namespace: testPrefixListNamespace, Name: testPrefixListName}, "prefix-list-configmap"},
		{types.NamespacedName{Namespace: kubevip.GetNamespace(), Name: kubevip.GetName()}, "kubevip-configmap"},
	} {
		matches, err := r.getPools(context.Background(), tc.name)
		if err != nil {
			t.Fatalf("getPools(%s) = %v", tc.name, err)
		}
		if len(matches) != 1 || matches[0].backend.name() != tc.want {
			t.Errorf("getPools(%s) matched %d backends, want only %s", tc.name, len(matches), tc.want)
		}
	}

	dp := &dynamicprefixiov1alpha1.DynamicPrefix{}
	dp.Name = testDynamicPrefixName
	found := false
	for _, req := range r.findReferencingPools(context.Background(), dp) {
		if req.Namespace == testPrefixListNamespace && req.Name == testPrefixListName {
			found = true
		}
	}
	if !found {
		t.Error("a DynamicPrefix change did not enqueue the prefix list ConfigMap")
	}
}
