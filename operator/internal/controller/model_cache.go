// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

// spec.cache: a volume for the weights, so a Pod that restarts or moves
// doesn't download them again and starts even when Hugging Face can't be
// reached. Without it the weights live in an emptyDir, as before.

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;patch

// modelsDir is where the weights volume is mounted.
const modelsDir = "/models"

// ModelCacheClaimName is the PersistentVolumeClaim of a Model's cache.
func ModelCacheClaimName(model string) string { return model + "-models" }

// hasCache: a cloud model has no weights. A Model that was upgraded from a
// local model to a cloud one keeps spec.cache and its volume, for a rollback.
func hasCache(m *orchv1alpha1.Model) bool { return m.Spec.Cache != nil && !m.Spec.IsCloud() }

func validateCache(m *orchv1alpha1.Model) string {
	c := m.Spec.Cache
	if !hasCache(m) {
		return ""
	}
	if q, err := resource.ParseQuantity(c.Size); err != nil || q.Sign() <= 0 {
		return fmt.Sprintf("spec.cache.size %q isn't a size (try 20Gi)", c.Size)
	}
	return ""
}

// cacheDir gives every repo and revision a directory of its own. Two repos
// can both have a model.gguf, and on a volume that outlives the Pod the wrong
// one would be found there and served.
func cacheDir(repo, revision string) string {
	if revision == "" {
		revision = "main"
	}
	flat := strings.NewReplacer("/", "--")
	return modelsDir + "/" + flat.Replace(repo) + "@" + flat.Replace(revision)
}

// withModelCache moves the weights from the emptyDir to the Model's volume.
func withModelCache(d *appsv1.Deployment, m *orchv1alpha1.Model) {
	c := m.Spec.Cache
	pod := &d.Spec.Template.Spec
	if !hasCache(m) || len(pod.Containers) == 0 {
		return
	}
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == "models" {
			pod.Volumes[i].VolumeSource = corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ModelCacheClaimName(m.Name)},
			}
		}
	}
	surge := m.Spec.UpgradeStrategy != orchv1alpha1.ModelUpgradeRecreate
	if !isVLLM(m) { // vLLM: HF_HOME on the volume already keeps repos and revisions apart
		srv := &pod.Containers[0]
		setEnv(srv, "BAIRAV_MODELS_DIR", cacheDir(m.Spec.Repo, m.Spec.Revision))
		setEnv(srv, "BAIRAV_CACHE_ROOT", modelsDir) // lets the entrypoint make room
		if surge {
			setEnv(srv, "BAIRAV_CACHE_KEEP_LAST", "1") // the old Pod still serves it
		}
	}
	// A new volume belongs to root; the serving image runs as its own user.
	gid, once := servingUID, corev1.FSGroupChangeOnRootMismatch
	if pod.SecurityContext == nil {
		pod.SecurityContext = &corev1.PodSecurityContext{}
	}
	pod.SecurityContext.FSGroup = &gid
	pod.SecurityContext.FSGroupChangePolicy = &once

	// ReadWriteOnce means one node. In a surge upgrade both Pods mount the
	// volume, so the new one has to land next to the old one; anywhere else
	// it would wait for a volume that isn't released until it's Ready. The
	// first Pod may go anywhere: a Pod that matches its own rule satisfies it.
	if surge && cacheAccessMode(c) == corev1.ReadWriteOnce {
		pod.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   corev1.LabelHostname,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"orch.bairavs.com/model": m.Name}},
			}},
		}}
	}
}

func cacheAccessMode(c *orchv1alpha1.ModelCacheSpec) corev1.PersistentVolumeAccessMode {
	if c.AccessMode != "" {
		return corev1.PersistentVolumeAccessMode(c.AccessMode)
	}
	return corev1.ReadWriteOnce
}

func buildCacheClaim(m *orchv1alpha1.Model) *corev1.PersistentVolumeClaim {
	c := m.Spec.Cache
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: ModelCacheClaimName(m.Name), Namespace: m.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "bairav-serving",
				"app.kubernetes.io/instance":   m.Name,
				"app.kubernetes.io/managed-by": "bairav-operator",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{cacheAccessMode(c)},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(c.Size)}, // validated
			},
		},
	}
	if c.StorageClassName != "" {
		class := c.StorageClassName
		pvc.Spec.StorageClassName = &class
	}
	return pvc
}

// applyCache creates the claim, or grows it. It returns the condition to
// show, and problem when the Model can't be deployed as asked. The claim is
// owned by the Model, so it goes when the Model goes, and only then: the
// operator has no right to delete volumes.
func (r *ModelReconciler) applyCache(ctx context.Context, m *orchv1alpha1.Model) (cond *metav1.Condition, problem string, err error) {
	if !hasCache(m) {
		return nil, "", nil
	}
	want := buildCacheClaim(m)
	if err := ctrl.SetControllerReference(m, want, r.Scheme); err != nil {
		return nil, "", fmt.Errorf("set cache owner: %w", err)
	}
	var have corev1.PersistentVolumeClaim
	err = r.Get(ctx, client.ObjectKeyFromObject(want), &have)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, want); err != nil {
			return nil, "", fmt.Errorf("create cache volume: %w", err)
		}
		return cacheCondition(want, ""), "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get cache volume: %w", err)
	}
	if !metav1.IsControlledBy(&have, m) {
		return nil, fmt.Sprintf("PersistentVolumeClaim %s already exists and isn't this Model's; rename the Model or remove the claim", have.Name), nil
	}

	note := ""
	size, now := want.Spec.Resources.Requests[corev1.ResourceStorage], have.Spec.Resources.Requests[corev1.ResourceStorage]
	switch size.Cmp(now) {
	case 1:
		base := have.DeepCopy()
		have.Spec.Resources.Requests[corev1.ResourceStorage] = size
		if err := r.Patch(ctx, &have, client.MergeFrom(base)); err != nil {
			if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
				return nil, "", fmt.Errorf("grow cache volume: %w", err)
			}
			have = *base
			note = fmt.Sprintf("it stays at %s: its StorageClass doesn't allow growing it", now.String())
		}
	case -1:
		note = fmt.Sprintf("it stays at %s: a volume can't shrink", now.String())
	}
	if c := m.Spec.Cache.StorageClassName; c != "" && have.Spec.StorageClassName != nil && *have.Spec.StorageClassName != c {
		note = fmt.Sprintf("it stays on StorageClass %s: that can't change", *have.Spec.StorageClassName)
	}
	return cacheCondition(&have, note), "", nil
}

func cacheCondition(pvc *corev1.PersistentVolumeClaim, note string) *metav1.Condition {
	c := &metav1.Condition{Type: "CacheReady", Status: metav1.ConditionTrue, Reason: "VolumeBound",
		Message: fmt.Sprintf("weights are kept on PersistentVolumeClaim %s", pvc.Name)}
	if pvc.Status.Phase != corev1.ClaimBound {
		c.Status, c.Reason = metav1.ConditionFalse, "VolumePending"
		c.Message = fmt.Sprintf("PersistentVolumeClaim %s isn't bound yet; if it stays that way, the cluster may have no default StorageClass (set spec.cache.storageClassName): kubectl describe pvc %s -n %s",
			pvc.Name, pvc.Name, pvc.Namespace)
	}
	if note != "" {
		c.Message += "; " + note
	}
	return c
}

// setCacheCondition shows the cache on the status, or removes it.
func setCacheCondition(conds *[]metav1.Condition, c *metav1.Condition) {
	if c == nil {
		meta.RemoveStatusCondition(conds, "CacheReady")
		return
	}
	meta.SetStatusCondition(conds, *c)
}
