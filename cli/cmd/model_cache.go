// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// `bairav model deploy --cache`: spec.cache, a volume for the weights.

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/resource"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func checkCacheFlags(cmd *cobra.Command, target string, cloud bool) error {
	size, _ := cmd.Flags().GetString("cache")
	class, _ := cmd.Flags().GetString("cache-class")
	switch {
	case size == "" && class != "":
		return errors.New("--cache-class needs --cache (a size, or auto)")
	case size == "":
		return nil
	case cloud:
		return errors.New("--cache is for local models; a cloud provider's model has no weights to keep")
	case target != "k8s":
		return errors.New("--cache is for --target k8s; the docker target keeps weights on your disk already (~/.bairav/models)")
	case size == "auto":
		return nil
	}
	if q, err := resource.ParseQuantity(size); err != nil || q.Sign() <= 0 {
		return fmt.Errorf("--cache %q isn't a size: use something like 20Gi, or auto", size)
	}
	return nil
}

// applyCacheFlags writes spec.cache. file is the model file's size in bytes,
// 0 when it isn't known.
func applyCacheFlags(cmd *cobra.Command, spec *orchv1alpha1.ModelSpec, file int64) error {
	size, _ := cmd.Flags().GetString("cache")
	if size == "" {
		return nil
	}
	out := cmd.OutOrStdout()
	if size == "auto" {
		if file <= 0 {
			return errors.New("--cache auto needs the size of the model file, which isn't known here (vLLM or --no-pin): pass a size, more than twice the model")
		}
		size = autoCacheSize(file)
	} else if q := resource.MustParse(size); file > 0 && q.Value() < 2*file {
		fmt.Fprintf(out, "! --cache %s is less than twice the model file (%s): an upgrade may not fit next to it\n", size, autoCacheSize(file))
	}
	class, _ := cmd.Flags().GetString("cache-class")
	spec.Cache = &orchv1alpha1.ModelCacheSpec{Size: size, StorageClassName: class}
	fmt.Fprintf(out, "Cache:     %s volume for the weights\n", size)
	return nil
}

// autoCacheSize is room for the model, the one that replaces it, and a bit:
// 2.5 times the file, in whole GiB, at least 2.
func autoCacheSize(file int64) string {
	const gi = 1 << 30
	n := (file*5/2 + gi - 1) / gi
	if n < 2 {
		n = 2
	}
	return fmt.Sprintf("%dGi", n)
}
