// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package blueprint

import (
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Group is the API group of the resources a blueprint creates.
const Group = "orch.bairavs.com/v1alpha1"

// Label and annotations set on everything a blueprint creates.
const (
	LabelBlueprint      = "orch.bairavs.com/blueprint"
	AnnotationEvals     = "orch.bairavs.com/blueprint-evals"
	AnnotationEvalsK    = "orch.bairavs.com/blueprint-evals-k"
	AnnotationRiskNotes = "orch.bairavs.com/blueprint-source"
)

// Object is one Kubernetes resource as plain data (apiVersion, kind,
// metadata, spec), ready for `kubectl apply` or an unstructured client.
type Object map[string]interface{}

// Kind returns the object's kind.
func (o Object) Kind() string { k, _ := o["kind"].(string); return k }

// Name returns the object's name.
func (o Object) Name() string {
	md, _ := o["metadata"].(map[string]interface{})
	n, _ := md["name"].(string)
	return n
}

// Manifests turns a rendered blueprint into resources, in apply order:
// DLPPolicy, Models, Skills, Agent. source is where it came from (for the
// record on each object).
func Manifests(bp *Blueprint, source string) []Object {
	s := bp.Spec
	meta := func(name string) map[string]interface{} {
		return map[string]interface{}{
			"name":        name,
			"namespace":   s.Namespace,
			"labels":      map[string]interface{}{LabelBlueprint: bp.Name, "app.kubernetes.io/part-of": bp.Name},
			"annotations": map[string]interface{}{AnnotationRiskNotes: source},
		}
	}
	var out []Object
	var dlpRef map[string]interface{}
	if d := s.DLP; d != nil {
		spec := map[string]interface{}{
			"defaultAction": d.DefaultAction,
			"direction":     d.Direction,
		}
		if len(d.Packs) > 0 {
			spec["packs"] = toAny(d.Packs)
		}
		if d.Attachments != "" {
			spec["attachments"] = d.Attachments
		}
		if d.Instructions != "" {
			spec["instructions"] = d.Instructions
		}
		if len(d.CustomRules) > 0 {
			var rules []interface{}
			for _, r := range d.CustomRules {
				rule := map[string]interface{}{"label": r.Label, "regex": r.Regex}
				if r.Checksum != "" {
					rule["checksum"] = r.Checksum
				}
				if r.Action != "" {
					rule["action"] = r.Action
				}
				rules = append(rules, rule)
			}
			spec["customRules"] = rules
		}
		out = append(out, Object{"apiVersion": Group, "kind": "DLPPolicy", "metadata": meta(d.Name), "spec": spec})
		dlpRef = map[string]interface{}{"name": d.Name}
	}
	var modelRefs, skillRefs, toolRules []interface{}
	modelToken := false // a model needs an access token, which the agent's DLP sidecars hold
	for _, m := range s.Models {
		spec := map[string]interface{}{"repo": m.Repo}
		if m.File != "" {
			spec["file"] = m.File
		}
		if m.Revision != "" {
			spec["revision"] = m.Revision
		}
		if m.AccessTokenSecret != "" {
			spec["accessTokenSecretRef"] = secretRef(m.AccessTokenSecret).object()
			modelToken = true
		}
		if m.AgentsOnly {
			spec["agentsOnly"] = true
			modelToken = true
		}
		if dlpRef != nil {
			spec["dlpRef"] = dlpRef
		}
		out = append(out, Object{"apiVersion": Group, "kind": "Model", "metadata": meta(m.Name), "spec": spec})
		modelRefs = append(modelRefs, map[string]interface{}{"name": m.Name})
	}
	for _, sk := range s.Skills {
		spec := map[string]interface{}{"transport": sk.Transport}
		if sk.Image != "" {
			spec["image"] = sk.Image
			spec["port"] = sk.Port
		} else {
			spec["url"] = sk.URL
		}
		if sk.AccessTokenSecret != "" {
			spec["accessTokenSecretRef"] = secretRef(sk.AccessTokenSecret).object()
		}
		if sk.AgentsOnly {
			spec["agentsOnly"] = true
		}
		if dlpRef != nil {
			spec["dlpRef"] = dlpRef
		}
		out = append(out, Object{"apiVersion": Group, "kind": "Skill", "metadata": meta(sk.Name), "spec": spec})
		skillRefs = append(skillRefs, map[string]interface{}{"name": sk.Name})
		if r := sk.Tools; r != nil {
			rule := map[string]interface{}{"skill": sk.Name}
			for k, v := range map[string][]string{"allow": r.Allow, "approve": r.Approve, "deny": r.Deny, "outside": r.Outside} {
				if len(v) > 0 {
					rule[k] = toAny(v)
				}
			}
			if len(rule) > 1 {
				toolRules = append(toolRules, rule)
			}
		}
	}
	ag := s.Agent
	spec := map[string]interface{}{
		"image":      ag.Image,
		"port":       ag.Port,
		"healthPath": ag.HealthPath,
		"riskTier":   ag.RiskTier,
		"autonomy":   ag.Autonomy,
	}
	if ag.Owner != "" {
		spec["owner"] = ag.Owner
	}
	if ag.Goal != "" {
		spec["goal"] = ag.Goal
	}
	if ap := ag.Approvals; ap != nil {
		a := map[string]interface{}{}
		if ap.ApproverSecret != "" {
			a["approverSecretRef"] = secretRef(ap.ApproverSecret).object()
		}
		if ap.Timeout != "" {
			a["timeout"] = ap.Timeout
		}
		if ap.Webhook != "" {
			a["webhook"] = ap.Webhook
		}
		spec["approvals"] = a
	}
	if b := ag.Budget; b != nil {
		bm := map[string]interface{}{}
		if b.RequestsPerMinute > 0 {
			bm["requestsPerMinute"] = b.RequestsPerMinute
		}
		if b.TokensPerDay > 0 {
			bm["tokensPerDay"] = b.TokensPerDay
		}
		spec["budget"] = bm
	}
	// Budgets are enforced by the agent's own DLP sidecars, and those are
	// also what may hold a model's access token.
	if (ag.Budget != nil || modelToken) && dlpRef != nil {
		spec["dlpRef"] = dlpRef
	}
	if ag.OnInjection != "" {
		spec["onInjection"] = ag.OnInjection
	}
	if ag.MaxRefusals > 0 {
		spec["maxRefusals"] = ag.MaxRefusals
	}
	if len(toolRules) > 0 {
		spec["tools"] = toolRules
	}
	if len(modelRefs) > 0 {
		spec["modelRefs"] = modelRefs
	}
	if len(skillRefs) > 0 {
		spec["skillRefs"] = skillRefs
	}
	// No dlpRef on the Agent unless a budget or a model's access token needs
	// its sidecars (set above): DLP already runs inside each Model's Pod (fail closed) and on
	// each Skill, and an Agent-level sidecar would scan, and OCR, twice.
	if eg := ag.Egress; eg != nil {
		e := map[string]interface{}{"mode": eg.Mode}
		if len(eg.Allow) > 0 {
			var allow []interface{}
			for _, r := range eg.Allow {
				rule := map[string]interface{}{"cidr": r.CIDR}
				if len(r.Ports) > 0 {
					var ports []interface{}
					for _, p := range r.Ports {
						ports = append(ports, int(p))
					}
					rule["ports"] = ports
				}
				allow = append(allow, rule)
			}
			e["allow"] = allow
		}
		spec["egress"] = e
	}
	am := meta(ag.Name)
	ann := am["annotations"].(map[string]interface{})
	if len(s.Evals.Suites) > 0 {
		ann[AnnotationEvals] = strings.Join(s.Evals.Suites, ",")
		ann[AnnotationEvalsK] = strconv.Itoa(s.Evals.Consistency)
	}
	out = append(out, Object{"apiVersion": Group, "kind": "Agent", "metadata": am, "spec": spec})
	return out
}

func toAny(xs []string) []interface{} {
	out := make([]interface{}, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// YAML renders the objects as one multi-document YAML stream.
func YAML(objs []Object) (string, error) {
	var b strings.Builder
	for i, o := range objs {
		if i > 0 {
			b.WriteString("---\n")
		}
		y, err := yaml.Marshal(map[string]interface{}(o))
		if err != nil {
			return "", err
		}
		b.Write(y)
	}
	return b.String(), nil
}
