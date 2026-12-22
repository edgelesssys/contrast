// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package kuberesource

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
)

func TestGPU(t *testing.T) {
	const gpuClass = "nvidia.com/GH100_H100_PCIE"

	require := require.New(t)
	assert := assert.New(t)

	resources := GPU("gpu-tester", gpuClass, 2, true)
	require.Len(resources, 1)

	tester, ok := resources[0].(*applyappsv1.DeploymentApplyConfiguration)
	require.True(ok, "expected a Deployment, got %T", resources[0])

	containers := tester.Spec.Template.Spec.Containers
	require.Len(containers, 3)

	for _, container := range containers {
		require.NotNil(container.Resources, "container %s has no resources", fromPtr(container.Name))
		require.NotNil(container.Resources.Limits, "container %s has no limits", fromPtr(container.Name))
		require.NotNil(container.Resources.Requests, "container %s has no requests", fromPtr(container.Name))
	}

	direct := containers[0]
	require.Equal("gpu-tester-direct", fromPtr(direct.Name))

	// Regression test: the gpu-tester-direct container needs memory request and limit in addition
	// to the extended resource limit.
	assert.Equal("500Mi", direct.Resources.Limits.Memory().String(),
		"gpu-tester-direct must retain its memory limit next to the GPU limit")
	assert.Equal("500Mi", direct.Resources.Requests.Memory().String())

	gpuLimit, ok := (*direct.Resources.Limits)[gpuClass]
	assert.True(ok, "gpu-tester-direct must request the GPU extended resource")
	assert.Equal("2", gpuLimit.String())
}
