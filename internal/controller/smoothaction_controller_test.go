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

package controller

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	smoothv1 "github.com/mbergo/smooth-operator/api/v1"
	"github.com/mbergo/smooth-operator/internal/executor"
)

// fakeStagingStore is an in-memory staging.Store for asserting what the
// reconciler writes to the "manobra" bucket, without reaching S3.
type fakeStagingStore struct {
	objects map[string][]byte
	failOn  string // Put fails for keys containing this, when set
}

func newFakeStagingStore() *fakeStagingStore {
	return &fakeStagingStore{objects: map[string][]byte{}}
}

func (f *fakeStagingStore) Put(_ context.Context, key string, data []byte) error {
	if f.failOn != "" && strings.Contains(key, f.failOn) {
		return fmt.Errorf("put %q refused", key)
	}
	f.objects[key] = data
	return nil
}

func (f *fakeStagingStore) ChildPrefixes(_ context.Context, prefix string) ([]string, error) {
	set := map[string]struct{}{}
	for k := range f.objects {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := k[len(prefix):]
		if i := strings.Index(rest, "/"); i >= 0 {
			set[prefix+rest[:i+1]] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	return out, nil
}

// configMapPatchYAML builds the YAML for a simple ConfigMap, the "simple patch"
// used to prove the executor really applies the plan to the cluster.
func configMapPatchYAML(name string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: default
data:
  hello: world
`, name)
}

// newReconciler wires a reconciler with a real executor (backed by the envtest
// client) and a buffered fake recorder.
func newReconciler() *SmoothActionReconciler {
	return &SmoothActionReconciler{
		Client:   k8sClient,
		Scheme:   k8sClient.Scheme(),
		Executor: executor.NewExecutor(k8sClient, executor.DefaultExecutorOptions()),
		Recorder: record.NewFakeRecorder(64),
	}
}

// reconcileUntilDone drives the reconciler a few times so that the two-step
// flow (first reconcile sets Proposed and requeues, second executes) completes.
func reconcileUntilDone(ctx context.Context, r *SmoothActionReconciler, key types.NamespacedName) {
	for i := 0; i < 3; i++ {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}
}

var _ = Describe("SmoothAction Controller", func() {
	Context("When reconciling an approved action", func() {
		const resourceName = "test-approved"
		const cmName = "smooth-applied-cm"

		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: "default"}

		AfterEach(func() {
			sa := &smoothv1.SmoothAction{}
			if err := k8sClient.Get(ctx, key, sa); err == nil {
				Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
			}
			cm := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, cm); err == nil {
				Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
			}
		})

		It("applies the patch and reports Applied with empty Git info", func() {
			By("creating an approved SmoothAction with a simple ConfigMap patch")
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef: "chat-approved",
					Mode:    "suggest",
					Approval: smoothv1.ApprovalInfo{
						Required:   true,
						ApprovedBy: "cap",
					},
					Patches: []smoothv1.Patch{
						{Kind: "ConfigMap", YAML: configMapPatchYAML(cmName)},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())

			By("reconciling to completion with staging enabled")
			store := newFakeStagingStore()
			r := newReconciler()
			r.Staging = store
			reconcileUntilDone(ctx, r, key)

			By("verifying the ConfigMap was actually created in the cluster")
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKeyWithValue("hello", "world"))

			By("verifying the status is Applied with no fabricated Git info")
			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("Applied"))
			Expect(updated.Status.Git).To(Equal(smoothv1.GitInfo{}))

			By("verifying plan and result were staged under v1")
			base := "default/" + resourceName + "/v1/"
			Expect(store.objects).To(HaveKey(base + "plan.json"))
			Expect(store.objects).To(HaveKey(base + "result.json"))
			Expect(store.objects).To(HaveKey(base + "manifests/00-configmap.yaml"))
			Expect(store.objects).To(HaveKey(base + "chart/" + resourceName + "-0.1.0.tgz"))
			Expect(string(store.objects[base+"result.json"])).To(ContainSubstring("\"success\": true"))
		})
	})

	Context("When the plan cannot be fully staged", func() {
		It("still applies, but stores no result or chart", func() {
			ctx := context.Background()
			key := types.NamespacedName{Name: "test-staging-fails", Namespace: "default"}
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef:  "chat-staging-fails",
					Mode:     "suggest",
					Approval: smoothv1.ApprovalInfo{Required: true, ApprovedBy: "cap"},
					Patches:  []smoothv1.Patch{{Kind: "ConfigMap", YAML: configMapPatchYAML("smooth-unstaged-cm")}},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
				cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "smooth-unstaged-cm", Namespace: "default"}}
				Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
			})

			store := newFakeStagingStore()
			store.failOn = "manifests/"
			r := newReconciler()
			r.Staging = store
			reconcileUntilDone(ctx, r, key)

			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("Applied"))
			Expect(store.objects).To(HaveLen(1))
			Expect(store.objects).To(HaveKey("default/test-staging-fails/v1/plan.json"))
		})
	})

	Context("When reconciling an unapproved action", func() {
		const resourceName = "test-unapproved"
		const cmName = "smooth-unapplied-cm"

		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: "default"}

		AfterEach(func() {
			sa := &smoothv1.SmoothAction{}
			if err := k8sClient.Get(ctx, key, sa); err == nil {
				Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
			}
			cm := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, cm); err == nil {
				Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
			}
		})

		It("does not apply the patch and stays Proposed", func() {
			By("creating a SmoothAction that requires approval but has none")
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef: "chat-unapproved",
					Mode:    "suggest",
					Approval: smoothv1.ApprovalInfo{
						Required:   true,
						ApprovedBy: "",
					},
					Patches: []smoothv1.Patch{
						{Kind: "ConfigMap", YAML: configMapPatchYAML(cmName)},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())

			By("reconciling with staging enabled")
			store := newFakeStagingStore()
			r := newReconciler()
			r.Staging = store
			reconcileUntilDone(ctx, r, key)

			By("verifying the ConfigMap was NOT created")
			cm := &corev1.ConfigMap{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: cmName, Namespace: "default"}, cm)
			Expect(errors.IsNotFound(err)).To(BeTrue())

			By("verifying the action is still waiting for approval, not Applied")
			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("Proposed"))

			By("verifying nothing was staged for an unapproved action")
			Expect(store.objects).To(BeEmpty())
		})
	})
})
