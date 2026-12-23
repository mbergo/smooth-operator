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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	smoothv1 "github.com/mbergo/smooth-operator/api/v1"
	"github.com/mbergo/smooth-operator/internal/chartpr"
	"github.com/mbergo/smooth-operator/internal/executor"
	"github.com/mbergo/smooth-operator/internal/staging"
)

// fakeStagingStore is an in-memory staging.Store for asserting what the
// reconciler writes to the "manobra" bucket, without reaching S3.
type fakeStagingStore struct {
	objects map[string][]byte
	failOn  string // Put fails for keys containing this, when set
	// failTimes limits failOn to that many failures; 0 means it always fails.
	failTimes int
	failed    int
}

func newFakeStagingStore() *fakeStagingStore {
	return &fakeStagingStore{objects: map[string][]byte{}}
}

func (f *fakeStagingStore) Put(_ context.Context, key string, data []byte) error {
	if f.failOn != "" && strings.Contains(key, f.failOn) &&
		(f.failTimes == 0 || f.failed < f.failTimes) {
		f.failed++
		return fmt.Errorf("put %q refused", key)
	}
	f.objects[key] = data
	return nil
}

func (f *fakeStagingStore) Get(_ context.Context, key string) ([]byte, error) {
	data, ok := f.objects[key]
	if !ok {
		return nil, staging.ErrNotFound
	}
	return data, nil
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

// fakePublisher records the charts it is given and fails the first failTimes.
type fakePublisher struct {
	calls     []chartpr.Change
	failTimes int
	err       error // what a failure returns
	onPublish func()
}

var errGitDown = fmt.Errorf("git server is down")

func (f *fakePublisher) Publish(_ context.Context, c chartpr.Change) (*chartpr.Result, error) {
	f.calls = append(f.calls, c)
	if f.onPublish != nil {
		f.onPublish()
	}
	if len(f.calls) <= f.failTimes {
		if f.err != nil {
			return nil, f.err
		}
		return nil, errGitDown
	}
	return &chartpr.Result{Branch: "smooth/" + c.Version, Commit: "abc"}, nil
}

// staleClient serves an old copy of the SmoothAction, like an informer cache that
// has not caught up yet.
type staleClient struct {
	client.Client
	stale *smoothv1.SmoothAction
}

func (c *staleClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if sa, ok := obj.(*smoothv1.SmoothAction); ok {
		c.stale.DeepCopyInto(sa)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// hookStore runs onPut before every write, to act in the middle of an execution.
type hookStore struct {
	*fakeStagingStore
	onPut func(key string)
}

func (h *hookStore) Put(ctx context.Context, key string, data []byte) error {
	h.onPut(key)
	return h.fakeStagingStore.Put(ctx, key, data)
}

// createHookClient runs onCreate before every Create, to change the cluster in
// the middle of an execution.
type createHookClient struct {
	client.Client
	onCreate func(obj client.Object)
}

func (c *createHookClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.onCreate(obj)
	return c.Client.Create(ctx, obj, opts...)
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

	Context("When a later manifest fails", func() {
		It("removes what it created and restores what it changed", func() {
			ctx := context.Background()
			key := types.NamespacedName{Name: "test-rollback", Namespace: "default"}
			cmKey := types.NamespacedName{Name: "smooth-restored-cm", Namespace: "default"}
			deployKey := types.NamespacedName{Name: "smooth-rolled-back", Namespace: "default"}

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: cmKey.Name, Namespace: cmKey.Namespace},
				Data:       map[string]string{"hello": "before"},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			deployment := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: default
spec:
  selector: {matchLabels: {app: x}}
  template:
    metadata: {labels: {app: x}}
    spec: {containers: [{name: x, image: x}]}
`, deployKey.Name)
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef:  "chat-rollback",
					Mode:     "suggest",
					Approval: smoothv1.ApprovalInfo{Required: true, ApprovedBy: "cap"},
					Patches: []smoothv1.Patch{
						{Kind: "ConfigMap", YAML: configMapPatchYAML(cmKey.Name)},
						{Kind: "Deployment", YAML: deployment},
						{Kind: "ConfigMap", YAML: strings.Replace(configMapPatchYAML("smooth-nowhere"),
							"namespace: default", "namespace: does-not-exist", 1)},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sa))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cm))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: deployKey.Name, Namespace: deployKey.Namespace},
				}))).To(Succeed())
			})
			reconcileUntilDone(ctx, newReconciler(), key)

			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("RolledBack"))
			err := k8sClient.Get(ctx, deployKey, &appsv1.Deployment{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "the created Deployment must be gone")
			restored := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, cmKey, restored)).To(Succeed())
			Expect(restored.Data).To(HaveKeyWithValue("hello", "before"))
		})
	})

	Context("When an action could be executed twice", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "test-once", Namespace: "default"}

		BeforeEach(func() {
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef:  "chat-once",
					Mode:     "suggest",
					Approval: smoothv1.ApprovalInfo{Required: true, ApprovedBy: "cap"},
					Patches:  []smoothv1.Patch{{Kind: "ConfigMap", YAML: configMapPatchYAML("smooth-once-cm")}},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
				cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "smooth-once-cm", Namespace: "default"}}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cm))).To(Succeed())
			})
		})

		It("does not run again when the cache still says Proposed", func() {
			store := newFakeStagingStore()
			r := newReconciler()
			r.Staging = store
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			stale := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, stale)).To(Succeed())
			Expect(stale.Status.State).To(Equal("Proposed"))
			reconcileUntilDone(ctx, r, key)

			r.Client = &staleClient{Client: k8sClient, stale: stale}
			_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(store.objects).To(HaveKey("default/test-once/v1/plan.json"))
			Expect(store.objects).NotTo(HaveKey("default/test-once/v2/plan.json"))
		})

		It("keeps the outcome when the action is edited while it runs", func() {
			store := &hookStore{fakeStagingStore: newFakeStagingStore()}
			store.onPut = func(k string) {
				if !strings.HasSuffix(k, "plan.json") {
					return
				}
				sa := &smoothv1.SmoothAction{}
				Expect(k8sClient.Get(ctx, key, sa)).To(Succeed())
				sa.Annotations = map[string]string{"edited": "mid-run"}
				Expect(k8sClient.Update(ctx, sa)).To(Succeed())
			}
			r := newReconciler()
			r.Staging = store
			reconcileUntilDone(ctx, r, key)

			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("Applied"))
			Expect(store.objects).NotTo(HaveKey("default/test-once/v2/plan.json"))
		})

		It("does not run again after the operator dies half way", func() {
			store := &hookStore{fakeStagingStore: newFakeStagingStore()}
			store.onPut = func(k string) {
				if strings.HasSuffix(k, "result.json") {
					panic("operator died")
				}
			}
			r := newReconciler()
			r.Staging = store
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(func() { _, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) }).To(Panic())

			By("removing what was applied, so that a second run would be visible")
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "smooth-once-cm", Namespace: "default"}}
			Expect(k8sClient.Delete(ctx, cm)).To(Succeed())

			restarted := newReconciler()
			restarted.Staging = store.fakeStagingStore
			reconcileUntilDone(ctx, restarted, key)

			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("Error"))
			Expect(updated.Status.Errors).To(ContainElement(ContainSubstring("interrupted")))
			Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), cm))).To(BeTrue())
			Expect(store.objects).NotTo(HaveKey("default/test-once/v2/plan.json"))
		})

		It("says so when the patches were replaced while it ran", func() {
			store := &hookStore{fakeStagingStore: newFakeStagingStore()}
			store.onPut = func(k string) {
				if !strings.HasSuffix(k, "plan.json") {
					return
				}
				sa := &smoothv1.SmoothAction{}
				Expect(k8sClient.Get(ctx, key, sa)).To(Succeed())
				sa.Spec.Patches[0].YAML = configMapPatchYAML("smooth-late-cm")
				Expect(k8sClient.Update(ctx, sa)).To(Succeed())
			}
			r := newReconciler()
			r.Staging = store
			reconcileUntilDone(ctx, r, key)

			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			Expect(updated.Status.State).To(Equal("Applied"))
			Expect(updated.Status.ObservedGeneration).To(Equal(int64(1)))
			Expect(updated.Generation).To(Equal(int64(2)))
			Expect(meta.IsStatusConditionFalse(updated.Status.Conditions, "SpecExecuted")).To(BeTrue())
			late := types.NamespacedName{Name: "smooth-late-cm", Namespace: "default"}
			Expect(errors.IsNotFound(k8sClient.Get(ctx, late, &corev1.ConfigMap{}))).To(BeTrue(),
				"the new patch was never approved")
		})
	})

	Context("When someone else changes a resource before the rollback", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "test-shared", Namespace: "default"}
		oldKey := types.NamespacedName{Name: "smooth-shared-cm", Namespace: "default"}
		newKey := types.NamespacedName{Name: "smooth-new-cm", Namespace: "default"}

		// run executes an action that updates oldKey, creates newKey and then
		// fails; meanwhile runs just before the failure.
		run := func(meanwhile func()) *smoothv1.SmoothAction {
			Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: oldKey.Name, Namespace: oldKey.Namespace},
				Data:       map[string]string{"hello": "before"},
			})).To(Succeed())
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef:  "chat-shared",
					Mode:     "suggest",
					Approval: smoothv1.ApprovalInfo{Required: true, ApprovedBy: "cap"},
					Patches: []smoothv1.Patch{
						{Kind: "ConfigMap", YAML: configMapPatchYAML(oldKey.Name)},
						{Kind: "ConfigMap", YAML: configMapPatchYAML(newKey.Name)},
						{Kind: "ConfigMap", YAML: strings.Replace(configMapPatchYAML("smooth-nowhere"),
							"namespace: default", "namespace: does-not-exist", 1)},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
				for _, k := range []types.NamespacedName{oldKey, newKey} {
					cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: k.Name, Namespace: k.Namespace}}
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cm))).To(Succeed())
				}
			})
			r := newReconciler()
			r.Executor = executor.NewExecutor(&createHookClient{Client: k8sClient, onCreate: func(obj client.Object) {
				if obj.GetName() == "smooth-nowhere" {
					meanwhile()
				}
			}}, executor.DefaultExecutorOptions())
			reconcileUntilDone(ctx, r, key)
			updated := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			return updated
		}
		set := func(k types.NamespacedName, field, value string) {
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, k, cm)).To(Succeed())
			cm.Data[field] = value
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		}
		data := func(k types.NamespacedName) map[string]string {
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, k, cm)).To(Succeed())
			return cm.Data
		}

		It("undoes its own fields and keeps the others", func() {
			sa := run(func() { set(oldKey, "theirs", "kept") })
			Expect(sa.Status.State).To(Equal("RolledBack"))
			Expect(data(oldKey)).To(Equal(map[string]string{"hello": "before", "theirs": "kept"}))
			Expect(errors.IsNotFound(k8sClient.Get(ctx, newKey, &corev1.ConfigMap{}))).To(BeTrue())
		})

		It("leaves a field they changed too, and does not claim a rollback", func() {
			sa := run(func() { set(oldKey, "hello", "theirs") })
			Expect(sa.Status.State).To(Equal("Error"))
			Expect(sa.Status.Errors).To(ContainElement(ContainSubstring("data.hello")))
			Expect(data(oldKey)).To(Equal(map[string]string{"hello": "theirs"}))
		})

		It("does not delete a created resource that they edited", func() {
			sa := run(func() { set(newKey, "theirs", "kept") })
			Expect(sa.Status.State).To(Equal("Error"))
			Expect(data(newKey)).To(HaveKeyWithValue("theirs", "kept"))
		})

		It("does not delete a replacement with the same name", func() {
			sa := run(func() {
				cm := &corev1.ConfigMap{}
				Expect(k8sClient.Get(ctx, newKey, cm)).To(Succeed())
				Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
				Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: newKey.Name, Namespace: newKey.Namespace},
					Data:       cm.Data,
				})).To(Succeed())
			})
			Expect(sa.Status.State).To(Equal("Error"))
			Expect(data(newKey)).To(HaveKeyWithValue("hello", "world"))
		})
	})

	Context("When the bucket fails for a moment", func() {
		It("retries and still stores the chart", func() {
			ctx := context.Background()
			stagingRetryDelay = time.Millisecond
			DeferCleanup(func() { stagingRetryDelay = time.Second })
			store := newFakeStagingStore()
			store.failOn, store.failTimes = "chart/", 2
			r := newReconciler()
			r.Staging = store
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: "flaky", Namespace: "default"},
				Spec: smoothv1.SmoothActionSpec{
					Patches: []smoothv1.Patch{{Kind: "ConfigMap", YAML: configMapPatchYAML("flaky")}},
				},
			}
			r.recordResult(ctx, sa, "v1", &executor.ExecutionResult{Success: true})
			Expect(store.failed).To(Equal(2))
			Expect(store.objects).To(HaveKey("default/flaky/v1/chart/flaky-0.1.0.tgz"))
		})
	})

	Context("When charts are proposed in Git", func() {
		const name = "test-chart-pr"
		ctx := context.Background()
		key := types.NamespacedName{Name: name, Namespace: "default"}

		// editOnResult runs while the result is being stored.
		var editOnResult func()

		execute := func(charts *fakePublisher, patch smoothv1.Patch) (*smoothv1.SmoothAction, string) {
			DeferCleanup(func(delay time.Duration) { stagingRetryDelay = delay }, stagingRetryDelay)
			stagingRetryDelay = time.Millisecond
			sa := &smoothv1.SmoothAction{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec: smoothv1.SmoothActionSpec{
					ChatRef: "chat", Mode: "suggest",
					Approval: smoothv1.ApprovalInfo{Required: true, ApprovedBy: "alice"},
					Patches:  []smoothv1.Patch{patch},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sa))).To(Succeed())
				meta := metav1.ObjectMeta{Name: "chart-pr", Namespace: "default"}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: meta}))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: meta}))).To(Succeed())
			})
			recorder := record.NewFakeRecorder(100)
			r := &SmoothActionReconciler{
				Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: recorder,
				Executor: executor.NewExecutor(k8sClient, executor.DefaultExecutorOptions()),
				Charts:   charts,
				Staging: &hookStore{fakeStagingStore: newFakeStagingStore(), onPut: func(k string) {
					if strings.HasSuffix(k, "result.json") && editOnResult != nil {
						editOnResult()
					}
				}},
			}
			for range 4 {
				// A failed push is returned so that the controller tries again later.
				if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
					Expect(err).To(MatchError(errGitDown))
				}
			}
			got := &smoothv1.SmoothAction{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Status.State).To(Equal("Applied"))
			close(recorder.Events)
			var events strings.Builder
			for e := range recorder.Events {
				events.WriteString(e + "\n")
			}
			return got, events.String()
		}
		configMap := smoothv1.Patch{Kind: "ConfigMap", YAML: configMapPatchYAML("chart-pr")}

		It("proposes the chart after saving the outcome, and records the branch", func() {
			charts := &fakePublisher{failTimes: 1}
			charts.onPublish = func() {
				saved := &smoothv1.SmoothAction{}
				Expect(k8sClient.Get(ctx, key, saved)).To(Succeed())
				Expect(saved.Status.State).To(Equal("Applied"))
			}
			got, events := execute(charts, configMap)
			Expect(charts.calls).To(HaveLen(2))
			Expect(charts.calls[1].Version).To(Equal("v1"))
			Expect(charts.calls[1].Archive).NotTo(BeEmpty())
			Expect(got.Status.Git).To(Equal(smoothv1.GitInfo{Branch: "smooth/v1", Commit: "abc"}))
			Expect(events).To(ContainSubstring("ChartProposed"))
		})

		It("keeps the action Applied and the chart queued while Git is down", func() {
			got, events := execute(&fakePublisher{failTimes: 100}, configMap)
			Expect(got.Status.Git).To(Equal(smoothv1.GitInfo{}))
			Expect(got.Status.Errors).To(BeEmpty())
			Expect(events).To(ContainSubstring("ChartNotProposed"))
			queued := meta.FindStatusCondition(got.Status.Conditions, conditionChartProposed)
			Expect(queued.Reason).To(Equal(reasonPending))
			Expect(queued.Message).To(HavePrefix("default/" + name + "/v1/chart/"))
		})

		It("gives up when the branch already holds something else", func() {
			charts := &fakePublisher{failTimes: 100, err: chartpr.ErrConflict}
			got, events := execute(charts, configMap)
			Expect(charts.calls).To(HaveLen(1))
			Expect(events).To(ContainSubstring("ChartNotProposed"))
			failed := meta.FindStatusCondition(got.Status.Conditions, conditionChartProposed)
			Expect(failed.Reason).To(Equal(reasonFailed))
		})

		It("never pushes a Secret", func() {
			charts := &fakePublisher{}
			_, events := execute(charts, smoothv1.Patch{
				Kind: "Secret",
				YAML: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: chart-pr\n  namespace: default\nstringData:\n  a: b\n",
			})
			Expect(charts.calls).To(BeEmpty())
			Expect(events).To(ContainSubstring("contains a Secret"))
		})

		It("proposes the chart later when the operator stopped before the push", func() {
			charts := &fakePublisher{}
			got, _ := execute(charts, configMap)
			before := got.DeepCopy()
			got.Status.Git = smoothv1.GitInfo{}
			meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
				Type: conditionChartProposed, Status: metav1.ConditionFalse, Reason: reasonPending,
				Message: "default/" + name + "/v1/chart/web.tgz",
			})
			Expect(k8sClient.Status().Patch(ctx, got, client.MergeFrom(before))).To(Succeed())

			store := newFakeStagingStore()
			Expect(store.Put(ctx, "default/"+name+"/v1/chart/web.tgz", []byte("chart"))).To(Succeed())
			restarted := &fakePublisher{}
			r := newReconciler()
			r.Staging, r.Charts = store, restarted
			for range 3 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(restarted.calls).To(Equal([]chartpr.Change{{
				Namespace: "default", Name: name, Version: "v1", Archive: []byte("chart"),
			}}))
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Status.State).To(Equal("Applied"))
			Expect(got.Status.Git.Branch).To(Equal("smooth/v1"))
		})

		It("checks for a Secret in what ran, not in a later edit", func() {
			charts := &fakePublisher{}
			editOnResult = func() {
				sa := &smoothv1.SmoothAction{}
				Expect(k8sClient.Get(ctx, key, sa)).To(Succeed())
				sa.Spec.Patches = []smoothv1.Patch{configMap}
				Expect(k8sClient.Update(ctx, sa)).To(Succeed())
			}
			DeferCleanup(func() { editOnResult = nil })
			execute(charts, smoothv1.Patch{
				Kind: "Secret",
				YAML: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: chart-pr\n  namespace: default\nstringData:\n  a: b\n",
			})
			Expect(charts.calls).To(BeEmpty())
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
