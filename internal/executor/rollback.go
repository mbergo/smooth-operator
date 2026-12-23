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
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// rollback undoes the applied resources, last one first. Changes made by anyone
// else since the apply are kept; when they overlap with ours the rollback is
// reported as failed instead of overwriting them.
func (e *Executor) rollback(ctx context.Context, applied []AppliedResource) *RollbackResult {
	log := log.FromContext(ctx)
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
			log.Error(err, "Rollback failed", "resource", key)
			continue
		}
		result.RolledBackCount++
		log.Info("Rolled back", "resource", key)
	}

	result.RollbackTime = time.Since(startTime)
	log.Info("Rollback complete",
		"success", result.Success,
		"rolledBack", result.RolledBackCount,
		"errors", len(result.Errors),
		"duration", result.RollbackTime.String(),
	)
	return result
}

// getLive reads the current version of an applied resource, and refuses one that
// was deleted and created again by someone else.
func (e *Executor) getLive(ctx context.Context, res AppliedResource) (*unstructured.Unstructured, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(res.after.GroupVersionKind())
	if err := e.client.Get(ctx, client.ObjectKeyFromObject(res.after), live); err != nil {
		return nil, err
	}
	if live.GetUID() != res.after.GetUID() {
		return nil, errors.New("it was replaced by someone else")
	}
	return live, nil
}

// undoCreate deletes a resource created by the plan, unless it was edited since.
func (e *Executor) undoCreate(ctx context.Context, res AppliedResource) error {
	live, err := e.getLive(ctx, res)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if edited := changedPaths(createdContent(res.after), createdContent(live), ""); len(edited) > 0 {
		return fmt.Errorf("someone else changed %s", strings.Join(edited, ", "))
	}
	uid, version := live.GetUID(), live.GetResourceVersion()
	return client.IgnoreNotFound(e.client.Delete(ctx, live,
		client.Preconditions{UID: &uid, ResourceVersion: &version}))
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
	merged, conflicts := revert(content(res.before), content(res.after), content(live), "")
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

// userMetadata lists the metadata a manifest can meaningfully set. Everything
// else in metadata belongs to the API server.
var userMetadata = []string{"labels", "annotations", "finalizers", "ownerReferences"}

// content returns the parts of an object that a manifest controls.
func content(obj *unstructured.Unstructured) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range obj.DeepCopy().Object {
		switch k {
		case "apiVersion", "kind", "status":
		case "metadata":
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
		if k != "metadata" {
			delete(obj.Object, k)
		}
	}
	metadata := obj.Object["metadata"].(map[string]interface{})
	for _, field := range userMetadata {
		delete(metadata, field)
	}
	for k, v := range wanted {
		if k != "metadata" {
			obj.Object[k] = v
			continue
		}
		for field, value := range v.(map[string]interface{}) {
			metadata[field] = value
		}
	}
}

// createdContent is content without what cluster controllers write by themselves
// on a new resource, which must not count as an edit by someone else.
func createdContent(obj *unstructured.Unstructured) map[string]interface{} {
	out := content(obj)
	unstructured.RemoveNestedField(out, "metadata", "finalizers")
	unstructured.RemoveNestedField(out, "metadata", "annotations", "deployment.kubernetes.io/revision")
	if annotations, _, _ := unstructured.NestedMap(out, "metadata", "annotations"); len(annotations) == 0 {
		unstructured.RemoveNestedField(out, "metadata", "annotations")
	}
	unstructured.RemoveNestedField(out, "spec", "replicas") // set by autoscalers
	return out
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
// with a third value is kept and returned as a conflict. Lists count as a single
// value.
func revert(before, after, live interface{}, path string) (interface{}, []string) {
	switch {
	case reflect.DeepEqual(before, after), reflect.DeepEqual(live, before):
		return live, nil
	case reflect.DeepEqual(live, after):
		return before, nil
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
