// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// DLPOCRImage runs `bairav dlp ocr` with Tesseract, for DLP policies with
// attachments: scan. Released installs set BAIRAV_DLP_OCR_IMAGE to
// ghcr.io/bairav-foundation/dlp-ocr:<version>.
var DLPOCRImage = envOr("BAIRAV_DLP_OCR_IMAGE", "bairav/dlp-ocr:laptop")

const (
	ocrUID           int64 = 10003 // images/dlp-ocr: useradd -u 10003 ocr
	ocrContainerName       = "dlp-ocr"
)

// ocrContainer is the OCR server next to the DLP proxy (or proxies) in a
// Pod. It listens on loopback only: the proxy in the same Pod is its one
// client, and images never leave the Pod. No probe: the kubelet can't
// reach loopback, and if OCR is down the proxy fails closed (blocks the
// image) rather than letting it through.
func ocrContainer() corev1.Container {
	return corev1.Container{
		Name:            ocrContainerName,
		Image:           DLPOCRImage,
		Env:             []corev1.EnvVar{{Name: "BAIRAV_OCR_LISTEN", Value: "127.0.0.1:8095"}},
		SecurityContext: hardenedSecurityContext(ocrUID, false), // Tesseract writes temp files
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
	}
}

// dlpMetricsBasePort is where DLP containers serve Prometheus metrics
// (counts only). An Agent's per-Model sidecars listen on 9100, 9101, ...,
// so their metrics go on 9464, 9465, ...; everything else uses 9464.
const dlpMetricsBasePort = int32(9464)

func dlpMetricsPort(proxyPort int32) int32 {
	switch {
	case proxyPort >= dlpSidecarBasePort && proxyPort < dlpSidecarBasePort+100:
		return dlpMetricsBasePort + (proxyPort - dlpSidecarBasePort)
	case proxyPort >= toolGuardBasePort && proxyPort < toolGuardBasePort+100:
		// an L0 agent's tool guards: 9564, 9565, ... ("metrics-100", ...)
		return dlpMetricsBasePort + 100 + (proxyPort - toolGuardBasePort)
	}
	return dlpMetricsBasePort
}

// withMetrics turns on a DLP container's metrics listener and names the
// port ("metrics", or "metrics-N" for an Agent's Nth sidecar) so a
// PodMonitor or scrape config can find it.
func withMetrics(c *corev1.Container, proxyPort int32) {
	mp := dlpMetricsPort(proxyPort)
	name := "metrics"
	if n := mp - dlpMetricsBasePort; n > 0 {
		name = fmt.Sprintf("metrics-%d", n)
	}
	setEnv(c, "BAIRAV_DLP_METRICS_LISTEN", fmt.Sprintf(":%d", mp))
	c.Ports = append(c.Ports, corev1.ContainerPort{Name: name, ContainerPort: mp, Protocol: corev1.ProtocolTCP})
}

// withOCR adds the OCR container to a Pod's containers once.
func withOCR(cs []corev1.Container) []corev1.Container {
	for _, c := range cs {
		if c.Name == ocrContainerName {
			return cs
		}
	}
	return append(cs, ocrContainer())
}
