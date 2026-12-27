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

	dynamicprefixiov1alpha1 "github.com/jr42/dynamic-prefix-operator/api/v1alpha1"
	"github.com/jr42/dynamic-prefix-operator/internal/prefix"
)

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
		{Name: "too-far", Offset: 5, PrefixLength: 64},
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

	mock.SimulatePrefix(netip.MustParsePrefix("2001:db8:2::/64"), time.Hour)
	reconcileDynamicPrefix(t, r, dp.Name)
	if err := r.Get(ctx, key, &live); err != nil {
		t.Fatalf("reading the DynamicPrefix: %v", err)
	}

	if len(live.Status.Subnets) != 1 || live.Status.Subnets[0].Name != "fits" ||
		live.Status.Subnets[0].CIDR != "2001:db8:2::/64" {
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
		ctx, &live, false, "", true, "too-far"); err == nil {
		t.Errorf("pool configurations = %+v, want an error", configs)
	}
}
