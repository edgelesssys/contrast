// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

// runs-on: Metal-QEMU-SNP
// test-if: path:internal/manifest
// test-if: path:cli/cmd/generate.go

//go:build e2e

package manifestcompatibility

import (
	"context"
	"flag"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/edgelesssys/contrast/e2e/internal/contrasttest"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/stretchr/testify/require"
)

func TestManifestCompatibility(t *testing.T) {
	platform, err := platforms.FromString(contrasttest.Flags.PlatformStr)
	require.NoError(t, err)
	if !platforms.IsSNP(platform) {
		t.Skip()
	}

	require := require.New(t)
	ct := contrasttest.New(t)
	ct.ManifestCompatibilityMode = true

	runtimeHandler, err := manifest.RuntimeHandler(platform)
	require.NoError(err)
	resources := kuberesource.OpenSSL()
	resources = append(resources, kuberesource.CoordinatorBundle()...)
	resources = kuberesource.PatchRuntimeHandlers(resources, runtimeHandler)
	resources = kuberesource.AddPortForwarders(resources)
	ct.Init(t, resources)

	require.True(t.Run("generate", ct.Generate), "contrast generate needs to succeed for subsequent tests")
	var refVals manifest.ReferenceValues
	ct.PatchManifest(t, func(m manifest.Manifest) (manifest.Manifest, error) {
		refVals = m.ReferenceValues
		return m, nil
	})
	if !slices.ContainsFunc(refVals.AllSNP(), func(v manifest.SNPReferenceValues) bool { return v.ProductName == manifest.Turin }) {
		t.Skip("no Turin reference values for this runner")
	}
	require.NotEmpty(refVals.SNPTurin)
	require.Empty(refVals.SNP, "Turin reference values must only be in snpTurin")

	require.True(t.Run("apply", ct.Apply), "Kubernetes resources need to be applied for subsequent tests")
	require.True(t.Run("set", ct.Set), "contrast set needs to succeed for subsequent tests")
	require.True(t.Run("contrast verify", ct.Verify), "contrast verify needs to succeed for subsequent tests")

	ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(5*time.Minute))
	defer cancel()
	require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "openssl-backend"))
	require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "openssl-frontend"))
}

func TestMain(m *testing.M) {
	contrasttest.RegisterFlags()
	flag.Parse()

	os.Exit(m.Run())
}
