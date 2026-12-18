// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

// test-if: path:sdk
// test-if: path:apitypes
// test-if: path:coordinator/internal/httpapi
// test-if: path:coordinator/internal/userapi
// test-if: path:cli/cmd/set.go
// test-if: path:coordinator/internal/meshapi
// test-if: path:coordinator/internal/stateguard
// test-if: path:initializer

//go:build e2e

package apiversion

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/e2e/internal/contrasttest"
	"github.com/edgelesssys/contrast/internal/constants"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/edgelesssys/contrast/internal/userapi"
	"github.com/edgelesssys/contrast/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAPIVersion ensures the SDK speaks both the unversioned API and the versioned API.
func TestAPIVersion(t *testing.T) {
	platform, err := platforms.FromString(contrasttest.Flags.PlatformStr)
	require.NoError(t, err)
	runtimeHandler, err := manifest.RuntimeHandler(platform)
	require.NoError(t, err)

	ct := contrasttest.New(t)

	resources := kuberesource.CoordinatorBundle()
	resources = kuberesource.PatchRuntimeHandlers(resources, runtimeHandler)
	resources = kuberesource.AddPortForwarders(resources)
	ct.Init(t, resources)

	require.True(t, t.Run("generate", ct.Generate), "contrast generate needs to succeed for subsequent tests")
	require.True(t, t.Run("apply", ct.Apply), "Kubernetes resources need to be applied for subsequent tests")
	require.True(t, t.Run("set", ct.Set), "contrast set needs to succeed for subsequent tests")

	for name, tc := range map[string]struct {
		apiVersion string
		configure  func(*sdk.Client) *sdk.Client
		// wantPaths are the HTTP API endpoints the SDK must request, in order.
		wantPaths []string
		// wantTransitionSignature is set if the endpoint reports the latest transition signature.
		wantTransitionSignature bool
	}{
		"unversioned API": {
			wantPaths: []string{apitypesv1.LegacyAttestPath},
		},
		"v1 with a minimum API version": {
			apiVersion:              apitypesv1.Version,
			configure:               func(c *sdk.Client) *sdk.Client { return c.WithMinimumAPIVersion(apitypesv1.Version) },
			wantPaths:               []string{apitypes.CapabilitiesPath, apitypesv1.AttestPath},
			wantTransitionSignature: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(2*time.Minute))
			t.Cleanup(cancel)

			recorder := &pathRecorder{next: http.DefaultTransport}
			state, err := ct.AttestViaSDK(ctx, tc.apiVersion, func(c *sdk.Client) *sdk.Client {
				c = c.WithHTTPClient(&http.Client{Transport: recorder})
				if tc.configure != nil {
					c = tc.configure(c)
				}
				return c
			})
			require.NoError(err)

			assert.Equal(t, tc.wantPaths, recorder.get())
			require.NotEmpty(state.Manifests)
			assert.NotEmpty(t, state.RootCA)
			assert.NotEmpty(t, state.MeshCA)
			assert.NotEmpty(t, state.LatestTransitionHash)
			assert.Equal(t, tc.wantTransitionSignature, len(state.LatestTransitionSignature) != 0)
		})
	}
}

func TestSetManifestV1(t *testing.T) {
	platform, err := platforms.FromString(contrasttest.Flags.PlatformStr)
	require.NoError(t, err)
	runtimeHandler, err := manifest.RuntimeHandler(platform)
	require.NoError(t, err)

	ct := contrasttest.New(t)

	resources := kuberesource.CoordinatorBundle()
	resources = kuberesource.PatchRuntimeHandlers(resources, runtimeHandler)
	resources = kuberesource.AddPortForwarders(resources)
	ct.Init(t, resources)

	require.True(t, t.Run("generate", ct.Generate), "contrast generate needs to succeed for subsequent tests")
	require.True(t, t.Run("apply", ct.Apply), "Kubernetes resources need to be applied for subsequent tests")

	expectedManifest, err := os.ReadFile(ct.ManifestPath())
	require.NoError(t, err)

	attest := func(t *testing.T) *sdk.CoordinatorState {
		t.Helper()
		require := require.New(t)

		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(2*time.Minute))
		t.Cleanup(cancel)
		state, err := ct.AttestViaSDK(ctx, apitypesv1.Version, func(c *sdk.Client) *sdk.Client { return c.WithMinimumAPIVersion(apitypesv1.Version) })
		require.NoError(err)

		require.NotEmpty(state.Manifests)
		require.Equal(expectedManifest, state.Manifests[len(state.Manifests)-1])
		rootCA, err := os.ReadFile(filepath.Join(ct.WorkDir, "coordinator-root-ca.pem"))
		require.NoError(err)
		require.Equal(rootCA, state.RootCA)
		meshCA, err := os.ReadFile(filepath.Join(ct.WorkDir, "mesh-ca.pem"))
		require.NoError(err)
		require.Equal(meshCA, state.MeshCA)
		return state
	}

	var initialState *sdk.CoordinatorState
	require.True(t, t.Run("set initial manifest", func(t *testing.T) {
		require := require.New(t)

		require.NoError(ct.RunSetHTTP(t.Context(), apitypesv1.Version))
		initialState = attest(t)
		require.Len(initialState.Manifests, 1)

		// The seed shares must be in the format `contrast recover` reads.
		seedShares, err := os.ReadFile(filepath.Join(ct.WorkDir, "seed-shares.json"))
		require.NoError(err)
		var doc userapi.SeedShareDocument
		require.NoError(json.Unmarshal(seedShares, &doc))
		require.NotEmpty(doc.Salt)
		require.Len(doc.SeedShares, 1)
		// `contrast recover` must be able to decrypt the share with the seed share owner key.
		ownerKeyPEM, err := os.ReadFile(filepath.Join(ct.WorkDir, "seedshare-owner.pem"))
		require.NoError(err)
		ownerKey, err := manifest.ParseSeedshareOwnerPrivateKey(ownerKeyPEM)
		require.NoError(err)
		seed, err := manifest.DecryptSeedShare(ownerKey, doc.SeedShares[0])
		require.NoError(err)
		require.NotEmpty(seed)
	}), "setting the initial manifest needs to succeed for subsequent tests")

	t.Run("update manifest", func(t *testing.T) {
		require := require.New(t)

		// Setting the manifest takes the latest transition hash that `contrast verify` wrote to the workspace.
		require.NoError(ct.RunVerify(t.Context()))
		require.NoError(ct.RunSetHTTP(t.Context(), apitypesv1.Version))
		state := attest(t)
		require.Len(state.Manifests, 2)
		require.Equal(rootCAPublicKey(t, initialState.RootCA), rootCAPublicKey(t, state.RootCA))
		require.NotEqual(initialState.MeshCA, state.MeshCA)
	})
}

// TestMeshCertV1 ensures a workload whose initializer opts in gets a working mesh certificate over the HTTP API.
func TestMeshCertV1(t *testing.T) {
	platform, err := platforms.FromString(contrasttest.Flags.PlatformStr)
	require.NoError(t, err)
	runtimeHandler, err := manifest.RuntimeHandler(platform)
	require.NoError(t, err)

	ct := contrasttest.New(t)

	// The initializer needs the opt-in, which `contrast generate` doesn't offer, so the test injects it instead.
	var resources []any
	for _, resource := range kuberesource.PatchRuntimeHandlers(kuberesource.OpenSSL(), runtimeHandler) {
		initializer := kuberesource.Initializer("coordinator-ready."+ct.Namespace, kuberesource.MemoryProfileFull).
			WithEnv(kuberesource.NewEnvVar(constants.MeshCertHTTPEnvVar, "1"))
		if !ct.DoNotUseCollateralProxy {
			initializer.WithEnv(kuberesource.NewEnvVar(constants.CollateralProxyEnvVar, kuberesource.CollateralProxyDefaultService))
		}
		resource, err := kuberesource.AddInitializer(resource, initializer)
		require.NoError(t, err)
		resources = append(resources, resource)
	}
	resources = append(resources, kuberesource.PatchRuntimeHandlers(kuberesource.CoordinatorBundle(), runtimeHandler)...)
	resources = kuberesource.AddPortForwarders(resources)
	ct.Init(t, resources)

	require.True(t, t.Run("generate", func(t *testing.T) {
		require.NoError(t, ct.RunGenerate(t.Context(), "--skip-initializer"))
	}), "contrast generate needs to succeed for subsequent tests")
	require.True(t, t.Run("apply", ct.Apply), "Kubernetes resources need to be applied for subsequent tests")
	require.True(t, t.Run("set", ct.Set), "contrast set needs to succeed for subsequent tests")

	ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(5*time.Minute))
	t.Cleanup(cancel)
	require.NoError(t, ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "openssl-backend"))
	require.NoError(t, ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "openssl-frontend"))

	t.Run("initializer used HTTP", func(t *testing.T) {
		// Only the gRPC API delivers the root CA certificate.
		_, stderr, err := ct.Kubeclient.ExecDeployment(ctx, ct.Namespace, "openssl-frontend", []string{"/bin/sh", "-c", "test -s /contrast/tls-config/mesh-ca.pem && test ! -e /contrast/tls-config/coordinator-root-ca.pem"})
		require.NoError(t, err, "stderr: %q", stderr)
	})

	t.Run("peers accept certificates", func(t *testing.T) {
		// TLS 1.2 verifies the client certificate before the client finishes the handshake, so s_client fails if the backend rejects it.
		backendConnection := net.JoinHostPort(ct.Kubeclient.FirstPodIP(ctx, t, ct.Namespace, "openssl-backend"), "443")
		cmd := fmt.Sprintf("openssl s_client -tls1_2 -connect %s -verify_return_error -x509_strict -CAfile /contrast/tls-config/mesh-ca.pem -cert /contrast/tls-config/certChain.pem -key /contrast/tls-config/key.pem </dev/null", backendConnection)
		stdout, stderr, err := ct.Kubeclient.ExecDeployment(ctx, ct.Namespace, "openssl-frontend", []string{"/bin/sh", "-c", cmd})
		require.NoError(t, err, "stdout: %q\nstderr: %q", stdout, stderr)
	})
}

// rootCAPublicKey returns the public key of a PEM-encoded root CA certificate.
func rootCAPublicKey(t *testing.T, rootCA []byte) any {
	t.Helper()
	block, _ := pem.Decode(rootCA)
	require.NotNil(t, block, "root CA must be PEM-encoded")
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert.PublicKey
}

// pathRecorder records the paths of the requests sent through it.
type pathRecorder struct {
	next http.RoundTripper

	mu    sync.Mutex
	paths []string
}

func (r *pathRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.mu.Unlock()
	return r.next.RoundTrip(req)
}

func (r *pathRecorder) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paths
}

func TestMain(m *testing.M) {
	contrasttest.RegisterFlags()
	flag.Parse()

	os.Exit(m.Run())
}
