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
	var modelRefs, skillRefs []interface{}
	for _, m := range s.Models {
		spec := map[string]interface{}{"repo": m.Repo}
		if m.File != "" {
			spec["file"] = m.File
		}
		if m.Revision != "" {
			spec["revision"] = m.Revision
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
		if dlpRef != nil {
			spec["dlpRef"] = dlpRef
		}
		out = append(out, Object{"apiVersion": Group, "kind": "Skill", "metadata": meta(sk.Name), "spec": spec})
		skillRefs = append(skillRefs, map[string]interface{}{"name": sk.Name})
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
	if len(modelRefs) > 0 {
		spec["modelRefs"] = modelRefs
	}
	if len(skillRefs) > 0 {
		spec["skillRefs"] = skillRefs
	}
	// No dlpRef on the Agent: DLP already runs inside each Model's Pod
	// (fail closed: the model only listens behind it) and on each Skill.
	// An Agent-level sidecar would scan, and OCR, everything twice.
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
