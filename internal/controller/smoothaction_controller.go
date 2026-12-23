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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	smoothv1 "github.com/mbergo/smooth-operator/api/v1"
	"github.com/mbergo/smooth-operator/internal/chart"
	"github.com/mbergo/smooth-operator/internal/chartpr"
	"github.com/mbergo/smooth-operator/internal/executor"
	"github.com/mbergo/smooth-operator/internal/planner"
	"github.com/mbergo/smooth-operator/internal/staging"
)

// stagingRetryDelay is the wait before a failed result or chart upload is
// retried; it doubles after each attempt.
var stagingRetryDelay = time.Second

const stagingAttempts = 3

const (
	// stateExecuting is the state of an action from its claim to its outcome.
	stateExecuting = "Executing"
	stateError     = "Error"
	// conditionSpecExecuted is False when the current spec is not what was run.
	conditionSpecExecuted = "SpecExecuted"
	// conditionChartProposed tracks the push of the chart to Git. While its reason
	// is reasonPending, its message is the bucket key of the chart to push.
	conditionChartProposed = "ChartProposed"
	reasonPending          = "Pending"
)

const (
	reasonProposed  = "Proposed"
	reasonUnchanged = "Unchanged"
	reasonFailed    = "Failed"
)

// retryStaging runs op until it succeeds or stagingAttempts is reached. After a
// successful apply the version is never revisited, so a brief bucket failure
// would otherwise lose its result or chart for good.
func retryStaging(ctx context.Context, op func() error) error {
	delay := stagingRetryDelay
	for attempt := 1; ; attempt++ {
		err := op()
		if err == nil || attempt == stagingAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// SmoothActionReconciler reconciles a SmoothAction object
type SmoothActionReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Executor *executor.Executor
	Recorder record.EventRecorder
	// Staging, when set, records each execution's plan and result to an
	// object-store "manobra" area, one immutable version per run. Nil disables
	// staging (the controller then behaves as before).
	Staging staging.Store
	// Charts, when set, proposes each staged chart as a pull request.
	Charts ChartPublisher
}

// ChartPublisher pushes a chart version for review.
type ChartPublisher interface {
	Publish(ctx context.Context, c chartpr.Change) (*chartpr.Result, error)
}

// +kubebuilder:rbac:groups=smoothoperator.io,resources=smoothactions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=smoothoperator.io,resources=smoothactions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=smoothoperator.io,resources=smoothactions/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// The SmoothAction controller handles execution of validated plans:
// - Suggest mode: Wait for approval, then execute
// - Auto mode: Execute immediately (if risk allows)
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/reconcile
func (r *SmoothActionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Fetch the SmoothAction instance
	smoothAction := &smoothv1.SmoothAction{}
	err := r.Client.Get(ctx, req.NamespacedName, smoothAction)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("SmoothAction not found, ignoring")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get SmoothAction")
		return ctrl.Result{}, err
	}

	log.Info("Reconciling SmoothAction",
		"name", smoothAction.Name,
		"mode", smoothAction.Spec.Mode,
		"status", smoothAction.Status.State,
	)

	// Initialize status if not set
	if smoothAction.Status.State == "" {
		if smoothAction.Spec.Mode == "auto" {
			smoothAction.Status.State = "Proposed"
			r.Recorder.Event(smoothAction, "Normal", "Proposed", "SmoothAction proposed for auto-execution")
		} else {
			smoothAction.Status.State = "Proposed"
			r.Recorder.Event(smoothAction, "Normal", "Proposed", "SmoothAction proposed, awaiting approval")
		}

		if err := r.Status().Update(ctx, smoothAction); err != nil {
			log.Error(err, "Failed to update initial status")
			return ctrl.Result{}, err
		}

		return ctrl.Result{Requeue: true}, nil
	}

	// Check if already in terminal state
	if isFinished(smoothAction.Status.State) {
		log.Info("SmoothAction in terminal state", "state", smoothAction.Status.State)
		if err := r.publishChart(ctx, smoothAction); err != nil {
			return ctrl.Result{}, err
		}
		return r.reportUnexecutedSpec(ctx, smoothAction)
	}

	// An execution runs within a single reconcile, so finding one in progress here
	// means that the operator stopped half way through it.
	if smoothAction.Status.State == stateExecuting {
		return r.reportInterrupted(ctx, smoothAction)
	}

	// SUGGEST MODE: Wait for approval
	if smoothAction.Spec.Mode == "suggest" && smoothAction.Status.State == "Proposed" {
		if smoothAction.Spec.Approval.Required && smoothAction.Spec.Approval.ApprovedBy == "" {
			log.Info("Waiting for approval (suggest mode)")
			// Requeue to check for approval
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}

		if smoothAction.Spec.Approval.ApprovedBy != "" {
			log.Info("Approval received, proceeding with execution",
				"approvedBy", smoothAction.Spec.Approval.ApprovedBy)
		}
	}

	// AUTO MODE or APPROVED SUGGEST MODE: Execute
	if (smoothAction.Spec.Mode == "auto" || smoothAction.Spec.Approval.ApprovedBy != "") &&
		smoothAction.Status.State == "Proposed" {

		// Claim the action before touching the cluster. The read above comes from a
		// cache that may lag behind our own last write; the claim is refused when it
		// does, so an action that already ran is never executed again.
		smoothAction.Status.State = stateExecuting
		smoothAction.Status.ObservedGeneration = smoothAction.Generation
		if err := r.Status().Update(ctx, smoothAction); err != nil {
			if apierrors.IsConflict(err) {
				log.Info("SmoothAction read was stale, retrying")
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		before := smoothAction.DeepCopy()

		log.Info("Executing SmoothAction", "mode", smoothAction.Spec.Mode)
		if smoothAction.Spec.Approval.ApprovedBy != "" {
			r.Recorder.Event(smoothAction, "Normal", "Approved",
				fmt.Sprintf("Approved by %s", smoothAction.Spec.Approval.ApprovedBy))
		}

		// Build an execution plan from the approved patches. Each patch's YAML is
		// parsed and validated (and tagged new/update) by the planner's validator,
		// which is the same path the real planning flow uses.
		plan := &planner.Plan{Manifests: []planner.ValidatedManifest{}}
		validator := planner.NewManifestValidator(r.Client)
		planErrors := []string{}
		for i, patch := range smoothAction.Spec.Patches {
			manifest, verr := validator.ValidateYAML(ctx, patch.YAML)
			if verr != nil {
				planErrors = append(planErrors,
					fmt.Sprintf("patch %d (%s): %v", i, patch.Kind, verr))
				continue
			}
			plan.Manifests = append(plan.Manifests, *manifest)
		}

		// A patch that will not parse or validate stops execution before the
		// cluster is touched.
		if len(planErrors) > 0 {
			smoothAction.Status.State = stateError
			smoothAction.Status.Errors = planErrors
			r.Recorder.Event(smoothAction, "Warning", "Error",
				fmt.Sprintf("Failed to build plan: %d error(s)", len(planErrors)))
			if err := r.saveOutcome(ctx, smoothAction, before); err != nil {
				log.Error(err, "Failed to update status to Error")
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}

		// Stage the plan to the "manobra" bucket before touching the cluster, so
		// the attempt is recorded under a fresh immutable version. A staging
		// failure is surfaced but does not abort the apply.
		stagedVersion := r.recordPlan(ctx, smoothAction, plan)

		// Apply the plan through the executor and record the real outcome.
		result, err := r.Executor.Execute(ctx, plan)
		if err != nil {
			smoothAction.Status.State = stateError
			smoothAction.Status.Errors = []string{err.Error()}
			r.Recorder.Event(smoothAction, "Warning", "Error",
				fmt.Sprintf("Execution failed: %v", err))
			if uerr := r.saveOutcome(ctx, smoothAction, before); uerr != nil {
				log.Error(uerr, "Failed to update status to Error")
				return ctrl.Result{}, uerr
			}
			return ctrl.Result{}, nil
		}

		smoothAction.Status.AppliedAt = metav1.Now().Format(time.RFC3339)
		smoothAction.Status.Errors = result.Errors

		switch {
		case result.Success:
			smoothAction.Status.State = "Applied"
			r.Recorder.Event(smoothAction, "Normal", "Applied",
				fmt.Sprintf("Successfully applied %d manifest(s)", len(result.AppliedResources)))
			log.Info("SmoothAction applied",
				"manifests", len(result.AppliedResources))
		case result.RolledBack:
			smoothAction.Status.State = "RolledBack"
			r.Recorder.Event(smoothAction, "Warning", "RolledBack",
				fmt.Sprintf("Execution failed and was rolled back: %d error(s)", len(result.Errors)))
			log.Info("SmoothAction rolled back", "errors", result.Errors)
		default:
			smoothAction.Status.State = stateError
			r.Recorder.Event(smoothAction, "Warning", "Error",
				fmt.Sprintf("Execution failed: %d error(s)", len(result.Errors)))
			log.Info("SmoothAction errored", "errors", result.Errors)
		}

		// Stage the real result alongside the plan, under the same version.
		r.queueChart(smoothAction, r.recordResult(ctx, smoothAction, stagedVersion, result))

		if err := r.saveOutcome(ctx, smoothAction, before); err != nil {
			log.Error(err, "Failed to update status after execution")
			return ctrl.Result{}, err
		}

		// Only after the outcome is saved, so that Git cannot affect it.
		return ctrl.Result{}, r.publishChart(ctx, smoothAction)
	}

	// If we get here, unknown state
	log.Info("SmoothAction in unknown state", "state", smoothAction.Status.State)
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func isFinished(state string) bool {
	switch state {
	case "Applied", "RolledBack", "Declined", stateError:
		return true
	}
	return false
}

// reportInterrupted ends an action whose execution was cut short. It is not
// retried because its patches may be partly applied.
func (r *SmoothActionReconciler) reportInterrupted(ctx context.Context, sa *smoothv1.SmoothAction) (ctrl.Result, error) {
	message := "execution was interrupted because the operator stopped; " +
		"the patches may be partly applied and were not retried"
	sa.Status.State = stateError
	sa.Status.Errors = []string{message}
	return r.updateFresh(ctx, sa, func() { r.Recorder.Event(sa, "Warning", "Interrupted", message) })
}

// updateFresh writes the status only if the action was read at its latest version,
// and calls onSaved when it was. A stale read is tried again shortly.
func (r *SmoothActionReconciler) updateFresh(ctx context.Context, sa *smoothv1.SmoothAction, onSaved func()) (ctrl.Result, error) {
	err := r.Status().Update(ctx, sa)
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err == nil {
		onSaved()
	}
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// reportUnexecutedSpec flags a finished action whose spec was edited after its
// execution started. The new spec is not executed: nobody approved it.
func (r *SmoothActionReconciler) reportUnexecutedSpec(ctx context.Context, sa *smoothv1.SmoothAction) (ctrl.Result, error) {
	if sa.Status.ObservedGeneration == 0 || sa.Status.ObservedGeneration == sa.Generation {
		return ctrl.Result{}, nil
	}
	changed := meta.SetStatusCondition(&sa.Status.Conditions, metav1.Condition{
		Type:               conditionSpecExecuted,
		Status:             metav1.ConditionFalse,
		Reason:             "SpecChanged",
		ObservedGeneration: sa.Generation,
		Message: "The spec was edited after execution started and the edit was not executed. " +
			"Create a new SmoothAction to run it.",
	})
	if !changed {
		return ctrl.Result{}, nil
	}
	return r.updateFresh(ctx, sa, func() {
		r.Recorder.Event(sa, "Warning", "SpecChanged", "The edited spec was not executed; create a new SmoothAction to run it")
	})
}

// saveOutcome stores the status of a finished execution. It patches instead of
// updating so that an edit made to the action during the run cannot discard the
// outcome, which would execute the action a second time.
func (r *SmoothActionReconciler) saveOutcome(ctx context.Context, sa, before *smoothv1.SmoothAction) error {
	return client.IgnoreNotFound(r.Status().Patch(ctx, sa, client.MergeFrom(before)))
}

// recordPlan stages the plan, if staging is enabled, and reports the outcome as
// an event. It returns the version, or "" unless the whole plan was staged, so
// that no result or chart is ever stored next to an incomplete plan.
func (r *SmoothActionReconciler) recordPlan(ctx context.Context, sa *smoothv1.SmoothAction, plan *planner.Plan) string {
	if r.Staging == nil {
		return ""
	}
	version, err := r.stagePlan(ctx, sa, plan)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to stage plan")
		r.Recorder.Event(sa, "Warning", "StagingFailed", fmt.Sprintf("Failed to stage plan: %v", err))
		return ""
	}
	r.Recorder.Event(sa, "Normal", "Staged",
		fmt.Sprintf("Staged plan at %s/%s/%s", sa.Namespace, sa.Name, version))
	return version
}

// recordResult stages the result next to the plan staged as version, plus a Helm
// chart when the version worked in the cluster. It returns the key of the staged
// chart, or "" when there is none.
func (r *SmoothActionReconciler) recordResult(ctx context.Context, sa *smoothv1.SmoothAction, version string, result *executor.ExecutionResult) string {
	if r.Staging == nil || version == "" {
		return ""
	}
	if err := retryStaging(ctx, func() error { return r.stageResult(ctx, sa, version, result) }); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to stage result")
		r.Recorder.Event(sa, "Warning", "StagingFailed", fmt.Sprintf("Failed to stage result: %v", err))
		return ""
	}
	if !result.Success {
		return ""
	}
	key, err := r.stageChart(ctx, sa, version)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to stage Helm chart")
		r.Recorder.Event(sa, "Warning", "ChartFailed", fmt.Sprintf("Failed to stage Helm chart: %v", err))
		return ""
	}
	r.Recorder.Event(sa, "Normal", "ChartStaged", fmt.Sprintf("Staged Helm chart at %s", key))
	return key
}

// queueChart marks a staged chart for publishChart. The mark is saved with the
// outcome, so a restart in between does not lose the pull request. It must run
// before the outcome is saved: saving refreshes the action, and its patches may
// then be an edit that never ran.
func (r *SmoothActionReconciler) queueChart(sa *smoothv1.SmoothAction, key string) {
	if r.Charts == nil || key == "" {
		return
	}
	if chart.HasSecret(patchYAMLs(sa)) {
		r.Recorder.Event(sa, "Warning", "ChartNotProposed", "The chart contains a Secret, so it was not pushed to Git")
		return
	}
	setChartCondition(sa, metav1.ConditionFalse, reasonPending, key)
}

// publishChart proposes a queued chart in the charts repository and records the
// branch and commit. A failure never changes the outcome of the action: it is
// reported as an event and returned, with the chart still queued, so that the
// controller tries again later. Running it twice for one chart is harmless.
func (r *SmoothActionReconciler) publishChart(ctx context.Context, sa *smoothv1.SmoothAction) error {
	queued := meta.FindStatusCondition(sa.Status.Conditions, conditionChartProposed)
	if r.Charts == nil || r.Staging == nil || queued == nil || queued.Reason != reasonPending {
		return nil
	}
	pushed, err := r.pushChart(ctx, sa, queued.Message)
	permanent := errors.Is(err, chartpr.ErrConflict) || errors.Is(err, staging.ErrNotFound)
	if err != nil && !permanent {
		if ctx.Err() == nil { // otherwise the operator is stopping
			r.Recorder.Event(sa, "Warning", "ChartNotProposed",
				fmt.Sprintf("Failed to push the chart to Git, will try again: %v", err))
		}
		return err
	}

	before := sa.DeepCopy()
	switch {
	case err != nil:
		logf.FromContext(ctx).Error(err, "Failed to propose Helm chart")
		message := fmt.Sprintf("Failed to push the chart to Git: %v", err)
		setChartCondition(sa, metav1.ConditionFalse, reasonFailed, message)
		r.Recorder.Event(sa, "Warning", "ChartNotProposed", message)
	case pushed == nil:
		message := "The charts repository already has this chart"
		setChartCondition(sa, metav1.ConditionTrue, reasonUnchanged, message)
		r.Recorder.Event(sa, "Normal", "ChartUnchanged", message)
	default:
		message := fmt.Sprintf("Pushed the chart to branch %s", pushed.Branch)
		setChartCondition(sa, metav1.ConditionTrue, reasonProposed, message)
		sa.Status.Git = smoothv1.GitInfo{Commit: pushed.Commit, Branch: pushed.Branch}
		r.Recorder.Event(sa, "Normal", "ChartProposed", message)
	}
	return r.saveOutcome(ctx, sa, before)
}

// pushChart pushes the staged chart at key. It returns nil when the charts
// repository already has it.
func (r *SmoothActionReconciler) pushChart(ctx context.Context, sa *smoothv1.SmoothAction, key string) (*chartpr.Result, error) {
	version, _, _ := strings.Cut(strings.TrimPrefix(key, sa.Namespace+"/"+sa.Name+"/"), "/")
	archive, err := r.Staging.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("reading the staged chart: %w", err)
	}
	pushed, err := r.Charts.Publish(ctx, chartpr.Change{
		Namespace: sa.Namespace, Name: sa.Name, Version: version, Archive: archive,
	})
	if errors.Is(err, chartpr.ErrNoChange) {
		return nil, nil
	}
	return pushed, err
}

func setChartCondition(sa *smoothv1.SmoothAction, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&sa.Status.Conditions, metav1.Condition{
		Type: conditionChartProposed, Status: status, Reason: reason, Message: message,
		ObservedGeneration: sa.Status.ObservedGeneration,
	})
}

func patchYAMLs(sa *smoothv1.SmoothAction) []string {
	out := make([]string, 0, len(sa.Spec.Patches))
	for _, patch := range sa.Spec.Patches {
		out = append(out, patch.YAML)
	}
	return out
}

// stagePlan writes plan.json and the raw manifests for this execution to the
// staging bucket under a fresh version (e.g. "v1") and returns that version.
func (r *SmoothActionReconciler) stagePlan(ctx context.Context, sa *smoothv1.SmoothAction, plan *planner.Plan) (string, error) {
	base := fmt.Sprintf("%s/%s/", sa.Namespace, sa.Name)
	version, err := staging.NextVersion(ctx, r.Staging, base)
	if err != nil {
		return "", err
	}
	vbase := base + version + "/"

	manifests := make([]map[string]interface{}, 0, len(plan.Manifests))
	for _, m := range plan.Manifests {
		manifests = append(manifests, map[string]interface{}{
			"kind":      m.Kind,
			"name":      m.Name,
			"namespace": m.Namespace,
			"isNew":     m.IsNew,
		})
	}
	planDoc := map[string]interface{}{
		"chatRef":    sa.Spec.ChatRef,
		"mode":       sa.Spec.Mode,
		"approvedBy": sa.Spec.Approval.ApprovedBy,
		"stagedAt":   metav1.Now().Format(time.RFC3339),
		"manifests":  manifests,
	}
	doc, err := json.MarshalIndent(planDoc, "", "  ")
	if err != nil {
		return version, err
	}
	if err := r.Staging.Put(ctx, vbase+"plan.json", doc); err != nil {
		return version, err
	}
	for i, patch := range sa.Spec.Patches {
		key := fmt.Sprintf("%smanifests/%02d-%s.yaml", vbase, i, strings.ToLower(patch.Kind))
		if err := r.Staging.Put(ctx, key, []byte(patch.YAML)); err != nil {
			return version, err
		}
	}
	return version, nil
}

// stageResult writes result.json for this execution under the given version.
func (r *SmoothActionReconciler) stageResult(ctx context.Context, sa *smoothv1.SmoothAction, version string, result *executor.ExecutionResult) error {
	vbase := fmt.Sprintf("%s/%s/%s/", sa.Namespace, sa.Name, version)
	resultDoc := map[string]interface{}{
		"success":          result.Success,
		"rolledBack":       result.RolledBack,
		"errors":           result.Errors,
		"appliedResources": result.AppliedResources,
		"finishedAt":       metav1.Now().Format(time.RFC3339),
	}
	doc, err := json.MarshalIndent(resultDoc, "", "  ")
	if err != nil {
		return err
	}
	return r.Staging.Put(ctx, vbase+"result.json", doc)
}

// stageChart compiles the applied patches into a Helm chart, stores the archive
// under the given version and returns its key.
func (r *SmoothActionReconciler) stageChart(ctx context.Context, sa *smoothv1.SmoothAction, version string) (string, error) {
	file, archive, err := chart.Compile(sa.Name, version, patchYAMLs(sa))
	if err != nil {
		return "", err
	}
	key := fmt.Sprintf("%s/%s/%s/chart/%s", sa.Namespace, sa.Name, version, file)
	return key, retryStaging(ctx, func() error { return r.Staging.Put(ctx, key, archive) })
}

// SetupWithManager sets up the controller with the Manager.
func (r *SmoothActionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&smoothv1.SmoothAction{}).
		Named("smoothaction").
		Complete(r)
}
