// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package kuberesource

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
)

func TestPodVCPUCount(t *testing.T) {
	container := func(cpu string) *applycorev1.ContainerApplyConfiguration {
		return applycorev1.Container().WithResources(applycorev1.ResourceRequirements().WithLimits(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}))
	}
	testCases := map[string]struct {
		spec *applycorev1.PodSpecApplyConfiguration
		want uint64
	}{
		"empty":       {applycorev1.PodSpec(), 1},
		"fractional":  {applycorev1.PodSpec().WithContainers(container("100m")), 2},
		"regular sum": {applycorev1.PodSpec().WithContainers(container("600m"), container("600m")), 3},
		"init max":    {applycorev1.PodSpec().WithInitContainers(container("600m"), container("600m")), 2},
		"sidecar": {applycorev1.PodSpec().
			WithContainers(container("1")).
			WithInitContainers(container("500m").WithRestartPolicy(corev1.ContainerRestartPolicyAlways)), 3},
		"init and sidecar accumulate": {applycorev1.PodSpec().
			WithContainers(container("1")).
			WithInitContainers(
				container("1500m").WithRestartPolicy(corev1.ContainerRestartPolicyAlways),
				container("3000m"),
			), 6},
		"pod resources": {applycorev1.PodSpec().WithResources(
			applycorev1.ResourceRequirements().WithLimits(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}),
		), 5},
		"pod resources take precedence": {applycorev1.PodSpec().
			WithResources(
				applycorev1.ResourceRequirements().WithLimits(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("800m")}),
			).
			WithContainers(container("600m"), container("800m")).
			WithInitContainers(container("600m")), 2},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, PodVCPUCount(tc.spec))
		})
	}
}

func TestIsContrastWorkload(t *testing.T) {
	testCases := map[string]struct {
		runtimeClass string
		want         bool
	}{
		"no runtime class": {
			runtimeClass: "",
			want:         false,
		},
		"non-contrast runtime class": {
			runtimeClass: "foobar",
			want:         false,
		},
		"contrast-cc": {
			runtimeClass: "contrast-cc",
			want:         true,
		},
		"contrast-cc-metal-qemu-snp": {
			runtimeClass: "contrast-cc-metal-qemu-snp",
			want:         true,
		},
		"contrast-insecure": {
			runtimeClass: "contrast-insecure",
			want:         true,
		},
		"contrast-insecure-metal-qemu": {
			runtimeClass: "contrast-insecure-metal-qemu",
			want:         true,
		},
	}

	resourceTypes := []any{
		applycorev1.Pod("test", ""),
		applyappsv1.Deployment("test", "").WithSpec(applyappsv1.DeploymentSpec().WithTemplate(applycorev1.PodTemplateSpec())),
		applyappsv1.StatefulSet("test", "").WithSpec(applyappsv1.StatefulSetSpec().WithTemplate(applycorev1.PodTemplateSpec())),
		applyappsv1.DaemonSet("test", "").WithSpec(applyappsv1.DaemonSetSpec().WithTemplate(applycorev1.PodTemplateSpec())),
	}

	for name, tc := range testCases {
		for _, resource := range resourceTypes {
			t.Run(fmt.Sprintf("%s-%T", name, resource), func(t *testing.T) {
				spec := applycorev1.PodSpec()
				if tc.runtimeClass != "" {
					spec.WithRuntimeClassName(tc.runtimeClass)
				}
				resource = MapPodSpec(resource, func(*applycorev1.PodSpecApplyConfiguration) *applycorev1.PodSpecApplyConfiguration {
					return spec
				})
				assert.Equal(t, tc.want, IsContrastWorkload(resource))
			})
		}
	}
}

func TestPodGPUCount(t *testing.T) {
	container := func(res map[corev1.ResourceName]resource.Quantity) *applycorev1.ContainerApplyConfiguration {
		return applycorev1.Container().WithResources(applycorev1.ResourceRequirements().WithLimits(corev1.ResourceList(res)))
	}
	testCases := map[string]struct {
		spec *applycorev1.PodSpecApplyConfiguration
		want int64
	}{
		"no limits": {
			spec: applycorev1.PodSpec().WithContainers(applycorev1.Container()),
		},
		"main 1 GPU": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("1")}),
				),
			want: 1,
		},
		"main 8 GPUs": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("8")}),
				),
			want: 8,
		},
		"init 1 GPU": {
			spec: applycorev1.PodSpec().
				WithInitContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("1")}),
				),
		},
		"init 1 GPU, main 2 GPU": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("2")}),
				).
				WithInitContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("1")}),
				),
			want: 2,
		},
		"multiple main containers": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("2")}),
					container(map[corev1.ResourceName]resource.Quantity{}),
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("6")}),
				),
			want: 8,
		},
		"sidecar 1 GPU, main 2 GPU": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("2")}),
				).
				WithInitContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("1")}).
						WithRestartPolicy(corev1.ContainerRestartPolicyAlways),
				),
			want: 3,
		},
		"heterogenous devices": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/H100": resource.MustParse("2")}),
					container(map[corev1.ResourceName]resource.Quantity{}),
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/B300": resource.MustParse("6")}),
				),
			want: 8,
		},
		"not-really-fractional GPU": {
			spec: applycorev1.PodSpec().
				WithContainers(
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("1.0")}),
					container(map[corev1.ResourceName]resource.Quantity{"nvidia.com/gpu": resource.MustParse("1000m")}),
				),
			want: 2,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			got, err := PodGPUCount(tc.spec)
			require.NoError(err)
			require.Equal(tc.want, got)
		})
	}
}
