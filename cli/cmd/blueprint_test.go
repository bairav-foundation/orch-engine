// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"testing"

	"github.com/bairav-foundation/orch-engine/cli/internal/hf"
)

func TestBalancedGGUF(t *testing.T) {
	fs := []hf.RepoFile{
		{Path: "m-q2_k.gguf", Size: 1},
		{Path: "m-q4_k_m.gguf", Size: 3},
		{Path: "m-q8_0.gguf", Size: 6},
		{Path: "README.md", Size: 0},
	}
	if p := balancedGGUF(fs); p == nil || p.Path != "m-q4_k_m.gguf" {
		t.Fatalf("want the Q4_K_M file, got %v", p)
	}
	if p := balancedGGUF(fs[:1]); p == nil || p.Path != "m-q2_k.gguf" {
		t.Fatalf("no Q4_K_M: want the smallest, got %v", p)
	}
}
