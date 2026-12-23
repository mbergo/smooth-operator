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
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func parse(t *testing.T, doc string) interface{} {
	t.Helper()
	var out interface{}
	if err := json.Unmarshal([]byte(doc), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRevertNamedLists(t *testing.T) {
	before := `{"containers":[{"name":"app","image":"app:1"},{"name":"side","image":"side:1"}]}`
	after := `{"containers":[{"name":"app","image":"app:2"},{"name":"side","image":"side:1"}]}`
	for name, tc := range map[string]struct {
		before, after, live, want string
		conflicts                 []string
	}{
		"another container edited": {
			before, after,
			`{"containers":[{"name":"app","image":"app:2"},{"name":"side","image":"side:2"}]}`,
			`{"containers":[{"name":"app","image":"app:1"},{"name":"side","image":"side:2"}]}`, nil,
		},
		"container injected by someone else": {
			before, after,
			`{"containers":[{"name":"new"},{"name":"app","image":"app:2"},{"name":"side","image":"side:1"}]}`,
			`{"containers":[{"name":"new"},{"name":"app","image":"app:1"},{"name":"side","image":"side:1"}]}`, nil,
		},
		"container we removed": {
			before, `{"containers":[{"name":"app","image":"app:1"}]}`,
			`{"containers":[{"name":"app","image":"app:9"}]}`,
			`{"containers":[{"name":"app","image":"app:9"},{"name":"side","image":"side:1"}]}`, nil,
		},
		"same image edited": {
			before, after,
			`{"containers":[{"name":"app","image":"app:3"},{"name":"side","image":"side:1"}]}`,
			`{"containers":[{"name":"app","image":"app:3"},{"name":"side","image":"side:1"}]}`,
			[]string{"containers.app.image"},
		},
		"order changed and another container edited": {
			before, `{"containers":[{"name":"side","image":"side:1"},{"name":"app","image":"app:1"}]}`,
			`{"containers":[{"name":"side","image":"side:2"},{"name":"app","image":"app:1"}]}`,
			`{"containers":[{"name":"app","image":"app:1"},{"name":"side","image":"side:2"}]}`, nil,
		},
		"list without names": {
			`{"args":["a"]}`, `{"args":["b"]}`, `{"args":["c"]}`, `{"args":["c"]}`, []string{"args"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, conflicts := revert(parse(t, tc.before), parse(t, tc.after), parse(t, tc.live), "")
			if want := parse(t, tc.want); !reflect.DeepEqual(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
			if !reflect.DeepEqual(conflicts, tc.conflicts) {
				t.Errorf("got conflicts %v, want %v", conflicts, tc.conflicts)
			}
		})
	}
}

func deployment(edit func(*unstructured.Unstructured)) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default", "uid": "1"},
		"spec":     map[string]interface{}{"replicas": int64(1)},
	}}
	if edit != nil {
		edit(obj)
	}
	return obj
}

func scaledBy(manager string) func(*unstructured.Unstructured) {
	return func(obj *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(obj.Object, int64(5), "spec", "replicas")
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{{
			Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "scale",
			APIVersion: "apps/v1", FieldsType: "FieldsV1",
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{}}}`)},
		}})
	}
}

// stored returns obj as the API returns it once saved.
func stored(t *testing.T, obj *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(obj).Build()
	out := deployment(nil)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUndoCreate(t *testing.T) {
	deleteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { deleteTimeout = 30 * time.Second })
	finalizer := func(name string) func(*unstructured.Unstructured) {
		return func(obj *unstructured.Unstructured) { obj.SetFinalizers([]string{name}) }
	}
	for name, tc := range map[string]struct {
		after, live *unstructured.Unstructured
		wantErr     string
	}{
		"untouched":                {deployment(nil), deployment(nil), ""},
		"scaled by the autoscaler": {deployment(nil), deployment(scaledBy("kube-controller-manager")), ""},
		"scaled by hand":           {deployment(nil), deployment(scaledBy("kubectl")), "spec.replicas"},
		"finalizer from others":    {deployment(nil), deployment(finalizer("example.com/hold")), "metadata.finalizers"},
		"deletion held": {
			deployment(finalizer("example.com/hold")), deployment(finalizer("example.com/hold")), "still being deleted",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithReturnManagedFields().WithObjects(tc.live).Build()
			e := NewExecutor(c, DefaultExecutorOptions())
			err := e.undoCreate(context.Background(), AppliedResource{after: stored(t, tc.after)})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(tc.live), deployment(nil)); err == nil {
					t.Error("the resource is still there")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got error %v, want one about %q", err, tc.wantErr)
			}
		})
	}
}

func TestUndoUpdateIgnoresRevision(t *testing.T) {
	version := func(replicas int64, revision string) *unstructured.Unstructured {
		return deployment(func(obj *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(obj.Object, replicas, "spec", "replicas")
			if revision != "" {
				obj.SetAnnotations(map[string]string{revisionAnnotation: revision})
			}
		})
	}
	live := version(3, "2")
	c := fake.NewClientBuilder().WithObjects(live).Build()
	e := NewExecutor(c, DefaultExecutorOptions())
	res := AppliedResource{before: stored(t, version(1, "")), after: stored(t, version(3, "1"))}
	if err := e.undoUpdate(context.Background(), res); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(live), live); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := unstructured.NestedInt64(live.Object, "spec", "replicas"); n != 1 {
		t.Errorf("got %d replicas, want 1", n)
	}
	if got := live.GetAnnotations()[revisionAnnotation]; got != "2" {
		t.Errorf("got revision %q, want it left at 2", got)
	}
}

func TestRevisionOnlyIgnoredOnDeployments(t *testing.T) {
	obj := deployment(nil)
	obj.SetAnnotations(map[string]string{revisionAnnotation: "1"})
	for kind, want := range map[string]bool{"Deployment": false, "Service": true} {
		obj.SetKind(kind)
		_, found, _ := unstructured.NestedString(withoutRevision(obj), "metadata", "annotations", revisionAnnotation)
		if found != want {
			t.Errorf("%s: annotation kept is %v, want %v", kind, found, want)
		}
	}
}
