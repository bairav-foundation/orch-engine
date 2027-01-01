// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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

// memAPI is an API server in a map, for what these tests need.
type memAPI struct {
	client.Client
	objs map[string]client.Object
}

func newMemAPI(objs ...client.Object) *memAPI {
	m := &memAPI{objs: map[string]client.Object{}}
	for _, o := range objs {
		m.put(o)
	}
	return m
}

func memKey(o client.Object, ns, name string) string { return fmt.Sprintf("%T %s/%s", o, ns, name) }

func (m *memAPI) put(o client.Object) {
	m.objs[memKey(o, o.GetNamespace(), o.GetName())] = o.DeepCopyObject().(client.Object)
}

func (m *memAPI) Get(_ context.Context, key client.ObjectKey, o client.Object, _ ...client.GetOption) error {
	have, ok := m.objs[memKey(o, key.Namespace, key.Name)]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: fmt.Sprintf("%T", o)}, key.Name)
	}
	reflect.ValueOf(o).Elem().Set(reflect.ValueOf(have.DeepCopyObject()).Elem())
	return nil
}

func (m *memAPI) List(_ context.Context, l client.ObjectList, opts ...client.ListOption) error {
	var o client.ListOptions
	for _, f := range opts {
		f.ApplyToList(&o)
	}
	for _, have := range m.objs {
		if o.Namespace != "" && have.GetNamespace() != o.Namespace {
			continue
		}
		switch h := have.(type) {
		case *orchv1alpha1.Agent:
			if l, ok := l.(*orchv1alpha1.AgentList); ok {
				l.Items = append(l.Items, *h)
			}
		case *orchv1alpha1.AccessGrant:
			if l, ok := l.(*orchv1alpha1.AccessGrantList); ok {
				l.Items = append(l.Items, *h)
			}
		case *orchv1alpha1.Skill:
			if l, ok := l.(*orchv1alpha1.SkillList); ok {
				l.Items = append(l.Items, *h)
			}
		}
	}
	return nil
}

func (m *memAPI) Create(_ context.Context, o client.Object, _ ...client.CreateOption) error {
	m.put(o)
	return nil
}

func (m *memAPI) Update(_ context.Context, o client.Object, _ ...client.UpdateOption) error {
	m.put(o)
	return nil
}

func (m *memAPI) Patch(_ context.Context, o client.Object, _ client.Patch, _ ...client.PatchOption) error {
	m.put(o)
	return nil
}

func identityScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := orchv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func fakeKeys() *ClusterKeys {
	return &ClusterKeys{Fetch: func(_ context.Context, path string) ([]byte, error) {
		if path == "/openid/v1/jwks" {
			return []byte(`{"keys":[{"kty":"RSA","kid":"k1","n":"abc","e":"AQAB"}]}`), nil
		}
		return []byte(`{"issuer":"https://kubernetes.default.svc.cluster.local"}`), nil
	}}
}

func identityAgent(ns, name string, suspended bool) *orchv1alpha1.Agent {
	a := &orchv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID(ns + "-" + name)}}
	a.Spec.SkillRefs = []orchv1alpha1.LocalObjectReference{{Name: "crm", Namespace: "tools"}}
	a.Spec.Suspend = suspended
	return a
}

// Who may call: the Skill's own namespace, the ones with a grant for this
// Skill, and nobody who's suspended.
func TestApplyCallers(t *testing.T) {
	ctx := context.Background()
	s := &orchv1alpha1.Skill{ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "tools", UID: "skill-1"}}
	s.Spec.AgentsOnly = true
	grant := func(name, from string, to orchv1alpha1.AccessGrantTo) *orchv1alpha1.AccessGrant {
		g := &orchv1alpha1.AccessGrant{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tools"}}
		g.Spec.From = []orchv1alpha1.AccessGrantFrom{{Namespace: from}}
		g.Spec.To = []orchv1alpha1.AccessGrantTo{to}
		return g
	}
	api := newMemAPI(s,
		grant("a", "support", orchv1alpha1.AccessGrantTo{Kind: orchv1alpha1.AccessGrantKindSkill, Name: "crm"}),
		grant("b", "other", orchv1alpha1.AccessGrantTo{Kind: orchv1alpha1.AccessGrantKindSkill, Name: "bank"}),
		grant("c", "models", orchv1alpha1.AccessGrantTo{Kind: orchv1alpha1.AccessGrantKindModel}),
		identityAgent("support", "bot", false), identityAgent("support", "stopped", true))
	scheme := identityScheme(t)

	read := func() map[string]any {
		t.Helper()
		if err := applyCallers(ctx, api, scheme, fakeKeys(), s, orchv1alpha1.AccessGrantKindSkill); err != nil {
			t.Fatal(err)
		}
		var cm corev1.ConfigMap
		if err := api.Get(ctx, client.ObjectKey{Namespace: "tools", Name: "bairav-skill-crm-callers"}, &cm); err != nil {
			t.Fatal(err)
		}
		if !metav1.IsControlledBy(&cm, s) {
			t.Fatal("the callers file goes when the Skill goes")
		}
		var f map[string]any
		if err := json.Unmarshal([]byte(cm.Data["callers.json"]), &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := read()
	if f["issuer"] != "https://kubernetes.default.svc.cluster.local" || f["audience"] != "bairav:skill:tools/crm" {
		t.Errorf("%v", f)
	}
	if got := fmt.Sprint(f["namespaces"]); got != "[support tools]" {
		t.Errorf("namespaces: %s", got)
	}
	if got := fmt.Sprint(f["suspended"]); got != "[support/stopped]" {
		t.Errorf("suspended: %s", got)
	}
	if keys, _ := f["keys"].([]any); len(keys) != 1 {
		t.Errorf("keys: %v", f["keys"])
	}
	// The grant goes, and with it the namespace.
	delete(api.objs, memKey(&orchv1alpha1.AccessGrant{}, "tools", "a"))
	if got := fmt.Sprint(read()["namespaces"]); got != "[tools]" {
		t.Errorf("after revoke: %s", got)
	}

	// No keys, no file: the Skill isn't deployed without its check.
	if err := applyCallers(ctx, newMemAPI(s), scheme, nil, s, orchv1alpha1.AccessGrantKindSkill); err == nil {
		t.Error("no keys must be an error")
	}
	other := s.DeepCopy()
	other.UID = "someone-else"
	if err := applyCallers(ctx, api, scheme, fakeKeys(), other, orchv1alpha1.AccessGrantKindSkill); err == nil {
		t.Error("a ConfigMap that isn't ours must not be trusted")
	}
}

func TestClusterKeysKeepLastGood(t *testing.T) {
	k, ctx := fakeKeys(), context.Background()
	if _, _, err := k.get(ctx); err != nil {
		t.Fatal(err)
	}
	k.Fetch = func(context.Context, string) ([]byte, error) { return nil, errors.New("API server is away") }
	k.at = k.at.Add(-2 * keysEvery)
	if iss, keys, err := k.get(ctx); err != nil || iss == "" || len(keys) == 0 {
		t.Errorf("a short outage must not take the keys away: %q %v", iss, err)
	}
}

func TestAgentIdentityInPod(t *testing.T) {
	a := identityAgent("support", "bot", false)
	a.Spec.DLPRef = &orchv1alpha1.LocalObjectReference{Name: "guard"}
	deps := &resolvedWithFlag{resolved: resolved{
		dlp:    &resolvedDLPPolicy{name: "guard", auditPath: "-"},
		models: []resolvedModel{{name: "qwen", endpoint: "http://qwen.shared:8080/v1", audience: "bairav:model:shared/qwen"}},
		skills: []resolvedSkill{{name: "crm", endpoint: "http://crm.tools:3000/sse", audience: "bairav:skill:tools/crm"}, {name: "open", endpoint: "http://open.tools:3000/sse"}},
	}}
	if !needsIdentity(deps) {
		t.Fatal("needs an account")
	}
	pod := (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec
	if pod.ServiceAccountName != "bairav-agent-bot" || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatalf("account %q, automount %v", pod.ServiceAccountName, pod.AutomountServiceAccountToken)
	}
	audience := map[string]string{}
	for _, v := range pod.Volumes {
		if v.Projected != nil {
			tok := v.Projected.Sources[0].ServiceAccountToken
			audience[v.Name] = tok.Audience
			if *tok.ExpirationSeconds != 3600 {
				t.Errorf("life: %d", *tok.ExpirationSeconds)
			}
		}
	}
	got := map[string]string{}
	for _, c := range pod.Containers {
		for _, m := range c.VolumeMounts {
			if aud := audience[m.Name]; aud != "" {
				got[c.Name] = aud
			}
		}
	}
	want := map[string]string{"dlp-qwen": "bairav:model:shared/qwen", "dlp-tools-crm": "bairav:skill:tools/crm"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("each guard gets the token for its own Model or Skill, the agent none: %v", got)
	}

	// Nothing asks for an identity: the Pod stays on the default account.
	for i := range deps.models {
		deps.models[i].audience = ""
	}
	for i := range deps.skills {
		deps.skills[i].audience = ""
	}
	pod = (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec
	if pod.ServiceAccountName != "" || needsIdentity(deps) {
		t.Error("existing agents must not change")
	}
}

func TestAgentAccount(t *testing.T) {
	ctx := context.Background()
	a := identityAgent("support", "bot", false)
	def := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "support"},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}}}
	api := newMemAPI(def)
	r := &AgentReconciler{Client: api, Scheme: identityScheme(t)}
	account := func() corev1.ServiceAccount {
		t.Helper()
		if err := r.applyAgentAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		var sa corev1.ServiceAccount
		if err := api.Get(ctx, client.ObjectKey{Namespace: "support", Name: "bairav-agent-bot"}, &sa); err != nil {
			t.Fatal(err)
		}
		return sa
	}
	sa := account()
	if len(sa.ImagePullSecrets) != 1 || sa.ImagePullSecrets[0].Name != "registry" {
		t.Error("the agent must still be able to pull its image")
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken || !metav1.IsControlledBy(&sa, a) {
		t.Errorf("%+v", sa)
	}
	def.ImagePullSecrets = append(def.ImagePullSecrets, corev1.LocalObjectReference{Name: "second"})
	api.put(def)
	if sa = account(); len(sa.ImagePullSecrets) != 2 {
		t.Error("a new pull secret must arrive")
	}

	// An account someone else made may have rights.
	api = newMemAPI(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "bairav-agent-bot", Namespace: "support"}})
	r.Client = api
	if err := r.applyAgentAccount(ctx, a); err == nil || !strings.Contains(err.Error(), "isn't this agent's") {
		t.Errorf("an account that isn't ours must not be used: %v", err)
	}
}

func TestAgentsOnlySkill(t *testing.T) {
	s := &orchv1alpha1.Skill{ObjectMeta: metav1.ObjectMeta{Name: "crm", Namespace: "tools"}}
	s.Spec.Image, s.Spec.AgentsOnly = "acme/crm:1", true
	if p := validateSkill(s); !strings.Contains(p, "dlpRef") {
		t.Errorf("without the proxy nothing checks: %q", p)
	}
	s.Spec.DLPRef = &orchv1alpha1.LocalObjectReference{Name: "guard"}
	if p := validateSkill(s); p != "" {
		t.Error(p)
	}
	d := (&SkillReconciler{}).buildDeployment(s)
	withSkillDLP(d, &resolvedDLPPolicy{name: "guard", auditPath: "-"}, s)
	withCallers(&d.Spec.Template.Spec, "dlp", orchv1alpha1.AccessGrantKindSkill, s.Name)
	pod := d.Spec.Template.Spec
	for _, c := range pod.Containers {
		if has := envMap(c)["BAIRAV_CALLERS_FILE"].Value != ""; has != (c.Name == "dlp") {
			t.Errorf("container %s: callers file %v", c.Name, has)
		}
	}
	if v := pod.Volumes[len(pod.Volumes)-1]; v.ConfigMap == nil || v.ConfigMap.Name != "bairav-skill-crm-callers" {
		t.Errorf("volume: %+v", v)
	}
	if !needsGuard(identityAgent("support", "bot", false), resolvedSkill{name: "crm", audience: "x"}) {
		t.Error("only a guard may hold the agent's identity")
	}
}

func TestCallersChanged(t *testing.T) {
	only := func(ns string) []string {
		if ns == "tools" {
			return []string{"crm"}
		}
		return nil
	}
	if got := callersChanged(identityAgent("support", "bot", true), orchv1alpha1.AccessGrantKindSkill, only); len(got) != 1 || got[0].Name != "crm" || got[0].Namespace != "tools" {
		t.Errorf("suspending an agent updates its Skills: %v", got)
	}
	if got := callersChanged(identityAgent("support", "bot", true), orchv1alpha1.AccessGrantKindModel, only); len(got) != 0 {
		t.Errorf("not its Models: %v", got)
	}
	g := &orchv1alpha1.AccessGrant{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "tools"}}
	if got := callersChanged(g, orchv1alpha1.AccessGrantKindSkill, only); len(got) != 1 {
		t.Errorf("a grant updates the Skills in its namespace: %v", got)
	}
}
