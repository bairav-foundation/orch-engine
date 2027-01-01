// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func cacheCmd(size, class string) (*cobra.Command, *bytes.Buffer) {
	c := &cobra.Command{}
	c.Flags().String("cache", size, "")
	c.Flags().String("cache-class", class, "")
	var b bytes.Buffer
	c.SetOut(&b)
	return c, &b
}

func TestCacheFlags(t *testing.T) {
	const gi = int64(1 << 30)
	for _, c := range []struct {
		size, class, target string
		cloud               bool
		wantErr             string
	}{
		{"", "", "docker", false, ""},
		{"auto", "gp3", "k8s", false, ""},
		{"20Gi", "", "k8s", false, ""},
		{"", "gp3", "k8s", false, "needs --cache"},
		{"20Gi", "", "docker", false, "--target k8s"},
		{"20Gi", "", "k8s", true, "local models"},
		{"big", "", "k8s", false, "isn't a size"},
		{"-1Gi", "", "k8s", false, "isn't a size"},
	} {
		cmd, _ := cacheCmd(c.size, c.class)
		err := checkCacheFlags(cmd, c.target, c.cloud)
		if (err == nil) != (c.wantErr == "") || (err != nil && !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("%+v: %v", c, err)
		}
	}

	var spec orchv1alpha1.ModelSpec
	cmd, _ := cacheCmd("auto", "gp3")
	if err := applyCacheFlags(cmd, &spec, 3*gi); err != nil || spec.Cache.Size != "8Gi" || spec.Cache.StorageClassName != "gp3" {
		t.Fatalf("auto: %v %+v", err, spec.Cache)
	}
	if err := applyCacheFlags(cmd, &spec, 0); err == nil {
		t.Error("auto with no known size must ask for one")
	}
	cmd, out := cacheCmd("4Gi", "")
	if err := applyCacheFlags(cmd, &spec, 3*gi); err != nil || !strings.Contains(out.String(), "less than twice") {
		t.Errorf("small volume: %v %q", err, out)
	}
	spec.Cache = nil
	cmd, _ = cacheCmd("", "")
	if err := applyCacheFlags(cmd, &spec, gi); err != nil || spec.Cache != nil {
		t.Error("no flag, no cache")
	}
	if got := autoCacheSize(500 << 20); got != "2Gi" {
		t.Errorf("small model: %s", got)
	}
}
