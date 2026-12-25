// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// reconcileSuspended stops an Agent with spec.suspend: its Deployment goes
// to zero replicas and stays there. It runs before anything else is looked
// at, so an agent can be stopped while a Model is missing or a policy is
// broken. The Service, evidence and spec stay for the resume.
func (r *AgentReconciler) reconcileSuspended(ctx context.Context, a *orchv1alpha1.Agent) error {
	var d appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: a.Name}, &d)
	switch {
	case apierrors.IsNotFound(err): // suspended before it ever ran
	case err != nil:
		return fmt.Errorf("get deployment: %w", err)
	case d.Labels["orch.bairavs.com/agent"] != a.Name:
		return fmt.Errorf("deployment %s/%s isn't this agent's: not scaling it", a.Namespace, a.Name)
	case d.Spec.Replicas == nil || *d.Spec.Replicas != 0:
		base := d.DeepCopy()
		zero := int32(0)
		d.Spec.Replicas = &zero
		if err := r.Patch(ctx, &d, client.MergeFrom(base)); err != nil {
			return fmt.Errorf("scale to zero: %w", err)
		}
	}

	next := suspendedStatus(a)
	if !agentStatusChanged(a.Status, next) {
		return nil
	}
	base := a.DeepCopy()
	a.Status = next
	if err := r.Status().Patch(ctx, a, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch status: %w", err)
	}
	return nil
}

// suspendedStatus is the status of a suspended Agent.
func suspendedStatus(a *orchv1alpha1.Agent) orchv1alpha1.AgentStatus {
	out := *a.Status.DeepCopy()
	out.Phase = orchv1alpha1.AgentPhaseSuspended
	out.ObservedGeneration = a.Generation
	applyAutonomyStatus(a, &out)
	msg := "stopped by spec.suspend"
	if why := a.Annotations[orchv1alpha1.AnnotationSuspendReason]; why != "" {
		msg += ": " + why
	}
	// What was true of the running Pod no longer is.
	meta.RemoveStatusCondition(&out.Conditions, "Progressing")
	meta.RemoveStatusCondition(&out.Conditions, "Degraded")
	meta.SetStatusCondition(&out.Conditions, metav1.Condition{
		Type: "Available", Status: metav1.ConditionFalse, Reason: "Suspended", Message: msg,
	})
	return out
}

// clearSuspended drops the "stopped by spec.suspend" condition on resume.
func clearSuspended(s *orchv1alpha1.AgentStatus) {
	if c := meta.FindStatusCondition(s.Conditions, "Available"); c != nil && c.Reason == "Suspended" {
		meta.RemoveStatusCondition(&s.Conditions, "Available")
	}
}
