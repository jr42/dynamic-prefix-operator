/*
Copyright 2026 jr42.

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
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dynamicprefixiov1alpha1 "github.com/jr42/dynamic-prefix-operator/api/v1alpha1"
	"github.com/jr42/dynamic-prefix-operator/internal/prefix"
)

// tooFar names a subnet whose offset lies outside a /64.
const tooFar = "too-far"

// status.subnets and status.addressRanges are what the pool controller writes
// into pools. When the delegation shrinks (here /56 to /64), an entry that no
// longer fits must leave status instead of keeping the value it had in the old
// prefix: the pool would go on handing out addresses nobody delegated. Entries
// that still fit are unaffected by a neighbour that does not.
func TestDerivedStatusDropsEntriesThatDoNotFitTheCurrentPrefix(t *testing.T) {
	ctx := context.Background()
	mock := prefix.NewMockReceiver(prefix.SourceDHCPv6PD)
	mock.SimulatePrefix(netip.MustParsePrefix("2001:db8:1::/56"), time.Hour)
	r, _, dp := newHealthTestReconciler(t, mock)
	key := types.NamespacedName{Name: dp.Name}

	var live dynamicprefixiov1alpha1.DynamicPrefix
	if err := r.Get(ctx, key, &live); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}
	live.Spec.Subnets = []dynamicprefixiov1alpha1.SubnetSpec{
		{Name: tooFar, Offset: 5, PrefixLength: 64},
		{Name: "fits", Offset: 0, PrefixLength: 64},
	}
	live.Spec.AddressRanges = []dynamicprefixiov1alpha1.AddressRangeSpec{
		{Name: "lb", Start: "::f000", End: "::fff0"},
	}
	if err := r.Update(ctx, &live); err != nil {
		t.Fatalf("setting the spec: %v", err)
	}

	reconcileDynamicPrefix(t, r, dp.Name)
	if err := r.Get(ctx, key, &live); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}
	if len(live.Status.Subnets) != 2 {
		t.Fatalf("subnets in the /56 = %+v, want both", live.Status.Subnets)
	}

	mock.SimulatePrefix(netip.MustParsePrefix(testPrefix2Len64), time.Hour)
	reconcileDynamicPrefix(t, r, dp.Name)
	if err := r.Get(ctx, key, &live); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}

	if len(live.Status.Subnets) != 1 || live.Status.Subnets[0].Name != "fits" ||
		live.Status.Subnets[0].CIDR != testPrefix2Len64 {
		t.Errorf("subnets in the /64 = %+v, want only the one that fits", live.Status.Subnets)
	}
	if len(live.Status.AddressRanges) != 1 || live.Status.AddressRanges[0].Start != "2001:db8:2::f000" {
		t.Errorf("address ranges = %+v, want the range in the new prefix", live.Status.AddressRanges)
	}
	degraded := meta.FindStatusCondition(live.Status.Conditions, dynamicprefixiov1alpha1.ConditionTypeDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionTrue || degraded.Reason != "SubnetCalculationFailed" {
		t.Errorf("Degraded = %+v, want True because a subnet does not fit", degraded)
	}

	// The pool controller has to fail visibly rather than build a configuration
	// from anything but the current prefix.
	if configs, err := (&PoolSyncReconciler{}).buildPoolConfigurations(
		ctx, &live, false, "", true, tooFar); err == nil {
		t.Errorf("pool configurations = %+v, want an error", configs)
	}
}

// v0.0.2 wrote status with plain updates, under another field manager.
// Server-Side Apply leaves a field alone when another manager still owns it, so
// omitting it from the apply is not enough to clear what that version left.
func TestDerivedStatusFromAnotherFieldManagerIsCleared(t *testing.T) {
	ctx := context.Background()
	mock := prefix.NewMockReceiver(prefix.SourceDHCPv6PD)
	mock.SimulatePrefix(netip.MustParsePrefix(testPrefix2Len64), time.Hour)
	r, _, dp := newHealthTestReconciler(t, mock)
	key := types.NamespacedName{Name: dp.Name}

	var live dynamicprefixiov1alpha1.DynamicPrefix
	if err := r.Get(ctx, key, &live); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}
	live.Spec.Subnets = []dynamicprefixiov1alpha1.SubnetSpec{{Name: tooFar, Offset: 5, PrefixLength: 64}}
	if err := r.Update(ctx, &live); err != nil {
		t.Fatalf("setting the spec: %v", err)
	}
	expired := metav1.NewTime(time.Now().Add(-time.Hour))
	live.Status.CurrentPrefix = testPrefix2Len64
	live.Status.Subnets = []dynamicprefixiov1alpha1.SubnetStatus{{Name: tooFar, CIDR: "2001:db8:2:5::/64"}}
	live.Status.AddressRanges = []dynamicprefixiov1alpha1.AddressRangeStatus{
		{Name: "gone", Start: "2001:db8:2::1", End: "2001:db8:2::2"},
	}
	live.Status.History = []dynamicprefixiov1alpha1.PrefixHistoryEntry{{
		Prefix: "2001:db8:1::/64", AcquiredAt: expired, ExpiresAt: &expired,
		State: dynamicprefixiov1alpha1.PrefixStateDraining,
	}}
	if err := r.Status().Update(ctx, &live, client.FieldOwner("manager")); err != nil {
		t.Fatalf("writing the legacy status: %v", err)
	}

	reconcileDynamicPrefix(t, r, dp.Name)

	var got dynamicprefixiov1alpha1.DynamicPrefix
	if err := r.Get(ctx, key, &got); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}
	if len(got.Status.Subnets) != 0 {
		t.Errorf("subnets = %+v, want none", got.Status.Subnets)
	}
	if len(got.Status.AddressRanges) != 0 {
		t.Errorf("address ranges = %+v, want none", got.Status.AddressRanges)
	}
	if len(got.Status.History) != 0 {
		t.Errorf("history = %+v, want the expired entry gone", got.Status.History)
	}
	if got.Status.CurrentPrefix != testPrefix2Len64 {
		t.Errorf("currentPrefix = %q, want it kept", got.Status.CurrentPrefix)
	}

	// Once cleared, a further reconcile has nothing left to write.
	before := got.ResourceVersion
	reconcileDynamicPrefix(t, r, dp.Name)
	if err := r.Get(ctx, key, &got); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}
	if got.ResourceVersion != before {
		t.Errorf("resourceVersion moved from %s to %s without a change", before, got.ResourceVersion)
	}
}
