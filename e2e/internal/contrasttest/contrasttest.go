// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build e2e

package contrasttest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/edgelesssys/contrast/apitypes"
	"github.com/edgelesssys/contrast/cli/cmd"
	"github.com/edgelesssys/contrast/e2e/internal/kubeclient"
	"github.com/edgelesssys/contrast/internal/constants"
	"github.com/edgelesssys/contrast/internal/cryptohelpers"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/edgelesssys/contrast/internal/userapi"
	"github.com/edgelesssys/contrast/sdk"
	"github.com/edgelesssys/contrast/sdk/apiv1"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/afero"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// Flags contains the parsed Flags for the test.
var Flags testFlags

// testFlags contains the flags for the test.
type testFlags struct {
	PlatformStr              string
	ImageReplacementsFile    string
	GenpolicyCachePath       string
	NamespaceFile            string
	NamespaceSuffix          string
	SyncTicketFile           string
	InsecureEnableDebugShell bool
}

// RegisterFlags registers the flags that are shared between all tests.
func RegisterFlags() {
	flag.StringVar(&Flags.ImageReplacementsFile, "image-replacements", "", "path to image replacements file")
	flag.StringVar(&Flags.GenpolicyCachePath, "genpolicy-cache-path", "", "path to the genpolicy image layer cache file")
	flag.StringVar(&Flags.NamespaceFile, "namespace-file", "", "file to store the namespace in")
	flag.StringVar(&Flags.NamespaceSuffix, "namespace-suffix", "", "suffix to append to the namespace")
	flag.StringVar(&Flags.PlatformStr, "platform", "", "Deployment platform")
	flag.StringVar(&Flags.SyncTicketFile, "sync-ticket-file", "", "file that contains the sync ticket")
	flag.BoolVar(&Flags.InsecureEnableDebugShell, "insecure-enable-debug-shell-access", false, "enable the debug shell service")
}

// ContrastTest is the Contrast test helper struct.
type ContrastTest struct {
	// inputs, usually filled by New()
	Namespace                      string
	WorkDir                        string
	ImageReplacements              map[string]string
	ImageReplacementsFile          string
	Platform                       platforms.Platform
	NamespaceFile                  string
	RuntimeClassName               string
	NodeInstallerImagePullerConfig []byte
	GHCRToken                      string
	Kubeclient                     *kubeclient.Kubeclient

	// DoNotUseCollateralProxy disables injection of collateral-proxy env vars + CA bundle into Contrast pods.
	// Used by the kds-pcs-downtime test.
	DoNotUseCollateralProxy bool

	// ManifestCompatibilityMode passes --manifest-compatibility-mode to contrast generate.
	ManifestCompatibilityMode bool

	// outputs of contrast subcommands
	meshCACertPEM []byte
	rootCACertPEM []byte
}

// New creates a new contrasttest.T object bound to the given test.
func New(t *testing.T) *ContrastTest {
	require := require.New(t)

	platform, err := platforms.FromString(Flags.PlatformStr)
	require.NoError(err)

	runtimeClass, err := kuberesource.ContrastRuntimeClass(platform)
	require.NoError(err)

	workDir := t.TempDir()
	t.Setenv(constants.CacheDirEnvVar, workDir)

	ct := &ContrastTest{
		Namespace:             MakeNamespace(t, Flags.NamespaceSuffix),
		WorkDir:               workDir,
		ImageReplacementsFile: Flags.ImageReplacementsFile,
		Platform:              platform,
		NamespaceFile:         Flags.NamespaceFile,
		RuntimeClassName:      *runtimeClass.Handler,
		Kubeclient:            kubeclient.NewForTest(t),
	}

	token := os.Getenv("CONTRAST_GHCR_READ")
	if token != "" {
		cfg := map[string]any{
			"registries": map[string]any{
				"ghcr.io.": map[string]string{
					"auth": base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "user-not-required-here:%s", token)),
				},
			},
		}
		imagePullerConfig, err := toml.Marshal(cfg)
		require.NoError(err)

		ct.GHCRToken = token
		ct.NodeInstallerImagePullerConfig = imagePullerConfig
	}

	return ct
}

// Init patches the given resources for the test environment and makes them available to Generate and Set.
func (ct *ContrastTest) Init(t *testing.T, resources []any) {
	require := require.New(t)

	f, err := os.Open(ct.ImageReplacementsFile)
	require.NoError(err, "Image replacements %s file not found", ct.ImageReplacementsFile)
	ct.ImageReplacements, err = kuberesource.ImageReplacementsFromFile(f)
	require.NoError(err, "Parsing image replacements from %s failed", ct.ImageReplacementsFile)

	// Create namespace
	namespace := kuberesource.Namespace(ct.Namespace)

	// Add sync ticket label if provided
	if ticket, err := os.ReadFile(Flags.SyncTicketFile); err == nil {
		namespace.WithLabels(map[string]string{
			"contrast.edgeless.systems/sync-ticket": strings.TrimSpace(string(ticket)),
		})
	} else {
		require.ErrorIs(err, os.ErrNotExist, "Reading sync ticket from %s failed", Flags.SyncTicketFile)
	}

	namespaceUnstr, err := kuberesource.ResourcesToUnstructured([]any{namespace})
	require.NoError(err)
	if ct.NamespaceFile != "" {
		file, err := os.OpenFile(ct.NamespaceFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		require.NoError(err)
		defer file.Close()
		_, err = file.WriteString(ct.Namespace + "\n")
		require.NoError(err)
	}
	// Creating a namespace should not take too long.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	err = ct.Kubeclient.Apply(ctx, namespaceUnstr...)
	cancel()
	require.NoError(err)

	t.Cleanup(func() {
		// Deleting the namespace may take some time due to pod cleanup, but we don't want to wait until the test times out.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		if t.Failed() {
			ct.Kubeclient.LogDebugInfo(ctx)
		}
	})

	// Prepare resources
	resources = kuberesource.PatchImages(resources, ct.ImageReplacements)
	resources = kuberesource.PatchDockerSecrets(resources, ct.Namespace, ct.GHCRToken)
	resources = kuberesource.PatchNamespaces(resources, ct.Namespace)
	resources = kuberesource.PatchCoordinatorMetrics(resources)
	resources = kuberesource.AddLogging(resources, "debug", "*")
	resources = kuberesource.PatchNodeSelector(resources)
	resources = ct.OverrideStorageClass(t, resources)
	unstructuredResources, err := kuberesource.ResourcesToUnstructured(resources)
	require.NoError(err)

	// Write resources to this test's tempdir.
	buf, err := kuberesource.EncodeUnstructured(unstructuredResources)
	require.NoError(err)
	require.NoError(os.WriteFile(path.Join(ct.WorkDir, "resources.yml"), buf, 0o644))

	ct.installRuntime(t, resources)
}

// OverrideStorageClass looks for a StorageClass with a well-known label and modifies the resources to use that class.
func (ct *ContrastTest) OverrideStorageClass(t *testing.T, resources []any) []any {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	storageClasses, err := ct.Kubeclient.Client.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{"ci.contrast.edgeless.systems/is-default-class": "true"}.String(),
	})
	require.NoError(t, err)
	if len(storageClasses.Items) == 0 {
		return resources
	}
	require.Len(t, storageClasses.Items, 1)
	return kuberesource.AddStorageClass(resources, storageClasses.Items[0].Name)
}

// Generate runs the contrast generate command and fails the test if the command fails.
func (ct *ContrastTest) Generate(t *testing.T) {
	require.NoError(t, ct.RunGenerate(t.Context()))
}

// RunGenerate runs the contrast generate command.
func (ct *ContrastTest) RunGenerate(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	args = append(args, ct.commonArgs()...)
	args = append(
		args,
		"--image-replacements", ct.ImageReplacementsFile,
		"--reference-values", ct.Platform.String(),
		fmt.Sprintf("--insecure-enable-debug-shell-access=%t", Flags.InsecureEnableDebugShell),
	)
	if Flags.GenpolicyCachePath != "" {
		args = append(args, "--genpolicy-cache-path", Flags.GenpolicyCachePath)
	}
	if !ct.DoNotUseCollateralProxy {
		args = append(args, "--collateral-proxy", kuberesource.CollateralProxyDefaultService)
	}
	if ct.ManifestCompatibilityMode {
		args = append(args, "--manifest-compatibility-mode")
	}
	args = append(args, ct.WorkDir)

	generate := cmd.NewGenerateCmd()
	generate.Flags().String("workspace-dir", "", "") // Make generate aware of root flags
	generate.Flags().String("log-level", "debug", "")
	generate.SetArgs(args)
	generate.SetOut(io.Discard)
	errBuf := &bytes.Buffer{}
	generate.SetErr(errBuf)

	if err := generate.ExecuteContext(ctx); err != nil {
		return errors.Join(fmt.Errorf("%s", errBuf), err)
	}
	patchRefValsFunc, err := PatchReferenceValues(ctx, ct.Kubeclient)
	if err != nil {
		return fmt.Errorf("getting func to patch reference values in manifest: %w", err)
	}
	if err := ct.RunPatchManifest(patchRefValsFunc); err != nil {
		return fmt.Errorf("patching manifest with reference values: %w", err)
	}
	return nil
}

// ManifestPath returns the full path to the manifest file used by this instance.
func (ct *ContrastTest) ManifestPath() string {
	return filepath.Join(ct.WorkDir, "manifest.json")
}

// PatchManifestFunc defines a function type allowing the given manifest to be modified.
type PatchManifestFunc func(manifest.Manifest) (manifest.Manifest, error)

// PatchManifest modifies the current manifest by executing a provided PatchManifestFunc on it. This function fails the test if it encounters an error.
func (ct *ContrastTest) PatchManifest(t *testing.T, patchFn PatchManifestFunc) {
	require.NoError(t, ct.RunPatchManifest(patchFn))
}

// RunPatchManifest modifies the current manifest by executing a provided PatchManifestFunc on it.
func (ct *ContrastTest) RunPatchManifest(patchFn PatchManifestFunc) error {
	manifestBytes, err := os.ReadFile(ct.ManifestPath())
	if err != nil {
		return err
	}
	var m manifest.Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return err
	}
	patchedManifest, err := patchFn(m)
	if err != nil {
		return fmt.Errorf("patching manifest: %w", err)
	}
	manifestBytes, err = json.Marshal(patchedManifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(ct.ManifestPath(), manifestBytes, 0o644); err != nil {
		return err
	}
	return nil
}

// PatchReferenceValues returns a PatchManifestFunc which modifies the reference values in a manifest
// based on the 'bm-tcb-specs' ConfigMap persistently stored in the 'default' namespace.
func PatchReferenceValues(ctx context.Context, k *kubeclient.Kubeclient) (PatchManifestFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	configMap, err := k.Client.CoreV1().ConfigMaps("default").Get(ctx, "bm-tcb-specs", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting ConfigMap bm-tcb-specs: %w", err)
	}
	var patches manifest.ReferenceValuePatches
	if err := json.Unmarshal([]byte(configMap.Data["specs"]), &patches); err != nil {
		return nil, fmt.Errorf("unmarshaling patches: %w", err)
	}
	return func(m manifest.Manifest) (manifest.Manifest, error) {
		if err := m.ReferenceValues.Patch(patches); err != nil {
			return m, err
		}
		m.ReferenceValues.PurgeEmpty()
		return m, nil
	}, nil
}

// Apply the generated resources to the Kubernetes test environment.
func (ct *ContrastTest) Apply(t *testing.T) {
	require := require.New(t)

	ymlFiles, err := fs.Glob(os.DirFS(ct.WorkDir), "*.yml")
	require.NoError(err)
	yamlFiles, err := fs.Glob(os.DirFS(ct.WorkDir), "*.yaml")
	require.NoError(err)
	yamlFiles = append(yamlFiles, ymlFiles...)
	var files []string
	for _, file := range yamlFiles {
		files = append(files, path.Join(ct.WorkDir, file))
	}

	require.NoError(err)
	for _, file := range files {
		yaml, err := os.ReadFile(file)
		require.NoError(err)
		ct.ApplyFromYAML(t, yaml)
	}
}

// ApplyFromYAML applies the given YAML to the Kubernetes test environment.
func (ct *ContrastTest) ApplyFromYAML(t *testing.T, yaml []byte) {
	require := require.New(t)

	objects, err := kuberesource.UnmarshalUnstructuredK8SResource(yaml)
	require.NoError(err)

	ctx, cancel := context.WithTimeout(t.Context(), 1*time.Minute)
	defer cancel()

	require.NoError(ct.Kubeclient.Apply(ctx, objects...))
}

// RunSet runs the contrast set subcommand with the given arguments.
func (ct *ContrastTest) RunSet(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return ct.runOnceAgainstCoordinator(ctx, cmd.NewSetCmd(), append(args, ct.WorkDir)...)
}

// RunSetHTTP runs the contrast set subcommand with the given arguments through the Coordinator's HTTP API,
// pinning the given minimum API version.
func (ct *ContrastTest) RunSetHTTP(ctx context.Context, minimumAPIVersion string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	httpEndpointArgs := func(addr string) []string {
		return []string{"--coordinator-http", "http://" + addr, "--minimum-api-version", minimumAPIVersion}
	}
	// Setting a manifest must not be repeated, see [ContrastTest.runOnceAgainstCoordinator].
	return ct.runAgainstCoordinatorWith(ctx, ct.Kubeclient.WithForwardedPortOnce, apitypes.Port, httpEndpointArgs, cmd.NewSetCmd(), append(args, ct.WorkDir)...)
}

// RunRecoverHTTP runs the contrast recover subcommand through the Coordinator's HTTP API,
// pinning the given minimum API version.
func (ct *ContrastTest) RunRecoverHTTP(ctx context.Context, minimumAPIVersion string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	httpEndpointArgs := func(addr string) []string {
		return []string{"--coordinator-http", "http://" + addr, "--minimum-api-version", minimumAPIVersion}
	}
	// Recovery must not be repeated, see [ContrastTest.runOnceAgainstCoordinator].
	return ct.runAgainstCoordinatorWith(ctx, ct.Kubeclient.WithForwardedPortOnce, apitypes.Port, httpEndpointArgs, cmd.NewRecoverCmd())
}

// Set runs the contrast set subcommand and fails the test if it is not successful.
func (ct *ContrastTest) Set(t *testing.T) {
	require.NoError(t, ct.RunSet(t.Context()))
}

// RunVerify runs the contrast verify subcommand.
func (ct *ContrastTest) RunVerify(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	if err := ct.runAgainstCoordinator(ctx, cmd.NewVerifyCmd()); err != nil {
		return err
	}

	var err error
	ct.meshCACertPEM, err = os.ReadFile(path.Join(ct.WorkDir, "verify", "mesh-ca.pem"))
	if err != nil {
		return fmt.Errorf("no mesh ca cert: %w", err)
	}
	ct.rootCACertPEM, err = os.ReadFile(path.Join(ct.WorkDir, "verify", "coordinator-root-ca.pem"))
	if err != nil {
		return fmt.Errorf("no root ca cert: %w", err)
	}

	// Test the HTTP API attestation endpoint, too.
	state, err := ct.AttestViaSDK(ctx, "", nil)
	if err != nil {
		return err
	}

	expectedManifest, err := os.ReadFile(ct.ManifestPath())
	if err != nil {
		return fmt.Errorf("reading manifest from workspace: %w", err)
	}
	manifest := state.Manifests[len(state.Manifests)-1]
	if !bytes.Equal(expectedManifest, manifest) {
		return fmt.Errorf("manifests don't match.\nExpected:\n%s\nActual:\n%s", string(expectedManifest), string(manifest))
	}
	if !bytes.Equal(ct.rootCACertPEM, state.RootCA) {
		return fmt.Errorf("root CA certs don't match.\nExpected:\n%s\nActual:\n%s", string(ct.rootCACertPEM), string(state.RootCA))
	}
	if !bytes.Equal(ct.meshCACertPEM, state.MeshCA) {
		return fmt.Errorf("mesh CA certs don't match.\nExpected:\n%s\nActual:\n%s", string(ct.meshCACertPEM), string(state.MeshCA))
	}

	return nil
}

// AttestViaSDK fetches an attestation from the Coordinator's HTTP API with the SDK and validates it.
//
// If apiVersion is empty, it uses the unversioned endpoint. Otherwise, it negotiates the API version with the Coordinator,
// which must result in apiVersion.
// If configure is set, it's applied to the SDK client before the attestation is fetched.
func (ct *ContrastTest) AttestViaSDK(ctx context.Context, apiVersion string, configure func(*sdk.Client) *sdk.Client) (*sdk.CoordinatorState, error) {
	cacheDir := os.Getenv(constants.CacheDirEnvVar)
	if cacheDir == "" {
		return nil, fmt.Errorf("contrasttest.New should have set env var %q, but it's empty", constants.CacheDirEnvVar)
	}
	nonce, err := cryptohelpers.GenerateRandomBytes(cryptohelpers.RNGLengthDefault)
	if err != nil {
		return nil, fmt.Errorf("generating nonce: %w", err)
	}
	var client *sdk.Client
	var serializedAttestation []byte
	err = ct.Kubeclient.WithForwardedPort(ctx, ct.Namespace, "port-forwarder-coordinator", apitypes.Port, func(addr string) error {
		client = sdk.New(fmt.Sprintf("http://%s", addr)).WithFSStore(afero.NewBasePathFs(afero.NewOsFs(), cacheDir))
		if configure != nil {
			client = configure(client)
		}
		if apiVersion != "" {
			negotiated, err := client.NegotiateAPIVersion(ctx)
			if err != nil {
				return fmt.Errorf("negotiating API version: %w", err)
			}
			if negotiated != apiVersion {
				return fmt.Errorf("negotiated API version %q, want %q", negotiated, apiVersion)
			}
		}
		var resp []byte
		switch apiVersion {
		case "":
			resp, err = client.GetAttestation(ctx, nonce)
		case apiv1.Version:
			resp, err = client.V1().GetAttestation(ctx, nonce)
		default:
			return fmt.Errorf("API version %q isn't supported by the test", apiVersion)
		}
		if err != nil {
			return fmt.Errorf("getting attestation: %w", err)
		}
		serializedAttestation = resp
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("calling HTTP API: %w", err)
	}

	var state *sdk.CoordinatorState
	err = ct.withForwardedCollateralProxy(ctx, ct.Kubeclient.WithForwardedPort, func(proxyBaseURL string) error {
		client = client.WithCollateralProxy(proxyBaseURL)
		switch apiVersion {
		case "":
			var err error
			state, err = client.ValidateAttestation(ctx, nonce, serializedAttestation)
			return err
		default:
			v1State, err := client.V1().ValidateAttestation(ctx, nonce, serializedAttestation)
			if err != nil {
				return err
			}
			state = (*sdk.CoordinatorState)(v1State)
			return nil
		}
	})
	if err != nil {
		return nil, fmt.Errorf("validating attestation: %w", err)
	}
	return state, nil
}

// Verify runs the contrast verify subcommand and fails the test if it is not successful.
func (ct *ContrastTest) Verify(t *testing.T) {
	require.NoError(t, ct.RunVerify(t.Context()))
}

// Recover runs the contrast recover subcommand and fails the test if it is not successful.
func (ct *ContrastTest) Recover(t *testing.T) {
	require.NoError(t, ct.runAgainstCoordinator(t.Context(), cmd.NewRecoverCmd()))
}

// RunRecover runs the contrast recover subcommand.
func (ct *ContrastTest) RunRecover(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return ct.runAgainstCoordinator(ctx, cmd.NewRecoverCmd())
}

// RunSign runs the contrast sign subcommand.
func (ct *ContrastTest) RunSign(ctx context.Context, args ...string) error {
	cmd := cmd.NewSignCmd()
	cmd.Flags().String("workspace-dir", "", "")
	cmd.Flags().String("log-level", "debug", "")
	cmd.SetArgs(append(ct.commonArgs(), args...))
	cmd.SetOut(io.Discard)
	errBuf := &bytes.Buffer{}
	cmd.SetErr(errBuf)

	if err := cmd.ExecuteContext(ctx); err != nil {
		return fmt.Errorf("running %q: %s", cmd.Use, errBuf)
	}
	return nil
}

// MeshCACert returns a CertPool that contains the coordinator mesh CA cert.
func (ct *ContrastTest) MeshCACert() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ct.meshCACertPEM)
	return pool
}

// RootCACert returns a CertPool that contains the coordinator root CA cert.
func (ct *ContrastTest) RootCACert() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ct.rootCACertPEM)
	return pool
}

func (ct *ContrastTest) commonArgs() []string {
	return []string{
		"--workspace-dir", ct.WorkDir,
	}
}

// installRuntime initializes the kubernetes runtime class for the test.
func (ct *ContrastTest) installRuntime(t *testing.T, resources []any) {
	require := require.New(t)

	ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(3*time.Minute))
	defer cancel()

	clusterSpecificResources := ct.getClusterResources(ctx, t)

	if len(clusterSpecificResources) > 0 {
		clusterSpecificResources = kuberesource.PatchNamespaces(clusterSpecificResources, ct.Namespace)
		unstructured, err := kuberesource.ResourcesToUnstructured(clusterSpecificResources)
		require.NoError(err)
		require.NoError(ct.Kubeclient.Apply(ctx, unstructured...))
	}

	requiredPlatforms := kuberesource.PlatformCollection{}
	requiredPlatforms.Add(ct.Platform)
	require.NoError(requiredPlatforms.AddFromResources(resources))
	resources, err := requiredPlatforms.Runtimes()
	require.NoError(err)
	resources, err = kuberesource.PatchNodeInstallers(resources, ct.Platform)
	require.NoError(err)
	resources = kuberesource.PatchImages(resources, ct.ImageReplacements)
	resources = kuberesource.PatchNamespaces(resources, ct.Namespace)
	resources = kuberesource.PatchDockerSecrets(resources, ct.Namespace, ct.GHCRToken)

	unstructuredResources, err := kuberesource.ResourcesToUnstructured(resources)
	require.NoError(err)

	require.NoError(ct.Kubeclient.Apply(ctx, unstructuredResources...))

	for _, r := range unstructuredResources {
		if r.GetKind() != "DaemonSet" {
			continue
		}

		require.NoError(ct.Kubeclient.WaitForDaemonSet(ctx, ct.Namespace, r.GetName()))
	}
}

func (ct *ContrastTest) getClusterResources(ctx context.Context, t *testing.T) []any {
	const (
		namespace                  = "default"
		registrySecretName         = "contrast-e2e-registry-auth"
		registrySecretKey          = "contrast-imagepuller.toml"
		nodeinstallerConfigMapName = "contrast-e2e-nodeinstaller-config"
	)
	var allResources []any

	cm, err := ct.Kubeclient.Client.CoreV1().ConfigMaps(namespace).Get(ctx, nodeinstallerConfigMapName, metav1.GetOptions{})
	if err == nil {
		newCm, err := kuberesource.NodeInstallerTargetConfig("empty")
		require.NoError(t, err)
		newCm.Data = cm.Data
		allResources = append(allResources, newCm)
	} else if apierrors.IsNotFound(err) {
		t.Logf("Could not fetch ConfigMap %s/%s, continuing with defaults: %v", namespace, nodeinstallerConfigMapName, err)
	} else {
		require.NoError(t, err)
	}

	secret, err := ct.Kubeclient.Client.CoreV1().Secrets(namespace).Get(ctx, registrySecretName, metav1.GetOptions{})
	if err == nil {
		toml, ok := secret.Data[registrySecretKey]
		require.Truef(t, ok, "Secret %s/%s does not contain the required key %s", namespace, registrySecretName, registrySecretKey)
		allResources = append(allResources, kuberesource.NodeInstallerImagePullerSecret(ct.Namespace, toml))
	} else if apierrors.IsNotFound(err) {
		t.Logf("Could not fetch Secret %s/%s, falling back to configuration from environment", namespace, registrySecretName)
		if len(ct.NodeInstallerImagePullerConfig) > 0 {
			allResources = append(allResources, kuberesource.NodeInstallerImagePullerSecret(ct.Namespace, ct.NodeInstallerImagePullerConfig))
		} else {
			t.Logf("Could not configure registry auth from environment, proceeding unauthenticated")
		}
	} else {
		require.NoError(t, err)
	}
	return allResources
}

const (
	collateralProxyNamespace  = "default"
	collateralProxyPodName    = "collateral-proxy-0"
	collateralProxyRemotePort = "80"
)

// portForwarder forwards a port of a pod and invokes the func with the local address, see [kubeclient.Kubeclient.WithForwardedPort].
type portForwarder func(ctx context.Context, namespace, podName, remotePort string, f func(addr string) error) error

func (ct *ContrastTest) withForwardedCollateralProxy(ctx context.Context, forward portForwarder, f func(proxyBaseURL string) error) error {
	if ct.DoNotUseCollateralProxy {
		return f("")
	}
	return forward(ctx, collateralProxyNamespace, collateralProxyPodName, collateralProxyRemotePort, func(proxyAddr string) error {
		return f("http://" + proxyAddr)
	})
}

// runAgainstCoordinator forwards the coordinator port and executes the command against it.
//
// The command is repeated if port-forwarding fails, so it must be safe to repeat, see [ContrastTest.runOnceAgainstCoordinator].
func (ct *ContrastTest) runAgainstCoordinator(ctx context.Context, cmd *cobra.Command, args ...string) error {
	return ct.runAgainstCoordinatorWith(ctx, ct.Kubeclient.WithForwardedPort, userapi.Port, grpcEndpointArgs, cmd, args...)
}

// runOnceAgainstCoordinator is like [ContrastTest.runAgainstCoordinator], but executes the command at most once.
// Use it for commands that change the state of the Coordinator and can't be repeated, like `contrast set` over gRPC.
func (ct *ContrastTest) runOnceAgainstCoordinator(ctx context.Context, cmd *cobra.Command, args ...string) error {
	return ct.runAgainstCoordinatorWith(ctx, ct.Kubeclient.WithForwardedPortOnce, userapi.Port, grpcEndpointArgs, cmd, args...)
}

// grpcEndpointArgs returns the arguments that point a command to the Coordinator's gRPC API at addr.
func grpcEndpointArgs(addr string) []string {
	// Go never uses a proxy for connections to localhost. To enable proxy tests, replace localhost with 0.0.0.0.
	return []string{"--coordinator", strings.Replace(addr, "localhost", "0.0.0.0", 1)}
}

// runAgainstCoordinatorWith forwards the Coordinator's remotePort with forward and executes the command against it.
// endpointArgs returns the arguments that point the command to the forwarded address.
func (ct *ContrastTest) runAgainstCoordinatorWith(ctx context.Context, forward portForwarder, remotePort string, endpointArgs func(addr string) []string, cmd *cobra.Command, args ...string) error {
	if err := ct.Kubeclient.WaitForCoordinator(ctx, ct.Namespace); err != nil {
		return fmt.Errorf("waiting for coordinator: %w", err)
	}

	if err := ct.Kubeclient.WaitForPod(ctx, ct.Namespace, "port-forwarder-coordinator"); err != nil {
		return fmt.Errorf("waiting for port-forwarder-coordinator: %w", err)
	}

	// Make the subcommand aware of the persistent flags.
	// Do it outside the closure because declaring a flag twice panics.
	cmd.Flags().String("workspace-dir", "", "")
	cmd.Flags().String("log-level", "debug", "")

	return ct.withForwardedCollateralProxy(ctx, forward, func(proxyBaseURL string) error {
		return forward(ctx, ct.Namespace, "port-forwarder-coordinator", remotePort, func(addr string) error {
			cmdArgs := append(ct.commonArgs(), endpointArgs(addr)...)
			if proxyBaseURL != "" {
				cmdArgs = append(cmdArgs, "--collateral-proxy", proxyBaseURL)
			}
			cmd.SetArgs(append(cmdArgs, args...))
			cmd.SetOut(io.Discard)
			errBuf := &bytes.Buffer{}
			cmd.SetErr(errBuf)

			if err := cmd.ExecuteContext(ctx); err != nil {
				return fmt.Errorf("running %q: %s", cmd.Use, errBuf)
			}
			return nil
		})
	})
}

// FactorPlatformTimeout returns a timeout that is adjusted for the platform.
// Baseline is AKS.
func (ct *ContrastTest) FactorPlatformTimeout(timeout time.Duration) time.Duration {
	switch ct.Platform {
	case platforms.MetalQEMUSNP, platforms.MetalQEMUTDX, platforms.MetalQEMUSNPGPU, platforms.MetalQEMUTDXGPU:
		return 2 * timeout
	default:
		panic(fmt.Sprintf("FactorPlatformTimeout not configured for platform %q", ct.Platform))
	}
}

// MakeNamespace creates a namespace string using a given *testing.T.
func MakeNamespace(t *testing.T, namespaceSuffix string) string {
	var namespaceParts []string

	// First part(s) are consist of all valid characters in the lower case test name.
	re := regexp.MustCompile("[a-z0-9-]+")
	namespaceParts = append(namespaceParts, re.FindAllString(strings.ToLower(t.Name()), -1)...)

	// Append some randomness
	buf := make([]byte, 4)
	n, err := rand.Reader.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 4, n)

	namespaceParts = append(namespaceParts, fmt.Sprintf("%x", buf))

	return strings.Join(namespaceParts, "-") + namespaceSuffix
}
