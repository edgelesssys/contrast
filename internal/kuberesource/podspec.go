// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package kuberesource

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edgelesssys/contrast/internal/manifest"
	corev1 "k8s.io/api/core/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	metav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
)

// contrastRuntimeClassPrefixes lists runtime class prefixes that identify Contrast pods.
var contrastRuntimeClassPrefixes = []string{"contrast-cc", "contrast-insecure"}

// IsBareContrastRuntimeClass reports whether name is a Contrast runtime class without a platform suffix.
func IsBareContrastRuntimeClass(name string) bool {
	return slices.Contains(contrastRuntimeClassPrefixes, name)
}

// IsContrastPod reports whether a pod uses a Contrast runtime.
func IsContrastPod(spec *applycorev1.PodSpecApplyConfiguration) bool {
	if spec == nil || spec.RuntimeClassName == nil {
		return false
	}
	return slices.ContainsFunc(contrastRuntimeClassPrefixes, func(p string) bool {
		return strings.HasPrefix(*spec.RuntimeClassName, p)
	})
}

// IsContrastWorkload applies IsContrastPod to the resource and returns the result.
func IsContrastWorkload(resource any) (ret bool) {
	MapPodSpec(resource, func(spec *applycorev1.PodSpecApplyConfiguration) *applycorev1.PodSpecApplyConfiguration {
		ret = IsContrastPod(spec)
		return spec
	})
	return ret
}

// IsCoordinator reports whether the resource is a Coordinator.
//
// This function considers all pod-generating resources in Kubernetes that carry the
// pod-role=coordinator label.
func IsCoordinator(resource any) bool {
	var ret bool
	MapPodSpecWithMeta(resource, func(meta *metav1.ObjectMetaApplyConfiguration, spec *applycorev1.PodSpecApplyConfiguration) (*metav1.ObjectMetaApplyConfiguration, *applycorev1.PodSpecApplyConfiguration) {
		if meta != nil && meta.Labels[ContrastRoleLabelKey] == string(manifest.RoleCoordinator) {
			ret = true
		}
		return meta, spec
	})
	return ret
}

// PodVCPUCount returns the number of VM CPUs Kata will configure for this PodSpec.
//
// The calculation boils down to:
//  1. Kubernetes calculates the requirements for the containers.
//     https://github.com/kubernetes/kubernetes/blob/v1.38.0/staging/src/k8s.io/component-helpers/resource/helpers.go#L545
//  2. If pod-level resources are present, those take precedence over the container resources.
//  3. Kata adds an additional CPU for overhead by guest services.
//     https://github.com/kata-containers/kata-containers/blob/4.3.0/src/runtime/virtcontainers/sandbox.go#L2586-L2587
func PodVCPUCount(spec *applycorev1.PodSpecApplyConfiguration) uint64 {
	// The effective resources are the highest needed at any point in the pod's lifecycle.
	// Sidecar containers keep running, so they contribute to both the resource limit during
	// initialization and during normal runtime.
	// https://kubernetes.io/docs/concepts/resource-management/effective-pod-requests-limits/#calculating-effective-requests-and-limits.

	var regularContainersCPU uint64
	var maxInitContainerCPU uint64
	for _, container := range spec.InitContainers {
		cpuCount := cpuLimitMilli(container.Resources)
		// Sidecar containers remain running alongside the actual application, consuming CPU resources
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			regularContainersCPU += cpuCount
		} else {
			maxInitContainerCPU = max(maxInitContainerCPU, cpuCount+regularContainersCPU)
		}
	}
	for _, container := range spec.Containers {
		regularContainersCPU += cpuLimitMilli(container.Resources)
	}

	// Convert milliCPUs to number of CPUs (rounding up), and add 1 for hypervisor overhead.
	totalMilliCPUs := max(regularContainersCPU, maxInitContainerCPU)
	if podLevelCPU := cpuLimitMilli(spec.Resources); podLevelCPU > 0 {
		// Pod-level resources take precedence over container-level resources:
		// https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/#pod-level-resource-specification.
		totalMilliCPUs = podLevelCPU
	}
	return (totalMilliCPUs+999)/1000 + 1
}

// PodGPUCount returns the number of GPUs Kata will cold-plug to the VM.
//
// Important k8s implementation detail: GPUs of pure init containers are not visible in the
// PodResources API [1]. Since Kata is using that API to determine the amount of GPUs to plug, this
// function does not respect init container resources except sidecars.
//
// This function considers extended resources that start with `nvidia.com` as GPUs. Contrast
// doesn't support other accelerator devices, in particular NICs. Other vendors would also need
// support in the guest image first.
//
// [1]: https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/kubelet/apis/podresources/server_v1.go#L89-L96
func PodGPUCount(spec *applycorev1.PodSpecApplyConfiguration) (int64, error) {
	var gpuCount int64
	var sidecars []applycorev1.ContainerApplyConfiguration
	for _, c := range spec.InitContainers {
		if ptr.Deref(c.RestartPolicy, "") != corev1.ContainerRestartPolicyAlways {
			continue
		}
		sidecars = append(sidecars, c)
	}
	for _, c := range slices.Concat(spec.Containers, sidecars) {
		if c.Resources == nil || c.Resources.Limits == nil {
			continue
		}
		for name, quantity := range *c.Resources.Limits {
			if !strings.HasPrefix(name.String(), "nvidia.com/") {
				continue
			}
			q := quantity.DeepCopy()
			if !q.RoundUp(0) {
				return 0, fmt.Errorf("container %s: can't parse extended resource quantity %q as integer", ptr.Deref(c.Name, ""), quantity.String())
			}
			gpuCount += quantity.Value()
		}
	}
	return gpuCount, nil
}

func cpuLimitMilli(resources *applycorev1.ResourceRequirementsApplyConfiguration) uint64 {
	if resources != nil && resources.Limits != nil {
		return uint64(resources.Limits.Cpu().MilliValue())
	}
	return 0
}
