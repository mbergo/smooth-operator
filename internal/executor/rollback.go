/*
Copyright 2025.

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

package executor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// rollback undoes the applied resources, last one first. Changes made by anyone
// else since the apply are kept; when they overlap with ours the rollback is
// reported as failed instead of overwriting them.
func (e *Executor) rollback(ctx context.Context, applied []AppliedResource) *RollbackResult {
	logger := log.FromContext(ctx)
	startTime := time.Now()
	result := &RollbackResult{Success: true, Errors: []string{}}

	for i := len(applied) - 1; i >= 0; i-- {
		res := applied[i]
		key := fmt.Sprintf("%s/%s/%s", res.Kind, res.Namespace, res.Name)
		undo := e.undoUpdate
		if res.before == nil {
			undo = e.undoCreate
		}
		err := retry.RetryOnConflict(retry.DefaultBackoff, func() error { return undo(ctx, res) })
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("Failed to roll back %s: %v", key, err))
			result.Success = false
			logger.Error(err, "Rollback failed", "resource", key)
			continue
		}
		result.RolledBackCount++
		logger.Info("Rolled back", "resource", key)
	}

	result.RollbackTime = time.Since(startTime)
	logger.Info("Rollback complete",
		"success", result.Success,
		"rolledBack", result.RolledBackCount,
		"errors", len(result.Errors),
		"duration", result.RollbackTime.String(),
	)
	return result
}

// deleteTimeout is how long a rollback waits for a deleted resource to be gone.
var deleteTimeout = 30 * time.Second

// revisionAnnotation is numbered by the Deployment controller on every rollout.
const revisionAnnotation = "deployment.kubernetes.io/revision"

const deletePollInterval = 50 * time.Millisecond

var errReplaced = errors.New("it was replaced by someone else")

// getLive reads the current version of an applied resource, and refuses one that
// was deleted and created again by someone else.
func (e *Executor) getLive(ctx context.Context, res AppliedResource) (*unstructured.Unstructured, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(res.after.GroupVersionKind())
	if err := e.client.Get(ctx, client.ObjectKeyFromObject(res.after), live); err != nil {
		return nil, err
	}
	if live.GetUID() != res.after.GetUID() {
		return nil, errReplaced
	}
	return live, nil
}

// undoCreate deletes a resource created by the plan, unless it was edited since.
func (e *Executor) undoCreate(ctx context.Context, res AppliedResource) error {
	live, err := e.getLive(ctx, res)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	autoscaled := isAutoscaled(live)
	edited := changedPaths(createdContent(res.after, autoscaled), createdContent(live, autoscaled), "")
	if len(edited) > 0 {
		return fmt.Errorf("someone else changed %s", strings.Join(edited, ", "))
	}
	uid, version := live.GetUID(), live.GetResourceVersion()
	err = e.client.Delete(ctx, live, client.Preconditions{UID: &uid, ResourceVersion: &version})
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	// Finalizers can hold the resource after the delete is accepted.
	err = wait.PollUntilContextTimeout(ctx, deletePollInterval, deleteTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := e.getLive(ctx, res)
		if apierrors.IsNotFound(err) || errors.Is(err, errReplaced) {
			return true, nil
		}
		return false, err
	})
	if wait.Interrupted(err) {
		return errors.New("it is still being deleted")
	}
	return err
}

// undoUpdate puts back the fields changed by the plan and leaves the rest alone.
func (e *Executor) undoUpdate(ctx context.Context, res AppliedResource) error {
	live, err := e.getLive(ctx, res)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return errors.New("it was deleted by someone else")
		}
		return err
	}
	merged, conflicts := revert(withoutRevision(res.before), withoutRevision(res.after), content(live), "")
	restored := live.DeepCopy()
	setContent(restored, merged.(map[string]interface{}))
	if !reflect.DeepEqual(restored.Object, live.Object) {
		if err := e.client.Update(ctx, restored); err != nil {
			return err
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("someone else also changed %s", strings.Join(conflicts, ", "))
	}
	return nil
}

const metadataField = "metadata"

// userMetadata lists the metadata a manifest can meaningfully set. Everything
// else in metadata belongs to the API server.
var userMetadata = []string{"labels", "annotations", "finalizers", "ownerReferences"}

// content returns the parts of an object that a manifest controls.
func content(obj *unstructured.Unstructured) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range obj.DeepCopy().Object {
		switch k {
		case "apiVersion", "kind", "status":
		case metadataField:
			all, _ := v.(map[string]interface{})
			kept := map[string]interface{}{}
			for _, field := range userMetadata {
				if value, ok := all[field]; ok {
					kept[field] = value
				}
			}
			out[k] = kept
		default:
			out[k] = v
		}
	}
	return out
}

// setContent replaces the parts of obj returned by content.
func setContent(obj *unstructured.Unstructured, wanted map[string]interface{}) {
	for k := range content(obj) {
		if k != metadataField {
			delete(obj.Object, k)
		}
	}
	metadata := obj.Object[metadataField].(map[string]interface{})
	for _, field := range userMetadata {
		delete(metadata, field)
	}
	for k, v := range wanted {
		if k != metadataField {
			obj.Object[k] = v
			continue
		}
		for field, value := range v.(map[string]interface{}) {
			metadata[field] = value
		}
	}
}

// withoutRevision is content without the revision number of a Deployment.
func withoutRevision(obj *unstructured.Unstructured) map[string]interface{} {
	out := content(obj)
	if obj.GetKind() != "Deployment" {
		return out
	}
	unstructured.RemoveNestedField(out, metadataField, "annotations", revisionAnnotation)
	if annotations, _, _ := unstructured.NestedMap(out, metadataField, "annotations"); len(annotations) == 0 {
		unstructured.RemoveNestedField(out, metadataField, "annotations")
	}
	return out
}

// createdContent is content without what cluster controllers write by themselves
// on a new resource, which must not count as an edit by someone else.
func createdContent(obj *unstructured.Unstructured, autoscaled bool) map[string]interface{} {
	out := withoutRevision(obj)
	finalizers := slices.DeleteFunc(obj.GetFinalizers(), func(f string) bool {
		return f == "service.kubernetes.io/load-balancer-cleanup"
	})
	unstructured.RemoveNestedField(out, metadataField, "finalizers")
	if len(finalizers) > 0 {
		_ = unstructured.SetNestedStringSlice(out, finalizers, metadataField, "finalizers")
	}
	if autoscaled {
		unstructured.RemoveNestedField(out, "spec", "replicas")
	}
	return out
}

// isAutoscaled tells whether the current replica count was set by a
// HorizontalPodAutoscaler, as opposed to a person.
func isAutoscaled(obj *unstructured.Unstructured) bool {
	for _, f := range obj.GetManagedFields() {
		if f.Subresource == "scale" && f.Manager == "kube-controller-manager" &&
			f.FieldsV1 != nil && strings.Contains(string(f.FieldsV1.Raw), `"f:replicas"`) {
			return true
		}
	}
	return false
}

// absent stands for a field that is not there.
type absent struct{}

func isAbsent(v interface{}) bool {
	_, ok := v.(absent)
	return ok
}

func field(v interface{}, key string) interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		if value, ok := m[key]; ok {
			return value
		}
	}
	return absent{}
}

// sortedKeys returns the keys of all the maps, or false if any value is neither a
// map nor absent.
func sortedKeys(values ...interface{}) ([]string, bool) {
	set := map[string]struct{}{}
	for _, v := range values {
		switch m := v.(type) {
		case absent:
		case map[string]interface{}:
			for k := range m {
				set[k] = struct{}{}
			}
		default:
			return nil, false
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, true
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// revert undoes on live the change from before to after. A field that live holds
// with a third value is kept and returned as a conflict. Lists of named elements,
// such as containers, are compared by name; any other list is a single value.
func revert(before, after, live interface{}, path string) (interface{}, []string) {
	switch {
	case reflect.DeepEqual(before, after), reflect.DeepEqual(live, before):
		return live, nil
	case reflect.DeepEqual(live, after):
		return before, nil
	}
	if b, a, l, ok := byName(before, after, live); ok {
		merged, conflicts := revert(b, a, l, path)
		// The order is ours to put back unless someone else changed it too.
		liveNames, _ := elementNames(live)
		if afterNames, _ := elementNames(after); slices.Equal(liveNames, afterNames) {
			return namedList(merged, before, live), conflicts
		}
		return namedList(merged, live, before), conflicts
	}
	keys, ok := sortedKeys(before, after, live)
	if !ok {
		return live, []string{path}
	}
	out := map[string]interface{}{}
	var conflicts []string
	for _, k := range keys {
		value, c := revert(field(before, k), field(after, k), field(live, k), join(path, k))
		conflicts = append(conflicts, c...)
		if !isAbsent(value) {
			out[k] = value
		}
	}
	if len(out) == 0 && (isAbsent(before) || isAbsent(live)) {
		return absent{}, conflicts
	}
	return out, conflicts
}

// elementNames returns the names of the elements of a list, or false if it is not
// a list of uniquely named maps.
func elementNames(v interface{}) ([]string, bool) {
	list, ok := v.([]interface{})
	if !ok {
		return nil, false
	}
	names := make([]string, 0, len(list))
	for _, element := range list {
		name, ok := field(element, "name").(string)
		if !ok || slices.Contains(names, name) {
			return nil, false
		}
		names = append(names, name)
	}
	return names, true
}

// byName turns three lists of named elements into maps keyed by name.
func byName(before, after, live interface{}) (b, a, l map[string]interface{}, ok bool) {
	maps := make([]map[string]interface{}, 0, 3)
	for _, v := range []interface{}{before, after, live} {
		names, ok := elementNames(v)
		if !ok {
			return nil, nil, nil, false
		}
		m := map[string]interface{}{}
		for i, name := range names {
			m[name] = v.([]interface{})[i]
		}
		maps = append(maps, m)
	}
	return maps[0], maps[1], maps[2], true
}

// namedList turns a map keyed by name back into a list, in the order of first and
// then of second.
func namedList(merged, first, second interface{}) []interface{} {
	out := []interface{}{}
	seen := map[string]bool{}
	for _, order := range []interface{}{first, second} {
		names, _ := elementNames(order)
		for _, name := range names {
			if element := field(merged, name); !seen[name] && !isAbsent(element) {
				out = append(out, element)
				seen[name] = true
			}
		}
	}
	return out
}

// changedPaths lists the fields that differ between two values.
func changedPaths(a, b interface{}, path string) []string {
	if reflect.DeepEqual(a, b) {
		return nil
	}
	keys, ok := sortedKeys(a, b)
	if !ok || len(keys) == 0 {
		return []string{path}
	}
	var out []string
	for _, k := range keys {
		out = append(out, changedPaths(field(a, k), field(b, k), join(path, k))...)
	}
	return out
}
