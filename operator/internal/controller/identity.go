// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

// Per-agent identity: spec.agentsOnly on a Model or Skill.
//
// The agent gets a ServiceAccount of its own. The kubelet projects a token
// for it into each guard container (never the agent's), made out to one Model
// or Skill and replaced every hour. The proxy in front of the Model or Skill
// checks it with the cluster's public keys, which the operator copies into a
// ConfigMap with the namespaces that may call.
//
// Kubernetes signs, the kubelet delivers and rotates, and the operator still
// never sees a credential. The account has no rights, so its token is worth
// nothing anywhere else.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:urls=/openid/v1/jwks;/.well-known/openid-configuration,verbs=get

const (
	identityVolume = "identity-"
	identityDir    = "/var/run/bairav/identity"
	callersVolume  = "callers"
	callersDir     = "/etc/bairav/callers"
	callersKey     = "callers.json"
	identityLife   = int64(3600) // seconds; the kubelet replaces it at 80%
	// keysEvery is how often the cluster's public keys are read again.
	keysEvery = 5 * time.Minute
)

// AgentAccountName is the ServiceAccount of an agent. The proxies read the
// agent's name from it (cli/internal/dlp/identity.go).
func AgentAccountName(agent string) string { return "bairav-agent-" + agent }

// identityAudience makes a token good for one Model or Skill only, so a Skill
// can't use what it's shown to call another one in the agent's name.
func identityAudience(kind orchv1alpha1.AccessGrantKind, namespace, name string) string {
	return "bairav:" + strings.ToLower(string(kind)) + ":" + namespace + "/" + name
}

// ClusterKeys reads the public keys the API server signs ServiceAccount
// tokens with.
type ClusterKeys struct {
	// Fetch GETs a path from the API server.
	Fetch func(ctx context.Context, path string) ([]byte, error)

	mu     sync.Mutex
	at     time.Time
	issuer string
	keys   json.RawMessage
}

// NewClusterKeys uses the operator's own connection to the API server.
func NewClusterKeys(cfg *rest.Config) (*ClusterKeys, error) {
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSuffix(cfg.Host, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	return &ClusterKeys{Fetch: func(ctx context.Context, path string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("GET %s: %s", path, resp.Status)
		}
		return b, err
	}}, nil
}

// get returns the issuer and the keys, at most keysEvery old. When the API
// server can't be asked, the ones from last time still do.
func (k *ClusterKeys) get(ctx context.Context) (string, json.RawMessage, error) {
	if k == nil || k.Fetch == nil {
		return "", nil, errors.New("the operator has no access to the cluster's signing keys")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys != nil && time.Since(k.at) < keysEvery {
		return k.issuer, k.keys, nil
	}
	issuer, keys, err := k.read(ctx)
	if err != nil {
		if k.keys != nil {
			return k.issuer, k.keys, nil
		}
		return "", nil, fmt.Errorf("read the cluster's signing keys: %w", err)
	}
	k.issuer, k.keys, k.at = issuer, keys, time.Now()
	return issuer, keys, nil
}

func (k *ClusterKeys) read(ctx context.Context) (string, json.RawMessage, error) {
	b, err := k.Fetch(ctx, "/.well-known/openid-configuration")
	if err != nil {
		return "", nil, err
	}
	var conf struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(b, &conf); err != nil || conf.Issuer == "" {
		return "", nil, errors.New("no issuer in /.well-known/openid-configuration")
	}
	if b, err = k.Fetch(ctx, "/openid/v1/jwks"); err != nil {
		return "", nil, err
	}
	var set struct {
		Keys json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil || len(set.Keys) < 3 {
		return "", nil, errors.New("no keys in /openid/v1/jwks")
	}
	return conf.Issuer, set.Keys, nil
}

// callersOf is a Model's or Skill's callers file: who may call, and how to
// check it. The fields mirror callersFile in cli/internal/dlp/identity.go.
func callersOf(ctx context.Context, c client.Client, keys *ClusterKeys, kind orchv1alpha1.AccessGrantKind, namespace, name string) (string, error) {
	issuer, jwks, err := keys.get(ctx)
	if err != nil {
		return "", err
	}
	namespaces := []string{namespace}
	var grants orchv1alpha1.AccessGrantList
	if err := c.List(ctx, &grants, client.InNamespace(namespace)); err != nil {
		return "", fmt.Errorf("list accessgrants: %w", err)
	}
	for i := range grants.Items {
		for _, f := range grants.Items[i].Spec.From {
			if grants.Items[i].Allows(f.Namespace, kind, name) && !slices.Contains(namespaces, f.Namespace) {
				namespaces = append(namespaces, f.Namespace)
			}
		}
	}
	// A suspended agent has no Pod, but a token copied from it would work for
	// up to an hour. Not after this.
	suspended := []string{}
	var agents orchv1alpha1.AgentList
	if err := c.List(ctx, &agents); err != nil {
		return "", fmt.Errorf("list agents: %w", err)
	}
	for _, a := range agents.Items {
		refs := a.Spec.ModelRefs
		if kind == orchv1alpha1.AccessGrantKindSkill {
			refs = a.Spec.SkillRefs
		}
		if a.Spec.Suspend && refTargets(a, refs, namespace, name) {
			suspended = append(suspended, a.Namespace+"/"+a.Name)
		}
	}
	sort.Strings(namespaces)
	sort.Strings(suspended)
	b, err := json.Marshal(map[string]any{
		"issuer": issuer, "audience": identityAudience(kind, namespace, name),
		"namespaces": namespaces, "suspended": suspended, "keys": jwks,
	})
	return string(b), err
}

// agentsOnlyCondition is on the status of a Model or Skill with agentsOnly.
const agentsOnlyCondition = "AgentsOnly"

func setAgentsOnly(conds *[]metav1.Condition, on bool) {
	if !on {
		meta.RemoveStatusCondition(conds, agentsOnlyCondition)
		return
	}
	meta.SetStatusCondition(conds, metav1.Condition{Type: agentsOnlyCondition, Status: metav1.ConditionTrue, Reason: "IdentityChecked",
		Message: "every caller has to prove which agent it is, with a token the cluster signed"})
}

func callersConfigMapName(kind orchv1alpha1.AccessGrantKind, name string) string {
	return "bairav-" + strings.ToLower(string(kind)) + "-" + name + "-callers"
}

// applyCallers writes the callers file of an agentsOnly Model or Skill. The
// proxy reads it again when it changes: no restart.
func applyCallers(ctx context.Context, c client.Client, scheme *runtime.Scheme, keys *ClusterKeys, owner client.Object, kind orchv1alpha1.AccessGrantKind) error {
	file, err := callersOf(ctx, c, keys, kind, owner.GetNamespace(), owner.GetName())
	if err != nil {
		return err
	}
	want := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: callersConfigMapName(kind, owner.GetName()), Namespace: owner.GetNamespace(),
			Labels: map[string]string{"app.kubernetes.io/managed-by": "bairav-operator"}},
		Data: map[string]string{callersKey: file},
	}
	if err := ctrl.SetControllerReference(owner, want, scheme); err != nil {
		return fmt.Errorf("set callers owner: %w", err)
	}
	var have corev1.ConfigMap
	err = c.Get(ctx, client.ObjectKeyFromObject(want), &have)
	if apierrors.IsNotFound(err) {
		return c.Create(ctx, want)
	}
	if err != nil {
		return fmt.Errorf("get callers: %w", err)
	}
	if !metav1.IsControlledBy(&have, owner) {
		return fmt.Errorf("ConfigMap %s already exists and isn't ours: remove it", have.Name)
	}
	if reflect.DeepEqual(have.Data, want.Data) {
		return nil
	}
	have.Data = want.Data
	return c.Update(ctx, &have)
}

// withCallers makes the named proxy container check its callers' identity.
func withCallers(pod *corev1.PodSpec, container string, kind orchv1alpha1.AccessGrantKind, name string) {
	for i := range pod.Containers {
		c := &pod.Containers[i]
		if c.Name != container {
			continue
		}
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_CALLERS_FILE", Value: callersDir + "/" + callersKey})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: callersVolume, MountPath: callersDir, ReadOnly: true})
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: callersVolume, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: callersConfigMapName(kind, name)}},
		}})
		return
	}
}

// withIdentity gives one guard container the agent's token for one Model or
// Skill. n numbers the volume: names of Models and Skills can clash.
func withIdentity(pod *corev1.PodSpec, a *orchv1alpha1.Agent, container, audience string, n int) {
	for i := range pod.Containers {
		c := &pod.Containers[i]
		if c.Name != container {
			continue
		}
		vol, life := fmt.Sprintf("%s%d", identityVolume, n), identityLife
		pod.ServiceAccountName = AgentAccountName(a.Name)
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_IDENTITY_FILE", Value: identityDir + "/token"})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: vol, MountPath: identityDir, ReadOnly: true})
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: vol, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience: audience, ExpirationSeconds: &life, Path: "token",
			}}},
		}}})
		return
	}
}

// addIdentities is withIdentity for every agentsOnly Model and Skill an agent
// uses. Without one the Pod stays as it was, on the default account.
func addIdentities(pod *corev1.PodSpec, a *orchv1alpha1.Agent, deps *resolvedWithFlag) {
	n := 0
	for _, m := range deps.models {
		if m.audience != "" && deps.dlp != nil {
			withIdentity(pod, a, dlpContainerName(m.name), m.audience, n)
			n++
		}
	}
	for _, s := range deps.skills {
		if s.audience != "" {
			withIdentity(pod, a, dlpContainerName("tools-"+s.name), s.audience, n)
			n++
		}
	}
}

func needsIdentity(deps *resolvedWithFlag) bool {
	return slices.ContainsFunc(deps.models, func(m resolvedModel) bool { return m.audience != "" }) ||
		slices.ContainsFunc(deps.skills, func(s resolvedSkill) bool { return s.audience != "" })
}

// applyAgentAccount makes the agent's ServiceAccount. Pods used the
// namespace's default account until now, which may be how they get to pull
// from a private registry, so its imagePullSecrets come along.
func (r *AgentReconciler) applyAgentAccount(ctx context.Context, a *orchv1alpha1.Agent) error {
	var def corev1.ServiceAccount
	if err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: "default"}, &def); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get default serviceaccount: %w", err)
	}
	want := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: AgentAccountName(a.Name), Namespace: a.Namespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "bairav-operator", "orch.bairavs.com/agent": a.Name}},
		ImagePullSecrets:             def.ImagePullSecrets,
		AutomountServiceAccountToken: noServiceAccountToken(),
	}
	if err := ctrl.SetControllerReference(a, want, r.Scheme); err != nil {
		return fmt.Errorf("set serviceaccount owner: %w", err)
	}
	var have corev1.ServiceAccount
	err := r.Get(ctx, client.ObjectKeyFromObject(want), &have)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, want)
	}
	if err != nil {
		return fmt.Errorf("get serviceaccount: %w", err)
	}
	// Someone else's account may have rights. An agent must not end up with them.
	if !metav1.IsControlledBy(&have, a) {
		return fmt.Errorf("ServiceAccount %s already exists and isn't this agent's: remove it", have.Name)
	}
	if reflect.DeepEqual(have.ImagePullSecrets, want.ImagePullSecrets) {
		return nil
	}
	base := have.DeepCopy()
	have.ImagePullSecrets = want.ImagePullSecrets
	return r.Patch(ctx, &have, client.MergeFrom(base))
}

// callersChanged finds the agentsOnly Models or Skills whose callers file may
// have changed: with an agent, the ones it uses (it may have been suspended or
// resumed); with a grant, the ones in its namespace.
func callersChanged(obj client.Object, kind orchv1alpha1.AccessGrantKind, agentsOnly func(namespace string) []string) []reconcile.Request {
	var out []reconcile.Request
	add := func(ns, name string) {
		if slices.Contains(agentsOnly(ns), name) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		}
	}
	switch o := obj.(type) {
	case *orchv1alpha1.Agent:
		refs := o.Spec.ModelRefs
		if kind == orchv1alpha1.AccessGrantKindSkill {
			refs = o.Spec.SkillRefs
		}
		for _, ref := range refs {
			add(refNamespace(o, ref), ref.Name)
		}
	case *orchv1alpha1.AccessGrant:
		for _, name := range agentsOnly(o.Namespace) {
			add(o.Namespace, name)
		}
	}
	return out
}

func (r *SkillReconciler) skillsForCallers(ctx context.Context, obj client.Object) []reconcile.Request {
	return callersChanged(obj, orchv1alpha1.AccessGrantKindSkill, func(ns string) (names []string) {
		var l orchv1alpha1.SkillList
		if r.List(ctx, &l, client.InNamespace(ns)) != nil {
			return nil // the regular requeue catches up
		}
		for _, s := range l.Items {
			if s.Spec.AgentsOnly {
				names = append(names, s.Name)
			}
		}
		return names
	})
}

func (r *ModelReconciler) modelsForCallers(ctx context.Context, obj client.Object) []reconcile.Request {
	return callersChanged(obj, orchv1alpha1.AccessGrantKindModel, func(ns string) (names []string) {
		var l orchv1alpha1.ModelList
		if r.List(ctx, &l, client.InNamespace(ns)) != nil {
			return nil
		}
		for _, m := range l.Items {
			if m.Spec.AgentsOnly {
				names = append(names, m.Name)
			}
		}
		return names
	})
}
