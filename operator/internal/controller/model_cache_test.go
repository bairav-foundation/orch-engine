// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func cachedModel() *orchv1alpha1.Model {
	m := &orchv1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Name: "qwen", Namespace: "shared-models", UID: types.UID("u1")}}
	m.Spec.Repo, m.Spec.File, m.Spec.Revision = "Qwen/Qwen2.5-0.5B-Instruct-GGUF", "model.gguf", "abc123"
	m.Spec.Cache = &orchv1alpha1.ModelCacheSpec{Size: "20Gi"}
	return m
}

func TestModelCacheInPod(t *testing.T) {
	r := &ModelReconciler{}
	m := cachedModel()
	d := r.buildDeployment(m)
	withModelCache(d, m)
	pod := d.Spec.Template.Spec
	if v := pod.Volumes[0]; v.EmptyDir != nil || v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "qwen-models" {
		t.Fatalf("volume: %+v", v)
	}
	env := envMap(pod.Containers[0])
	if got := env["BAIRAV_MODELS_DIR"].Value; got != "/models/Qwen--Qwen2.5-0.5B-Instruct-GGUF@abc123" {
		t.Errorf("each repo and revision needs its own directory: %q", got)
	}
	if env["BAIRAV_CACHE_KEEP_LAST"].Value != "1" {
		t.Error("surge: the model being served must not be deleted")
	}
	if pod.SecurityContext == nil || pod.SecurityContext.FSGroup == nil || *pod.SecurityContext.FSGroup != servingUID {
		t.Error("the serving user can't write to a new volume without fsGroup")
	}
	if a := pod.Affinity; a == nil || a.PodAffinity == nil ||
		a.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchLabels["orch.bairavs.com/model"] != "qwen" {
		t.Error("surge on a ReadWriteOnce volume: the new Pod must start on the old one's node")
	}

	m.Spec.UpgradeStrategy = orchv1alpha1.ModelUpgradeRecreate
	d = r.buildDeployment(m)
	withModelCache(d, m)
	if d.Spec.Template.Spec.Affinity != nil || envMap(d.Spec.Template.Spec.Containers[0])["BAIRAV_CACHE_KEEP_LAST"].Value != "" {
		t.Error("recreate: any node, and the old model may be deleted")
	}

	m.Spec.UpgradeStrategy, m.Spec.Cache.AccessMode = "", "ReadWriteMany"
	d = r.buildDeployment(m)
	withModelCache(d, m)
	if d.Spec.Template.Spec.Affinity != nil {
		t.Error("ReadWriteMany: any node")
	}

	// Without spec.cache nothing changes, so existing Models don't restart.
	m.Spec.Cache = nil
	d = r.buildDeployment(m)
	withModelCache(d, m)
	if d.Spec.Template.Spec.Volumes[0].EmptyDir == nil || d.Spec.Template.Spec.SecurityContext != nil {
		t.Error("no cache: the Pod must stay as it was")
	}
}

func TestModelCacheVLLM(t *testing.T) {
	m := cachedModel()
	m.Spec.Backend, m.Spec.File = orchv1alpha1.ModelBackendVLLM, ""
	d := (&ModelReconciler{}).buildDeployment(m)
	withModelCache(d, m)
	if d.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim == nil || envMap(d.Spec.Template.Spec.Containers[0])["HF_HOME"].Value != "/models/hf" {
		t.Error("vLLM keeps its own cache layout on the volume")
	}
	if d.Spec.Template.Spec.Volumes[1].EmptyDir == nil {
		t.Error("/dev/shm stays in memory")
	}
}

func TestCacheDir(t *testing.T) {
	a, b := cacheDir("a/model", ""), cacheDir("b/model", "")
	if a == b || a != "/models/a--model@main" {
		t.Errorf("%q %q", a, b)
	}
	if got := cacheDir("..", "../../etc"); strings.Count(got, "/") != 2 {
		t.Errorf("a repo name must not leave the volume: %q", got)
	}
}

func TestValidateCache(t *testing.T) {
	m := cachedModel()
	if p := validateModel(m); p != "" {
		t.Errorf("valid: %q", p)
	}
	for _, s := range []string{"", "lots", "-1Gi", "0"} {
		m.Spec.Cache.Size = s
		if validateModel(m) == "" {
			t.Errorf("size %q must be refused", s)
		}
	}
}

// oneClaim is an API server that knows about a single claim.
type oneClaim struct {
	client.Client
	pvc    *corev1.PersistentVolumeClaim
	noGrow bool
}

func (o *oneClaim) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if o.pvc == nil || o.pvc.Name != key.Name || o.pvc.Namespace != key.Namespace {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, key.Name)
	}
	o.pvc.DeepCopyInto(obj.(*corev1.PersistentVolumeClaim))
	return nil
}

func (o *oneClaim) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	o.pvc = obj.(*corev1.PersistentVolumeClaim).DeepCopy()
	return nil
}

func (o *oneClaim) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	if o.noGrow {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, obj.GetName(), nil)
	}
	o.pvc = obj.(*corev1.PersistentVolumeClaim).DeepCopy()
	return nil
}

func TestApplyCache(t *testing.T) {
	s := runtime.NewScheme()
	if err := orchv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	m := cachedModel()
	api := &oneClaim{}
	r := &ModelReconciler{Client: api, Scheme: s}

	cond, problem, err := r.applyCache(ctx, m)
	if err != nil || problem != "" || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, "StorageClass") {
		t.Fatalf("create: %+v %q %v", cond, problem, err)
	}
	if p := api.pvc; p.Name != "qwen-models" || !metav1.IsControlledBy(p, m) || p.Spec.AccessModes[0] != corev1.ReadWriteOnce || p.Spec.StorageClassName != nil {
		t.Fatalf("claim: %+v", p)
	}
	api.pvc.Status.Phase = corev1.ClaimBound
	if cond, _, err = r.applyCache(ctx, m); err != nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("bound: %+v %v", cond, err)
	}

	m.Spec.Cache.Size = "40Gi"
	if _, problem, err = r.applyCache(ctx, m); err != nil || problem != "" {
		t.Fatal(problem, err)
	}
	if q := api.pvc.Spec.Resources.Requests[corev1.ResourceStorage]; q.String() != "40Gi" {
		t.Errorf("grow: %s", q.String())
	}
	api.noGrow, m.Spec.Cache.Size = true, "80Gi"
	if cond, problem, err = r.applyCache(ctx, m); err != nil || problem != "" || !strings.Contains(cond.Message, "stays at 40Gi") {
		t.Errorf("a StorageClass that can't grow must not stop the Model: %+v %q %v", cond, problem, err)
	}
	m.Spec.Cache.Size = "10Gi"
	if cond, _, err = r.applyCache(ctx, m); err != nil || !strings.Contains(cond.Message, "can't shrink") {
		t.Errorf("shrink: %+v %v", cond, err)
	}

	other := cachedModel()
	other.UID = "someone-else"
	if _, problem, err = r.applyCache(ctx, other); err != nil || !strings.Contains(problem, "isn't this Model's") {
		t.Errorf("a claim that isn't ours must not be used: %q %v", problem, err)
	}
	m.Spec.Cache = nil
	if cond, problem, err = r.applyCache(ctx, m); cond != nil || problem != "" || err != nil {
		t.Error("no cache: nothing to do")
	}
}
