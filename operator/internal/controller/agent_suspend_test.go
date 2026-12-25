// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// suspendClient holds one Deployment and records what was patched.
type suspendClient struct {
	client.Client
	deploy *appsv1.Deployment
	scaled int
	status []orchv1alpha1.AgentStatus
}

func (c *suspendClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if d, ok := obj.(*appsv1.Deployment); ok && c.deploy != nil && key.Name == c.deploy.Name {
		*d = *c.deploy.DeepCopy()
		return nil
	}
	return (&stubClient{}).Get(context.Background(), key, obj)
}

func (c *suspendClient) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	c.deploy = obj.(*appsv1.Deployment).DeepCopy()
	c.scaled++
	return nil
}

func (c *suspendClient) Status() client.SubResourceWriter { return suspendStatus{c: c} }

type suspendStatus struct {
	client.SubResourceWriter
	c *suspendClient
}

func (s suspendStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	s.c.status = append(s.c.status, obj.(*orchv1alpha1.Agent).Status)
	return nil
}

func TestReconcileSuspended(t *testing.T) {
	ctx := context.Background()
	one := int32(1)
	a := agentWith(orchv1alpha1.AutonomyL0, nil)
	a.Spec.Suspend = true
	a.Annotations = map[string]string{orchv1alpha1.AnnotationSuspendReason: "incident 12"}
	a.Status.Phase = orchv1alpha1.AgentPhaseReady
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: "Degraded", Status: metav1.ConditionTrue, Reason: "DependencyRemoved"})
	c := &suspendClient{deploy: &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: a.Name, Namespace: a.Namespace, Labels: map[string]string{"orch.bairavs.com/agent": a.Name}},
		Spec:       appsv1.DeploymentSpec{Replicas: &one},
	}}
	r := &AgentReconciler{Client: c}

	if err := r.reconcileSuspended(ctx, a); err != nil {
		t.Fatal(err)
	}
	if c.scaled != 1 || *c.deploy.Spec.Replicas != 0 {
		t.Fatalf("not scaled to zero: %d patches, replicas %d", c.scaled, *c.deploy.Spec.Replicas)
	}
	if a.Status.Phase != orchv1alpha1.AgentPhaseSuspended {
		t.Errorf("phase = %s", a.Status.Phase)
	}
	if cond := meta.FindStatusCondition(a.Status.Conditions, "Available"); cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, "incident 12") {
		t.Errorf("Available = %+v, want False with the reason", cond)
	}
	if meta.FindStatusCondition(a.Status.Conditions, "Degraded") != nil {
		t.Error("Degraded should be cleared")
	}

	// Nothing left to do: no more writes.
	if err := r.reconcileSuspended(ctx, a); err != nil {
		t.Fatal(err)
	}
	if c.scaled != 1 || len(c.status) != 1 {
		t.Errorf("%d scale and %d status patches, want 1 and 1", c.scaled, len(c.status))
	}

	// Resumed: "stopped by" no longer describes it.
	clearSuspended(&a.Status)
	if meta.FindStatusCondition(a.Status.Conditions, "Available") != nil {
		t.Error("the suspended condition should go on resume")
	}
}

func TestReconcileSuspended_NotOurDeployment(t *testing.T) {
	one := int32(1)
	a := agentWith(orchv1alpha1.AutonomyL0, nil)
	a.Spec.Suspend = true
	c := &suspendClient{deploy: &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: a.Name, Namespace: a.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: &one},
	}}
	if err := (&AgentReconciler{Client: c}).reconcileSuspended(context.Background(), a); err == nil || c.scaled != 0 {
		t.Errorf("someone else's Deployment was scaled (err %v)", err)
	}

	c = &suspendClient{} // never deployed
	if err := (&AgentReconciler{Client: c}).reconcileSuspended(context.Background(), a); err != nil || a.Status.Phase != orchv1alpha1.AgentPhaseSuspended {
		t.Errorf("suspended before it ran: err %v, phase %s", err, a.Status.Phase)
	}
}
