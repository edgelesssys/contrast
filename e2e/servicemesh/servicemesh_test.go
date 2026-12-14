// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

// test-if: path:service-mesh

//go:build e2e

package servicemesh

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/edgelesssys/contrast/e2e/internal/contrasttest"
	"github.com/edgelesssys/contrast/e2e/internal/kubeclient"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
)

// TestIngressEgress tests that the ingress and egress proxies work as configured.
func TestIngressEgress(t *testing.T) {
	platform, err := platforms.FromString(contrasttest.Flags.PlatformStr)
	require.NoError(t, err)
	ct := contrasttest.New(t)

	runtimeHandler, err := manifest.RuntimeHandler(platform)
	require.NoError(t, err)

	resources := kuberesource.Emojivoto(kuberesource.ServiceMeshIngressEgress)

	// Emojivoto's curl is too old for hybrid key exchange. Add another container
	// with a recent curl from which we can initiate connections to peers, while still
	// testing the web pod's configuration.
	const curlContainer = "curl"
	for _, resource := range resources {
		if deployment, ok := resource.(*applyappsv1.DeploymentApplyConfiguration); ok && *deployment.Name == "web" {
			deployment.Spec.Template.Spec.WithContainers(kuberesource.Container().
				WithName(curlContainer).
				WithImage("quay.io/curl/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c").
				WithCommand("sleep", "inf").
				// The initializer writes key.pem as root with mode 0400.
				WithSecurityContext(kuberesource.SecurityContext().WithRunAsUser(0)).
				WithResources(kuberesource.ResourceRequirements().WithMemoryLimitAndRequest(32)))
		}
	}

	coordinator := kuberesource.CoordinatorBundle()

	resources = append(resources, coordinator...)

	resources = kuberesource.PatchRuntimeHandlers(resources, runtimeHandler)

	// Add dummy egress annotation in voting pod with no ingress for the
	// "egress annotation alone causes ingress to activate" test.
	serviceMeshAnnotations := map[string]string{
		kuberesource.SmEgressConfigAnnotationKey: "dummy#127.137.0.2:8200#coordinator:8200",
	}
	resources = kuberesource.PatchReplaceServiceMesh(resources, serviceMeshAnnotations, kuberesource.HasNameLabel("voting"))

	// Open service mesh admin port in emoji pod for the "admin interface is available" test.
	serviceMeshAnnotations = map[string]string{
		kuberesource.SmIngressConfigAnnotationKey: "envoy#9901#true",
	}
	resources = kuberesource.PatchReplaceServiceMesh(resources, serviceMeshAnnotations, kuberesource.HasNameLabel("emoji"))
	resources = kuberesource.PatchServiceMeshAdminInterface(resources, 9901, kuberesource.HasNameLabel("emoji"))

	resources = kuberesource.AddPortForwarders(resources)

	ct.Init(t, resources)

	require.True(t, t.Run("generate", ct.Generate), "contrast generate needs to succeed for subsequent tests")

	require.True(t, t.Run("apply", ct.Apply), "Kubernetes resources need to be applied for subsequent tests")

	require.True(t, t.Run("set", ct.Set), "contrast set needs to succeed for subsequent tests")
	require.True(t, t.Run("contrast verify", ct.Verify), "contrast verify needs to succeed for subsequent tests")

	require.True(t, t.Run("deployments become available", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(2*time.Minute))
		defer cancel()

		ensureReady(ctx, t, ct)
	}), "deployments need to be ready for subsequent tests")

	testCases := map[string]struct {
		pool   *x509.CertPool
		groups []tls.CurveID
		want   tls.CurveID
	}{
		"coordinator root": {
			pool:   ct.RootCACert(),
			groups: nil,
			want:   tls.X25519MLKEM768,
		},
		"prefer hybrid": {
			pool:   ct.MeshCACert(),
			groups: []tls.CurveID{tls.CurveP384, tls.X25519MLKEM768},
			want:   tls.X25519MLKEM768,
		},
		"P-384 fallback": {
			pool:   ct.MeshCACert(),
			groups: []tls.CurveID{tls.CurveP384},
			want:   tls.CurveP384,
		},
	}
	for name, tc := range testCases {
		t.Run("go dial web/"+name, func(t *testing.T) {
			require := require.New(t)

			ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(1*time.Minute))
			defer cancel()
			ensureReady(ctx, t, ct)

			require.NoError(ct.Kubeclient.WithForwardedPort(ctx, ct.Namespace, "port-forwarder-web-svc", "443", func(addr string) error {
				tlsConf := &tls.Config{RootCAs: tc.pool, ServerName: "web", CurvePreferences: tc.groups}
				hc := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConf}}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://%s/", addr), http.NoBody)
				if !assert.NoError(t, err) {
					return nil
				}
				resp, err := hc.Do(req)
				if err != nil {
					return err
				}
				resp.Body.Close()
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, tc.want, resp.TLS.CurveID)
				return nil
			}))
		})
	}

	t.Run("client certificates are required if not explicitly disabled", func(t *testing.T) {
		require := require.New(t)

		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(1*time.Minute))
		defer cancel()
		ensureReady(ctx, t, ct)

		c := kubeclient.NewForTest(t)

		webPods, err := c.PodsFromDeployment(ctx, ct.Namespace, "web")
		require.NoError(err)
		require.Len(webPods, 1, "pod not found: %s/%s", ct.Namespace, "web")

		emojiConnection := net.JoinHostPort(c.FirstPodIP(ctx, t, ct.Namespace, "emoji"), "8801")

		// The emoji service does not have an ingress proxy configuration, so we expect all ingress
		// traffic to be proxied with mandatory mutual TLS.
		// This test also verifies that client connections are not affected by the ingress proxy,
		// because we're running the commands on a pod with enabled proxy.

		argv := []string{"curl", "-sS", "--cacert", "/contrast/tls-config/mesh-ca.pem", fmt.Sprintf("https://%s/metrics", emojiConnection)}
		stdout, stderr, err := c.ExecContainer(ctx, ct.Namespace, webPods[0].Name, curlContainer, argv)
		require.Error(err, "Expected call without client certificate to fail.\nstdout: %s\nstderr: %q", stdout, stderr)

		ctxForCurl, cancel := context.WithTimeout(ctx, 20*time.Second)
		t.Cleanup(cancel)
		argv = append(argv, "--cert", "/contrast/tls-config/certChain.pem", "--key", "/contrast/tls-config/key.pem")
		stdout, stderr, err = c.ExecRetry(ctxForCurl, ct.Namespace, webPods[0].Name, curlContainer, argv, 5*time.Second)
		require.NoError(err, "Expected call with client certificate to succeed.\nstdout: %s\nstderr: %q", stdout, stderr)

		// The P-384 fallback is limited to ingress without client authentication.
		argv = append(argv, "--curves", "P-384")
		_, stderr, err = c.ExecContainer(ctx, ct.Namespace, webPods[0].Name, curlContainer, argv)
		require.Error(err)
		require.Contains(stderr, "handshake failure")
	})

	t.Run("admin interface is available", func(t *testing.T) {
		require := require.New(t)

		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(1*time.Minute))
		defer cancel()
		ensureReady(ctx, t, ct)

		c := kubeclient.NewForTest(t)

		votingPods, err := c.PodsFromDeployment(ctx, ct.Namespace, "voting")
		require.NoError(err)
		require.Len(votingPods, 1, "pod not found: %s/%s", ct.Namespace, "voting")

		ctxForCurl, cancel := context.WithTimeout(ctx, 20*time.Second)
		t.Cleanup(cancel)
		argv := []string{"curl", "-fsS", net.JoinHostPort(c.FirstPodIP(ctx, t, ct.Namespace, "emoji"), "9901") + "/stats/prometheus"}
		stdout, stderr, err := c.ExecRetry(ctxForCurl, ct.Namespace, votingPods[0].Name, "voting-svc", argv, 5*time.Second)
		require.NoError(err, "Expected Service Mesh admin interface to be reachable.\nstdout: %s\nstderr: %q", stdout, stderr)
	})

	t.Run("voting works end-to-end", func(t *testing.T) {
		require := require.New(t)

		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(2*time.Minute))
		defer cancel()
		ensureReady(ctx, t, ct)

		c := kubeclient.NewForTest(t)

		// Verify that outbound traffic is proxied as expected by checking the number of total votes in the metrics.

		emojiPods, err := c.PodsFromDeployment(ctx, ct.Namespace, "emoji")
		require.NoError(err)
		require.Len(emojiPods, 1, "pod not found: %s/%s", ct.Namespace, "emoji")

		ticker := time.NewTicker(2 * time.Second)

		for {
			select {
			case <-ctx.Done():
				require.Fail("No successful grpc calls reported before context expired", ctx.Err())
			case <-ticker.C:
			}
			stdout, stderr, err := c.Exec(ctx, ct.Namespace, emojiPods[0].Name, []string{"curl", "-fsS", "localhost:8801/metrics"})
			if err != nil {
				t.Logf("Could not query grpc metrics: %v\nstderr:\n%s", err, stderr)
				continue
			}

			parser := expfmt.NewTextParser(model.LegacyValidation)
			metrics, err := parser.TextToMetricFamilies(strings.NewReader(stdout))
			require.NoError(err, "Reply from /metrics endpoint did not parse as metrics")

			const metricName = "grpc_server_handled_total"
			metricFamily, ok := metrics[metricName]
			if !ok {
				t.Log("grpc metrics not yet available")
				continue
			}

			total := 0.0
			for _, metric := range metricFamily.GetMetric() {
				for _, labelPair := range metric.GetLabel() {
					if labelPair.Name == nil || *labelPair.Name != "grpc_code" {
						continue
					}
					if labelPair.Value == nil || *labelPair.Value != "OK" {
						break
					}
					total += metric.GetCounter().GetValue()
				}
			}
			if total > 0 {
				break
			}
			t.Logf("No successful grpc calls reported yet.")
		}
	})

	t.Run("egress annotation alone causes ingress to activate", func(t *testing.T) {
		require := require.New(t)

		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(2*time.Minute))
		defer cancel()
		ensureReady(ctx, t, ct)

		c := kubeclient.NewForTest(t)

		votingPods, err := c.PodsFromDeployment(ctx, ct.Namespace, "voting")
		require.NoError(err)
		require.Len(votingPods, 1, "pod not found: %s/%s", ct.Namespace, "voting")

		stdout, stderr, err := c.ExecContainer(ctx, ct.Namespace, votingPods[0].Name, "contrast-service-mesh", []string{"sh", "-ec", "iptables-save; iptables-legacy-save"})
		require.NoError(err, "Could not dump iptables.\nstdout: %s\nstderr: %q", stdout, stderr)
		require.Empty(stderr)
		require.Contains(stdout, "-j TPROXY")
	})

	t.Run("ingress can be disabled explicitly", func(t *testing.T) {
		require := require.New(t)

		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(2*time.Minute))
		defer cancel()
		ensureReady(ctx, t, ct)

		c := kubeclient.NewForTest(t)

		voteBotPods, err := c.PodsFromDeployment(ctx, ct.Namespace, "vote-bot")
		require.NoError(err)
		require.Len(voteBotPods, 1, "pod not found: %s/%s", ct.Namespace, "vote-bot")

		stdout, stderr, err := c.ExecContainer(ctx, ct.Namespace, voteBotPods[0].Name, "contrast-service-mesh", []string{"sh", "-ec", "iptables-save; iptables-legacy-save"})
		require.NoError(err, "Could not dump iptables.\nstdout: %s\nstderr: %q", stdout, stderr)
		require.Empty(stderr)
		require.NotContains(stdout, "-j TPROXY")
	})
}

func TestMain(m *testing.M) {
	contrasttest.RegisterFlags()
	flag.Parse()

	os.Exit(m.Run())
}

func ensureReady(ctx context.Context, t *testing.T, ct *contrasttest.ContrastTest) {
	t.Helper()
	require := require.New(t)

	require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "vote-bot"))
	require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "emoji"))
	require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "voting"))
	require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, "web"))
}
