// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestSidecarContainers(t *testing.T) {
	p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "dlp-bot"}, // the agent itself, whatever it's called: its log isn't an audit log
		{Name: "dlp-qwen"}, {Name: "dlp-tools-crm"}, {Name: "istio-proxy"},
	}}}
	if got := sidecarContainers(p); !reflect.DeepEqual(got, []string{"dlp-qwen", "dlp-tools-crm"}) {
		t.Errorf("%v", got)
	}
}
