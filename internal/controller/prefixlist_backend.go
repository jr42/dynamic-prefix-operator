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
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// The prefix list backend writes the prefixes into one key of a ConfigMap as a
// plain list, one CIDR per line, for software that reads an allow list from a
// mounted file (an HAProxy pattern file, for example). Like the kube-vip
// backend it is a core type, so it is enabled by naming the namespaces it may
// write in rather than discovered, and its RBAC is a namespaced Role per
// namespace.
//
// Both backends manage ConfigMaps, so each claims only its own: this one every
// ConfigMap in its namespaces, the kube-vip backend everything else. Startup
// refuses a kube-vip ConfigMap inside a prefix list namespace, so the split is
// unambiguous.

// prefixListConfigMapBackend manages the annotated ConfigMaps in namespaces.
type prefixListConfigMapBackend struct {
	namespaces []string
}

func (b prefixListConfigMapBackend) name() string { return "prefix-list-configmap" }

func (b prefixListConfigMapBackend) gvk() schema.GroupVersionKind { return KubevipConfigMapGVK }

func (b prefixListConfigMapBackend) namespaced() bool { return true }

func (b prefixListConfigMapBackend) handles(pool *unstructured.Unstructured) bool {
	return slices.Contains(b.namespaces, pool.GetNamespace())
}

func (b prefixListConfigMapBackend) listNamespaces() []string { return b.namespaces }

// prefixListKeyFor reads the annotation naming the data key to manage. It is
// required: the key becomes a file name for whatever mounts the ConfigMap.
func prefixListKeyFor(pool *unstructured.Unstructured) (string, error) {
	key := strings.TrimSpace(pool.GetAnnotations()[AnnotationPrefixListKey])
	if key == "" {
		return "", fmt.Errorf("ConfigMap %s/%s is bound to a DynamicPrefix but has no %s annotation "+
			"naming the data key to manage", pool.GetNamespace(), pool.GetName(), AnnotationPrefixListKey)
	}
	if errs := validation.IsConfigMapKey(key); len(errs) > 0 {
		return "", fmt.Errorf("%s=%q is not a ConfigMap key: %s", AnnotationPrefixListKey, key, strings.Join(errs, "; "))
	}
	return key, nil
}

// prefixListEntriesFor renders the configurations as canonical CIDRs. An
// address range contributes its containing CIDR, as for CiliumCIDRGroups.
// Anything that does not parse fails the sync, so the list never holds a line
// its reader would reject.
func prefixListEntriesFor(configs []poolConfiguration) ([]string, error) {
	entries := make([]string, 0, len(configs))
	for _, config := range configs {
		p, err := netip.ParsePrefix(config.cidr)
		if err != nil {
			return nil, fmt.Errorf("cannot write %q to a prefix list: %w", config.cidr, err)
		}
		entries = append(entries, p.Masked().String())
	}
	return dedupePreservingOrder(entries), nil
}

// splitPrefixListLines returns the non-blank lines of a value, untrimmed so
// preserved lines are written back as they were.
func splitPrefixListLines(value string) []string {
	var lines []string
	for line := range strings.SplitSeq(value, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// joinPrefixListLines writes one entry per line, newline-terminated.
func joinPrefixListLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// stripOwnedLines removes the recorded entries from one key's value, reporting
// whether anything went. Comments and other lines are kept as they are.
func stripOwnedLines(value string, record ownershipRecord) (kept string, dropped bool) {
	lines := splitPrefixListLines(value)
	remaining := make([]string, 0, len(lines))
	for _, line := range lines {
		if record.owns(prefixListLineKey(line)) {
			dropped = true
			continue
		}
		remaining = append(remaining, line)
	}
	return joinPrefixListLines(remaining), dropped
}

// prefixListLineKey keys a line for the ownership record: the masked CIDR, or
// "" for anything that is not one, which is never owned.
func prefixListLineKey(line string) string {
	p, err := netip.ParsePrefix(strings.TrimSpace(line))
	if err != nil {
		return ""
	}
	return p.Masked().String()
}

func (b prefixListConfigMapBackend) update(
	ctx context.Context,
	r *PoolSyncReconciler,
	pool *unstructured.Unstructured,
	configs []poolConfiguration,
	_ []netip.Prefix,
) (bool, error) {
	logger := log.FromContext(ctx)

	key, err := prefixListKeyFor(pool)
	if err != nil {
		return false, err
	}
	desired, err := prefixListEntriesFor(configs)
	if err != nil {
		return false, err
	}

	data, _, err := unstructured.NestedStringMap(pool.Object, "data")
	if err != nil {
		return false, fmt.Errorf("failed to read the ConfigMap data: %w", err)
	}
	if data == nil {
		data = map[string]string{}
	}

	// Ownership comes from the record alone. There are no entries from before
	// records existed, and a list is often an allow list, where claiming a
	// user's line by its address would be the costlier mistake.
	record := parseOwnershipRecord(recordFor(pool, AnnotationManagedPrefixListEntries))

	preserved := make([]string, 0)
	pinned := make([]string, 0)
	for _, line := range splitPrefixListLines(data[key]) {
		lineKey := prefixListLineKey(line)
		if lineKey != "" && record.owns(lineKey) {
			continue
		}
		preserved = append(preserved, line)
		if lineKey != "" {
			pinned = append(pinned, lineKey)
		}
	}
	if len(preserved) > 0 {
		logger.V(1).Info("Preserving unmanaged prefix list lines",
			"configMap", pool.GetName(), "key", key, "count", len(preserved))
	}

	managed := excludePinned(desired, pinned)

	changed := false

	// A re-pointed key annotation leaves the old key's entries behind otherwise.
	for other := range data {
		if other == key {
			continue
		}
		if kept, dropped := stripOwnedLines(data[other], record); dropped {
			data[other] = kept
			changed = true
		}
	}

	// The key is always present, empty or not: a reader that loads it as a file
	// fails on a missing file, not on an empty one.
	value := joinPrefixListLines(append(preserved, managed...))
	if current, ok := data[key]; !ok || current != value {
		data[key] = value
		changed = true
	}

	// Same content and same record: no write, so a resync never makes the
	// reader reload.
	recordValue := formatOwnershipRecord(managed)
	existingRecord, recordExists := recordFor(pool, AnnotationManagedPrefixListEntries)
	if !changed && recordExists && existingRecord == recordValue {
		return false, nil
	}

	if err := unstructured.SetNestedStringMap(pool.Object, data, "data"); err != nil {
		return false, fmt.Errorf("failed to set the ConfigMap data: %w", err)
	}
	setPoolAnnotation(pool, AnnotationManagedPrefixListEntries, recordValue)
	r.setLastSyncAnnotation(pool)

	return true, r.Update(ctx, pool)
}

func (b prefixListConfigMapBackend) release(
	_ context.Context,
	_ *PoolSyncReconciler,
	pool *unstructured.Unstructured,
) (bool, error) {
	recordValue, ok := recordFor(pool, AnnotationManagedPrefixListEntries)
	if !ok {
		return false, nil
	}
	record := parseOwnershipRecord(recordValue, true)

	data, _, err := unstructured.NestedStringMap(pool.Object, "data")
	if err != nil {
		return false, fmt.Errorf("failed to read the ConfigMap data: %w", err)
	}

	// Every key, since the key annotation may have gone with the binding. Keys
	// stay even when emptied, for the same reason update keeps them.
	for key := range data {
		if kept, dropped := stripOwnedLines(data[key], record); dropped {
			data[key] = kept
		}
	}
	if data != nil {
		if err := unstructured.SetNestedStringMap(pool.Object, data, "data"); err != nil {
			return false, fmt.Errorf("failed to set the ConfigMap data: %w", err)
		}
	}

	annotations := pool.GetAnnotations()
	delete(annotations, AnnotationManagedPrefixListEntries)
	pool.SetAnnotations(annotations)
	return true, nil
}
