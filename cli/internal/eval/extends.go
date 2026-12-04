// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package eval

// `extends:` lets a team build on a suite instead of copying it:
//
//	name: support-bot
//	extends: builtin:basics
//	threshold: 1
//	drop: [three-items]
//	cases:
//	  - name: refund-policy        # added
//	    prompt: How many days do I have to dispute a card charge?
//	    expect: { contains: [days] }
//	  - name: capital              # replaces the built-in case of that name
//	    prompt: What is the capital of Tamil Nadu? One word.
//	    expect: { contains: [chennai] }

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// loadBase loads the suite named by extends: a built-in, or a file
// relative to the extending file.
func loadBase(ref, child string, depth int) (*Suite, error) {
	if strings.HasPrefix(ref, BuiltinPrefix) {
		b, err := BuiltinYAML(ref)
		if err != nil {
			return nil, err
		}
		return parse(b, ref, depth)
	}
	path := ref
	if !filepath.IsAbs(path) && !strings.HasPrefix(child, BuiltinPrefix) {
		path = filepath.Join(filepath.Dir(child), ref)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(b, path, depth)
}

// mergeSuites puts child on top of base.
func mergeSuites(base, child *Suite, name string) (*Suite, error) {
	m := *base
	m.Extends, m.Drop = "", nil
	m.Name = child.Name
	if child.Description != "" {
		m.Description = child.Description
	}
	if child.Model != "" {
		m.Model = child.Model
	}
	if child.System != "" {
		m.System = child.System
	}
	if child.Threshold != nil {
		m.Threshold = child.Threshold
	}
	m.NeedsDLP = base.NeedsDLP || child.NeedsDLP
	d := child.Defaults
	if d.Temperature != nil {
		m.Defaults.Temperature = d.Temperature
	}
	if d.MaxTokens != 0 {
		m.Defaults.MaxTokens = d.MaxTokens
	}
	if d.Repeat != 0 {
		m.Defaults.Repeat = d.Repeat
	}
	if d.TimeoutSec != 0 {
		m.Defaults.TimeoutSec = d.TimeoutSec
	}

	drop := map[string]bool{}
	for _, n := range child.Drop {
		drop[n] = true
	}
	known := map[string]bool{}
	for _, c := range base.Cases {
		known[c.Name] = true
	}
	for n := range drop {
		if !known[n] {
			return nil, fmt.Errorf("%s: drop: no case %q in %s", name, n, child.Extends)
		}
	}
	override := map[string]Case{}
	for _, c := range child.Cases {
		if c.Name != "" && known[c.Name] {
			override[c.Name] = c
		}
	}
	m.Cases = nil
	for _, c := range base.Cases {
		switch {
		case drop[c.Name]:
		case override[c.Name].Name != "":
			m.Cases = append(m.Cases, override[c.Name])
		default:
			m.Cases = append(m.Cases, c)
		}
	}
	for _, c := range child.Cases {
		if c.Name == "" || !known[c.Name] {
			m.Cases = append(m.Cases, c)
		}
	}
	return &m, nil
}
