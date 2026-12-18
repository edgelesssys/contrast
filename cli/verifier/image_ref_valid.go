// Copyright 2025 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package verifier

import (
	"errors"
	"fmt"
	"strings"

	"github.com/distribution/reference"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/utils/ptr"
)

// ImageRefValid verifies that all image references contain valid tag and digest.
type ImageRefValid struct {
	ExcludeContrastImages bool
}

// Verify verifies that neither the tag nor the digest of image references are empty.
func (v *ImageRefValid) Verify(toVerify any) error {
	var findings error

	kuberesource.MapPodSpec(toVerify, func(
		spec *applycorev1.PodSpecApplyConfiguration,
	) *applycorev1.PodSpecApplyConfiguration {
		if !kuberesource.IsContrastPod(spec) {
			// Non-Contrast pods are not subject to this verification.
			return spec
		}

		for _, container := range append(spec.Containers, spec.InitContainers...) {
			if container.Image == nil || *container.Image == "" {
				findings = errors.Join(findings, fmt.Errorf("the container '%s' failed verification. It has no image specified", ptr.Deref(container.Name, "")))
				continue
			}
			if v.ExcludeContrastImages && strings.HasPrefix(*container.Image, "ghcr.io/edgelesssys/contrast") {
				continue
			}
			named, err := reference.ParseNormalizedNamed(*container.Image)
			if err != nil {
				findings = errors.Join(findings, fmt.Errorf("could not parse image reference %q: %w", *container.Image, err))
				continue
			}
			digested, ok := named.(reference.Digested)
			if !ok || digested.Digest() == "" {
				findings = errors.Join(findings, fmt.Errorf("the image reference %q failed verification. Ensure that it contains a digest and is in the format 'image:tag@sha256:...'", *container.Image))
				continue
			}
		}
		return spec
	})

	return findings
}
