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
	"fmt"
	"time"

	"github.com/mbergo/smooth-operator/internal/planner"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Executor safely applies Kubernetes manifests to the cluster
type Executor struct {
	client  client.Client
	options ExecutorOptions
	watcher *RolloutWatcher
}

// NewExecutor creates a new executor
func NewExecutor(client client.Client, options ExecutorOptions) *Executor {
	return &Executor{
		client:  client,
		options: options,
		watcher: NewRolloutWatcher(client, options),
	}
}

// Execute applies a validated plan to the cluster
func (e *Executor) Execute(ctx context.Context, plan *planner.Plan) (*ExecutionResult, error) {
	log := log.FromContext(ctx)
	startTime := time.Now()

	log.Info("Starting execution",
		"manifests", len(plan.Manifests),
		"dryRunFirst", e.options.DryRunFirst,
	)

	result := &ExecutionResult{
		Success:          true,
		AppliedResources: []AppliedResource{},
		RolloutStatuses:  []RolloutStatus{},
		Errors:           []string{},
		Warnings:         []string{},
		RolledBack:       false,
	}

	// Apply each manifest
	for i, manifest := range plan.Manifests {
		log.Info("Applying manifest",
			"index", i+1,
			"kind", manifest.Kind,
			"name", manifest.Name,
			"isNew", manifest.IsNew,
		)

		applied, err := e.applyManifest(ctx, &manifest)
		if err != nil {
			errMsg := fmt.Sprintf("Failed to apply %s/%s: %v", manifest.Kind, manifest.Name, err)
			result.Errors = append(result.Errors, errMsg)
			result.Success = false
			log.Error(err, "Manifest application failed")

			// Rollback if enabled
			if e.options.EnableRollback {
				log.Info("Triggering automatic rollback due to apply failure")
				rollbackResult := e.rollback(ctx, result.AppliedResources)
				result.RolledBack = rollbackResult.Success
				result.Errors = append(result.Errors, rollbackResult.Errors...)
				result.Warnings = append(result.Warnings, fmt.Sprintf("Rolled back %d resources", rollbackResult.RolledBackCount))
			}

			break
		}

		result.AppliedResources = append(result.AppliedResources, *applied)
	}

	// If no errors, watch rollouts for Deployments
	if result.Success && len(result.AppliedResources) > 0 {
		log.Info("Watching rollouts for applied Deployments")
		
		rolloutResults, err := e.watcher.WatchRollouts(ctx, result.AppliedResources)
		if err != nil {
			log.Error(err, "Rollout watching failed")
			result.Warnings = append(result.Warnings, fmt.Sprintf("Rollout watch error: %v", err))
		}
		
		result.RolloutStatuses = rolloutResults

		// Check if any rollouts failed
		for _, rollout := range rolloutResults {
			if rollout.State == "failed" || rollout.State == "timedout" {
				result.Success = false
				result.Errors = append(result.Errors, 
					fmt.Sprintf("Rollout failed for %s: %s", rollout.DeploymentName, rollout.State))

				// Trigger rollback
				if e.options.EnableRollback {
					log.Info("Triggering automatic rollback due to rollout failure")
					rollbackResult := e.rollback(ctx, result.AppliedResources)
					result.RolledBack = rollbackResult.Success
					result.Errors = append(result.Errors, rollbackResult.Errors...)
					result.Warnings = append(result.Warnings, 
						fmt.Sprintf("Rolled back %d resources due to rollout failure", rollbackResult.RolledBackCount))
				}
				break
			}
		}
	}

	result.ExecutionTime = time.Since(startTime)

	log.Info("Execution complete",
		"success", result.Success,
		"applied", len(result.AppliedResources),
		"errors", len(result.Errors),
		"rolledBack", result.RolledBack,
		"duration", result.ExecutionTime.String(),
	)

	return result, nil
}

// applyManifest creates the resource, or updates it with server-side apply. It
// keeps the object as it was before and after, which is what a rollback needs.
func (e *Executor) applyManifest(ctx context.Context, manifest *planner.ValidatedManifest) (*AppliedResource, error) {
	log := log.FromContext(ctx)

	var before, obj *unstructured.Unstructured
	var operation string

	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		obj = manifest.Object.DeepCopy()
		before, operation = nil, "created"
		if !manifest.IsNew {
			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(obj.GroupVersionKind())
			err := e.client.Get(ctx, client.ObjectKeyFromObject(obj), current)
			if err == nil {
				before = current
			} else if !apierrors.IsNotFound(err) {
				return err
			}
		}
		if before == nil {
			return e.client.Create(ctx, obj)
		}
		operation = "updated"
		// Pinning the version guarantees that nobody changed the resource between
		// the copy above and this write.
		obj.SetResourceVersion(before.GetResourceVersion())
		return e.client.Patch(ctx, obj, client.Apply,
			client.ForceOwnership,
			client.FieldOwner("smooth-operator"))
	})
	if err != nil {
		return nil, fmt.Errorf("%s/%s was not %s: %w", manifest.Kind, manifest.Name, operation, err)
	}

	applied := &AppliedResource{
		APIVersion: obj.GetAPIVersion(),
		Kind:       manifest.Kind,
		Name:       manifest.Name,
		Namespace:  manifest.Namespace,
		Operation:  operation,
		AppliedAt:  time.Now(),
		before:     before,
		after:      obj,
	}

	log.Info("Manifest applied successfully",
		"kind", manifest.Kind,
		"name", manifest.Name,
		"operation", operation,
	)

	return applied, nil
}
