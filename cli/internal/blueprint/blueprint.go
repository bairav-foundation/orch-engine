// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

// Package blueprint reads agent blueprints: one YAML file that describes a
// whole agent setup (the agent, its models and tools, its DLP policy, its
// network limits, its eval suites and its autonomy level), checks it
// against secure-by-default rules, and turns it into the Model, Skill,
// DLPPolicy and Agent resources the operator runs.
//
// A blueprint is an open, plain format: it needs no Orch Engine to read,
// and `bairav blueprint render` prints ordinary Kubernetes YAML. You bring
// the agent image; the blueprint brings everything around it.
package blueprint

import (
	"bytes"
	"embed"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

// APIVersion is the blueprint format version.
const APIVersion = "blueprints.bairavs.com/v0"

// Blueprint is one blueprint file.
type Blueprint struct {
	APIVersion  string  `yaml:"apiVersion"`
	Kind        string  `yaml:"kind"`
	Name        string  `yaml:"name"`
	Description string  `yaml:"description"`
	Parameters  []Param `yaml:"parameters"`
	Spec        Spec    `yaml:"spec"`
}

// Param is a value set with --set name=value; {{ .name }} in the spec.
type Param struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Default     string `yaml:"default"`
	Required    bool   `yaml:"required"`
}

// Spec is the agent setup.
type Spec struct {
	Namespace string    `yaml:"namespace"`
	Agent     AgentSpec `yaml:"agent"`
	Models    []Model   `yaml:"models"`
	Skills    []Skill   `yaml:"skills"`
	DLP       *DLP      `yaml:"dlp"`
	Evals     Evals     `yaml:"evals"`
}

// AgentSpec is the agent and how it may act.
type AgentSpec struct {
	Name       string     `yaml:"name"`
	Image      string     `yaml:"image"`
	Port       int        `yaml:"port"`
	HealthPath string     `yaml:"healthPath"`
	Owner      string     `yaml:"owner"`
	Goal       string     `yaml:"goal"`
	RiskTier   string     `yaml:"riskTier"`
	Autonomy   string     `yaml:"autonomy"`
	Egress     *Egress    `yaml:"egress"`
	Approvals  *Approvals `yaml:"approvals"`
	Budget     *Budget    `yaml:"budget"`
	// MaxRefusals cuts the agent off from a Skill after this many refused
	// tool calls in 10 minutes. 0 = never.
	MaxRefusals int `yaml:"maxRefusals"`
	// OnInjection: log or ask, when a tool result looks like orders to the agent.
	OnInjection string `yaml:"onInjection"`
}

// Approvals is who decides an L1 agent's held tool calls.
type Approvals struct {
	ApproverSecret string `yaml:"approverSecret"` // "name" or "name/key" (key defaults to token)
	Timeout        string `yaml:"timeout"`
	Webhook        string `yaml:"webhook"`
}

// Budget caps the agent's model use (autonomy L3).
type Budget struct {
	RequestsPerMinute int   `yaml:"requestsPerMinute"`
	TokensPerDay      int64 `yaml:"tokensPerDay"`
}

// Egress is the agent's network limit.
type Egress struct {
	Mode  string       `yaml:"mode"` // restricted | open
	Allow []EgressRule `yaml:"allow"`
}

// EgressRule allows one destination range.
type EgressRule struct {
	CIDR  string  `yaml:"cidr"`
	Ports []int32 `yaml:"ports"`
}

// Model is a model the agent uses.
type Model struct {
	Name     string `yaml:"name"`
	Repo     string `yaml:"repo"`
	File     string `yaml:"file"`
	Revision string `yaml:"revision"`
	// AccessTokenSecret ("name" or "name/key") makes the model answer only
	// its agents' DLP sidecars, so an agent can't go around its budget.
	AccessTokenSecret string `yaml:"accessTokenSecret"`
	// AgentsOnly does the same with a token per agent that the cluster
	// signs: no Secret.
	AgentsOnly bool `yaml:"agentsOnly"`
}

// Skill is an MCP tool server the agent uses: an image, or a remote URL.
type Skill struct {
	Name      string `yaml:"name"`
	Image     string `yaml:"image"`
	URL       string `yaml:"url"`
	Transport string `yaml:"transport"`
	Port      int    `yaml:"port"`
	// AccessTokenSecret ("name" or "name/key", key defaults to token)
	// makes the Skill take calls only from its agents' tool guards, so an
	// agent can't go around its guard. `blueprint deploy` creates the
	// Secret with a random token if it doesn't exist.
	AccessTokenSecret string `yaml:"accessTokenSecret"`
	// AgentsOnly does the same with a token per agent that the cluster
	// signs: no Secret.
	AgentsOnly bool `yaml:"agentsOnly"`
	// Tools are rules for single tools, on top of the autonomy level.
	Tools *ToolRules `yaml:"tools"`
}

// ToolRules say what the agent may do with one Skill's tools. Names may use
// * ("delete_*"). Deny wins over allow, and both win over approve. Deny and
// approve can look at one argument: "refund(amount > 50)".
type ToolRules struct {
	Allow   []string `yaml:"allow"`   // when set, the only tools the agent gets
	Approve []string `yaml:"approve"` // every call waits for a person, at any level
	Deny    []string `yaml:"deny"`    // never listed, always refused
	Outside []string `yaml:"outside"` // results come from strangers: after a call, actions wait for a person
}

// SecretRef is one key in a Secret in the blueprint's namespace.
type SecretRef struct{ Name, Key string }

// secretRef parses "name" or "name/key".
func secretRef(s string) SecretRef {
	name, key, _ := strings.Cut(s, "/")
	if key == "" {
		key = "token"
	}
	return SecretRef{Name: name, Key: key}
}

func (r SecretRef) object() map[string]interface{} {
	return map[string]interface{}{"name": r.Name, "key": r.Key}
}

// TokenSecrets lists the Secrets a blueprint needs that hold a random token
// of our own: Skill access tokens and the approver token.
func (bp *Blueprint) TokenSecrets() []SecretRef {
	var out []SecretRef
	seen := map[SecretRef]bool{}
	add := func(s string) {
		if s == "" {
			return
		}
		if r := secretRef(s); !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	for _, m := range bp.Spec.Models {
		add(m.AccessTokenSecret)
	}
	for _, sk := range bp.Spec.Skills {
		add(sk.AccessTokenSecret)
	}
	if ap := bp.Spec.Agent.Approvals; ap != nil {
		add(ap.ApproverSecret)
	}
	return out
}

// DLP is the policy for the agent's models and tools.
type DLP struct {
	Name          string   `yaml:"name"`
	Packs         []string `yaml:"packs"`
	DefaultAction string   `yaml:"defaultAction"`
	Direction     string   `yaml:"direction"`
	Attachments   string   `yaml:"attachments"`
	Instructions  string   `yaml:"instructions"`
	CustomRules   []Rule   `yaml:"customRules"`
}

// Rule is a custom DLP rule.
type Rule struct {
	Label    string `yaml:"label"`
	Regex    string `yaml:"regex"`
	Checksum string `yaml:"checksum"`
	Action   string `yaml:"action"`
}

// Evals are the suites the agent must pass to move above L0.
type Evals struct {
	Suites      []string `yaml:"suites"`
	Consistency int      `yaml:"consistency"`
}

//go:embed builtin/*.yaml
var builtinFS embed.FS

// BuiltinPrefix marks a built-in blueprint.
const BuiltinPrefix = "builtin:"

// BuiltinNames lists the built-in blueprints.
func BuiltinNames() []string {
	entries, _ := builtinFS.ReadDir("builtin")
	var out []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".yaml"); ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// Source returns a blueprint's YAML: builtin:NAME (or a bare built-in
// name) from the binary, anything else from disk.
func Source(ref string) ([]byte, string, error) {
	name := strings.TrimPrefix(ref, BuiltinPrefix)
	if strings.HasPrefix(ref, BuiltinPrefix) || (!strings.ContainsAny(ref, "/.") && contains(BuiltinNames(), name)) {
		b, err := builtinFS.ReadFile("builtin/" + name + ".yaml")
		if err != nil {
			return nil, "", fmt.Errorf("no built-in blueprint %q (have: %s)", name, strings.Join(BuiltinNames(), ", "))
		}
		return b, BuiltinPrefix + name, nil
	}
	b, err := os.ReadFile(ref)
	return b, ref, err
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

var paramNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// header reads only the parts of a blueprint that aren't templated.
type header struct {
	APIVersion  string  `yaml:"apiVersion"`
	Kind        string  `yaml:"kind"`
	Name        string  `yaml:"name"`
	Description string  `yaml:"description"`
	Parameters  []Param `yaml:"parameters"`
}

// ReadHeader returns a blueprint's name, description and parameters
// without rendering it.
func ReadHeader(src []byte) (Blueprint, error) {
	var h header
	if err := yaml.Unmarshal(stripSpec(src), &h); err != nil {
		return Blueprint{}, err
	}
	return Blueprint{APIVersion: h.APIVersion, Kind: h.Kind, Name: h.Name, Description: h.Description, Parameters: h.Parameters}, nil
}

// stripSpec cuts the templated spec: section so the header parses even
// when the spec holds {{ }} placeholders.
func stripSpec(src []byte) []byte {
	lines := strings.Split(string(src), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "spec:") {
			return []byte(strings.Join(lines[:i], "\n"))
		}
	}
	return src
}

// Render fills the parameters (defaults, then values) into the blueprint
// and parses it. vars are extra values every blueprint can use, such as
// bairav_version.
func Render(src []byte, name string, values, vars map[string]string) (*Blueprint, error) {
	h, err := ReadHeader(src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if h.APIVersion != APIVersion || h.Kind != "Blueprint" {
		return nil, fmt.Errorf("%s: not a blueprint (want apiVersion %s, kind Blueprint)", name, APIVersion)
	}
	data := map[string]string{}
	for k, v := range vars {
		data[k] = v
	}
	known := map[string]bool{}
	var missing []string
	for _, p := range h.Parameters {
		if !paramNameRe.MatchString(p.Name) {
			return nil, fmt.Errorf("%s: parameter name %q: use lowercase letters, digits and _", name, p.Name)
		}
		known[p.Name] = true
		v, ok := values[p.Name]
		if !ok {
			v = p.Default
			// A default may use the built-in vars: {{ .bairav_version }}.
			if strings.Contains(v, "{{") {
				var b bytes.Buffer
				t, err := template.New(p.Name).Option("missingkey=error").Parse(v)
				if err == nil {
					err = t.Execute(&b, vars)
				}
				if err != nil {
					return nil, fmt.Errorf("%s: parameter %s default: %w", name, p.Name, err)
				}
				v = b.String()
			}
		}
		if v == "" && p.Required {
			missing = append(missing, fmt.Sprintf("%s (%s)", p.Name, p.Description))
		}
		data[p.Name] = v
	}
	for k := range values {
		if !known[k] {
			return nil, fmt.Errorf("%s: no parameter %q (have: %s)", name, k, strings.Join(paramNames(h.Parameters), ", "))
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("%s: set the required parameters with --set: %s", name, strings.Join(missing, "; "))
	}
	tpl, err := template.New(name).Option("missingkey=error").Parse(string(src))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var out bytes.Buffer
	if err := tpl.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	// A typo in a field name is an error, not a silently ignored field.
	var raw map[string]interface{}
	if err := yaml.Unmarshal(out.Bytes(), &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := checkFields(raw, reflect.TypeOf(Blueprint{}), ""); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var bp Blueprint
	if err := yaml.Unmarshal(out.Bytes(), &bp); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	bp.defaults()
	return &bp, nil
}

func paramNames(ps []Param) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}

// defaults fills in what a blueprint may leave out.
func (bp *Blueprint) defaults() {
	s := &bp.Spec
	if s.Namespace == "" {
		s.Namespace = "default"
	}
	if s.Agent.Name == "" {
		s.Agent.Name = bp.Name
	}
	if s.Agent.Port == 0 {
		s.Agent.Port = 8000
	}
	if s.Agent.HealthPath == "" {
		s.Agent.HealthPath = "/health"
	}
	if s.Agent.Autonomy == "" {
		s.Agent.Autonomy = "L0"
	}
	if s.DLP != nil {
		if s.DLP.Name == "" {
			s.DLP.Name = bp.Name + "-dlp"
		}
		if s.DLP.DefaultAction == "" {
			s.DLP.DefaultAction = "redact"
		}
		if s.DLP.Direction == "" {
			s.DLP.Direction = "both"
		}
	}
	for i := range s.Skills {
		if s.Skills[i].Transport == "" {
			s.Skills[i].Transport = "sse"
		}
		if s.Skills[i].Port == 0 && s.Skills[i].Image != "" {
			s.Skills[i].Port = 3000
		}
	}
	if s.Evals.Consistency == 0 {
		s.Evals.Consistency = 3
	}
}

// checkFields reports the first key in v that the struct type t doesn't
// have (by yaml tag), walking into nested structs and lists.
func checkFields(v interface{}, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		if t.Kind() == reflect.Slice {
			list, ok := v.([]interface{})
			if !ok {
				return nil
			}
			for i, item := range list {
				if err := checkFields(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
			return nil
		}
		t = t.Elem()
	}
	m, ok := v.(map[string]interface{})
	if !ok || t.Kind() != reflect.Struct {
		return nil
	}
	fields := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("yaml"), ",")[0]
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = f.Type
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ft, ok := fields[k]
		if !ok {
			return fmt.Errorf("unknown field %q (a typo?)", strings.TrimPrefix(path+"."+k, "."))
		}
		if err := checkFields(m[k], ft, path+"."+k); err != nil {
			return err
		}
	}
	return nil
}
