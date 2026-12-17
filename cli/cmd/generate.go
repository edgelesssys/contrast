// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edgelesssys/contrast/cli/genpolicy"
	"github.com/edgelesssys/contrast/cli/verifier"
	"github.com/edgelesssys/contrast/internal/constants"
	"github.com/edgelesssys/contrast/internal/idblock"
	"github.com/edgelesssys/contrast/internal/initdata"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/edgelesssys/contrast/internal/snp"
	"github.com/edgelesssys/go-sev-guest/abi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	applymetav1 "k8s.io/client-go/applyconfigurations/meta/v1"

	"github.com/distribution/reference"
	"github.com/spf13/cobra"
)

// NewGenerateCmd creates the contrast generate subcommand.
func NewGenerateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "generate [flags] paths...",
		Short: "generate policies and inject into Kubernetes resources",
		Long: `Generate policies and inject into the given Kubernetes resources.

This will add the Contrast Initializer and Contrast Service Mesh as init containers
to your workloads and then download the referenced container images to calculate the
dm-verity hashes of the image layers. In addition, the Rego policy will be used as
base and updated with the given settings file. For each container workload, the
policy is added as an annotation to the Kubernetes YAML.

The hashes of the policies are added to the manifest.

If the Kubernetes YAML contains a Contrast Coordinator pod whose policy differs from
the embedded default, the generated policy will be printed to stdout, alongside a
warning message on stderr. This hash needs to be passed to the set and verify
subcommands.`,
		RunE: withTelemetry(runGenerate),
	}
	cmd.SetOut(commandOut())

	cmd.Flags().StringP("policy", "p", rulesFilename, "path to policy (.rego) file")
	cmd.Flags().StringP("settings", "s", settingsFilename, "path to settings (.json) file")
	cmd.Flags().StringP("genpolicy-cache-path", "c", layersCacheFilename, "path to cache for the cache (.json) file containing the image layers")
	cmd.Flags().StringP("manifest", "m", manifestFilename, "path to manifest (.json) file")
	cmd.Flags().String(
		"reference-values", "",
		fmt.Sprintf(
			"set the default reference values used for attestation (one of: %s)",
			strings.Join(platforms.AllStrings(), ", "),
		),
	)
	cmd.Flags().StringArray("reference-value-patches", []string{},
		"add reference value patches to apply to the reference values (pass more than once to add multiple patch files)")
	must(cmd.Flags().MarkHidden("reference-value-patches"))
	cmd.Flags().Bool("purge-empty-reference-values", false, "purge reference values with missing values from the manifest. Caution advised!")
	must(cmd.Flags().MarkHidden("purge-empty-reference-values"))
	cmd.Flags().Bool("manifest-compatibility-mode", false, "write Turin reference values to a separate field, so that clients before v1.28 can parse the manifest")
	must(cmd.Flags().MarkHidden("manifest-compatibility-mode"))
	cmd.Flags().StringArrayP("add-workload-owner-key", "w", []string{workloadOwnerPEM},
		"add a workload owner key from a PEM file to the manifest (pass more than once to add multiple keys)")
	cmd.Flags().StringArray("add-seedshare-owner-key", []string{seedshareOwnerPEM},
		"add a seedshare owner key from a PEM file to the manifest (pass more than once to add multiple keys)")
	cmd.Flags().BoolP("disable-updates", "d", false, "prevent further updates of the manifest")
	cmd.Flags().String("image-replacements", "", "path to image replacements file")
	must(cmd.Flags().MarkHidden("image-replacements"))
	cmd.Flags().Bool("skip-initializer", false, "skip injection of Contrast Initializer")
	cmd.Flags().Bool("skip-service-mesh", false, "skip injection of Contrast service mesh sidecar")
	addCollateralProxyFlag(cmd)
	cmd.Flags().Bool("inject-image-store", false, "inject an ephemeral storage device to pull images onto instead of into memory")
	cmd.Flags().Bool("insecure-enable-debug-shell-access", false, "enable the debug shell service in the pod CVM to get access from container to guest VM")
	cmd.Flags().Bool("calculate-pod-memory", false, "calculate pod memory based on image layer sizes and container resource limits")
	cmd.Flags().StringP("output", "o", "", "output file for generated YAML")
	cmd.Flags().StringArray("insecure-registry", []string{}, "registries to access via plain HTTP instead of HTTPS (can be passed more than once)")
	if insecureRuntimesAllowed() {
		cmd.Flags().Bool("INSECURE", false, "allow generation for insecure (non-CC) runtimes")
	}
	must(cmd.MarkFlagFilename("policy", "rego"))
	must(cmd.MarkFlagFilename("settings", "json"))
	must(cmd.MarkFlagFilename("manifest", "json"))
	cmd.MarkFlagsMutuallyExclusive("add-workload-owner-key", "disable-updates")
	return cmd
}

func runGenerate(cmd *cobra.Command, args []string) error {
	flags, err := parseGenerateFlags(cmd)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	log, err := newCLILogger(cmd)
	if err != nil {
		return err
	}

	paths, err := findYamlFiles(args)
	if err != nil {
		return err
	}

	extraFile, err := os.CreateTemp("", "contrast-generate-extra-*.yml")
	if err != nil {
		return fmt.Errorf("create temp file for configmaps/secrets: %w", err)
	}
	defer os.Remove(extraFile.Name())

	fileMap, coordinatorNamespace, err := extractTargets(paths, extraFile, log)
	closeErr := extraFile.Close()
	if err != nil {
		return fmt.Errorf("extracting targets: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("closing temp file for configmaps/secrets: %w", closeErr)
	}

	verifiers := verifier.AllVerifiersBeforeGenerate(cmd)
	if err := runVerifiers(fileMap, verifiers); err != nil {
		return err
	}

	usedPlatforms, err := runtimeClassesFromUnstructured(fileMap)
	if err != nil {
		return fmt.Errorf("determining platforms used in deployment: %w", err)
	}
	if flags.referenceValuesPlatform != platforms.Unknown {
		usedPlatforms.Add(flags.referenceValuesPlatform)
	}

	if err := validateInsecurePlatforms(usedPlatforms, flags.allowInsecureRuntimes); err != nil {
		return err
	}

	// generate a manifest by checking if a manifest exists and using that,
	// or otherwise using a default.
	var mnf *manifest.Manifest
	existingManifest, err := os.ReadFile(flags.manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		// Manifest does not exist, create a new one
		mnf, err = manifest.Default(usedPlatforms.Platforms())
		if err != nil {
			return fmt.Errorf("create default manifest: %w", err)
		}
		if flags.referenceValuePatches != nil {
			if err := mnf.ReferenceValues.Patch(flags.referenceValuePatches); err != nil {
				return fmt.Errorf("patching reference values: %w", err)
			}
			if flags.purgeReferenceValues {
				mnf.ReferenceValues.PurgeEmpty()
			}
		}
	} else if err != nil {
		// Manifest exists but could not be read, return error
		return fmt.Errorf("read existing manifest: %w", err)
	} else {
		// Manifest exists and was read successfully, unmarshal and validate it
		if err := json.Unmarshal(existingManifest, &mnf); err != nil {
			return fmt.Errorf("unmarshal existing manifest: %w", err)
		}
		if err := mnf.Validate(); err != nil {
			return fmt.Errorf("validate existing manifest: %w", err)
		}
	}
	if err := validateInsecureManifest(mnf, flags.allowInsecureRuntimes); err != nil {
		return err
	}

	// Inject the APEIP (from the OVMF passed at build time) into every SNP
	// reference value entry. This allows SNPValidateOpts to derive launch
	// measurements for all vCPU counts at verify time without storing them all.
	// In unit tests the embedded ap-eip.hex is a placeholder, so we skip
	// using the value. This means we fall back to assuming the launch digest to be exact.
	if apEIP, err := parsedAPEIP(); err != nil {
		log.Warn("AP EIP not available; falling back to pre-computed launch digests", "err", err)
	} else {
		apEIPBytes := make([]byte, 4)
		binary.BigEndian.PutUint32(apEIPBytes, apEIP)
		for i := range mnf.ReferenceValues.SNP {
			mnf.ReferenceValues.SNP[i].APEIP = manifest.NewHexString(apEIPBytes)
		}
		for i := range mnf.ReferenceValues.SNPTurin {
			mnf.ReferenceValues.SNPTurin[i].APEIP = manifest.NewHexString(apEIPBytes)
		}
	}
	if flags.manifestCompatibilityMode {
		mnf.ReferenceValues.MoveTurinToSNPTurin()
	}

	var runtimeHandler string
	if flags.referenceValuesPlatform == platforms.Unknown {
		// Due to the pre generate verifiers, this code path should only be reachable when all resources have an explicit runtime class set.
		// The contrast-cc-unknown runtimeClassName should thus never end up in a generated resource.
		runtimeHandler = "contrast-cc-unknown"
	} else {
		runtimeHandler, err = manifest.RuntimeHandler(flags.referenceValuesPlatform)
		if err != nil {
			return fmt.Errorf("get runtime handler: %w", err)
		}
	}
	if err := patchTargets(fileMap, flags.imageReplacementsFile, runtimeHandler, coordinatorNamespace, flags, mnf, usedPlatforms); err != nil {
		return fmt.Errorf("patch targets: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "✔️ Patched targets")
	embedded, err := manifest.GetEmbeddedReferenceValues()
	if err != nil {
		return err
	}
	if err := selectTDXReferenceValues(fileMap, mnf, embedded); err != nil {
		return fmt.Errorf("selecting TDX reference values: %w", err)
	}

	if len(flags.insecureRegistries) > 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "⚠️ Using insecure registries for policy generation!")
	}

	if err := generatePolicies(cmd.Context(), flags, fileMap, extraFile.Name(), log); err != nil {
		return fmt.Errorf("generate policies: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "✔️ Generated workload policy annotations")

	initdataManipulators := []func(*applycorev1.PodSpecApplyConfiguration, *initdata.Initdata) error{
		addGPUCount,
	}
	if flags.insecureEnableDebugShell {
		fmt.Fprintln(cmd.OutOrStdout(), "⚠️ Insecure debug shell access enabled!")
		initdataManipulators = append(initdataManipulators, func(_ *applycorev1.PodSpecApplyConfiguration, id *initdata.Initdata) error {
			id.Data["contrast.insecure-debug"] = "true"
			id.Data["agent.toml"] = "log_level = \"debug\"\ndebug_console = true\ndebug_console_vport = 1026"
			return nil
		})
	}
	if err := manipulateInitdata(fileMap, initdataManipulators...); err != nil {
		return fmt.Errorf("manipulate initdata: %w", err)
	}

	policies, err := policiesFromKubeResources(fileMap)
	if err != nil {
		return fmt.Errorf("find kube resources with policy: %w", err)
	}
	policyMap, err := manifestPolicyMapFromPolicies(policies)
	if err != nil {
		return fmt.Errorf("create policy map: %w", err)
	}

	if err := generateWorkloadOwnerKey(flags); err != nil {
		return fmt.Errorf("generating workload owner key: %w", err)
	}
	if err := generateSeedshareOwnerKey(flags); err != nil {
		return fmt.Errorf("generating seedshare owner key: %w", err)
	}

	mnf.Policies = policyMap
	// Existing manifests are already validated above, but newly generated manifests may be missing reference values or a coordinator.
	var ve *manifest.ValidationError
	if err := mnf.Validate(); errors.Is(err, manifest.ErrMissingCoordinator) {
		fmt.Fprintln(cmd.OutOrStdout(), "  No Coordinator resource found, did you forget to add it to your resources?")
		return err
	} else if errors.As(err, &ve) && ve.OnlyExpectedMissingReferenceValues() {
		for _, e := range ve.Unwrap() {
			fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", e)
		}
	} else if err != nil {
		return err
	}

	if flags.disableUpdates {
		mnf.WorkloadOwnerPubKeys = nil
	} else {
		for _, keyPath := range flags.workloadOwnerKeys {
			if err := addWorkloadOwnerKeyToManifest(mnf, keyPath); err != nil {
				return fmt.Errorf("adding workload owner key to manifest: %w", err)
			}
		}
	}
	slices.Sort(mnf.WorkloadOwnerPubKeys)

	for _, keyPath := range flags.seedshareOwnerKeys {
		if err := addSeedshareOwnerKeyToManifest(mnf, keyPath); err != nil {
			return fmt.Errorf("adding seedshare owner key to manifest: %w", err)
		}
	}
	slices.Sort(mnf.SeedshareOwnerPubKeys)

	manifestData, err := json.MarshalIndent(mnf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}
	if err := os.WriteFile(flags.manifestPath, append(manifestData, '\n'), 0o644); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "✔️ Updated manifest %s\n", flags.manifestPath)

	verifiers = verifier.AllVerifiersAfterGenerate()
	if err := runVerifiers(fileMap, verifiers); err != nil {
		return err
	}

	if err := writeOutputFiles(fileMap, flags.outputFile); err != nil {
		return fmt.Errorf("write output files: %w", err)
	}

	return nil
}

// mapContrastWorkloads applies the given function to all workloads with the 'contrast-cc' or 'contrast-insecure' runtime class.
// The callback receives an apply configuration together with the file path and index the unstructured object has in the file map.
// Changes to the apply configuration are not applied to the original unstructured object.
func mapContrastWorkloads(fileMap map[string][]*unstructured.Unstructured, f func(res any, path string, idx int) (any, error)) error {
	for path, resources := range fileMap {
		for idx, r := range resources {
			applyConfig, err := kuberesource.UnstructuredToApplyConfiguration(r)
			if err != nil {
				continue
			}
			if !kuberesource.IsContrastWorkload(applyConfig) {
				continue
			}
			changed, err := f(applyConfig, path, idx)
			if err != nil {
				return err
			}
			resUnstructured, err := kuberesource.ResourcesToUnstructured([]any{changed})
			if err != nil {
				return fmt.Errorf("convert patched resource to unstructured: %w", err)
			} else if len(resUnstructured) != 1 {
				return fmt.Errorf("expected 1 unstructured object, got %d", len(resUnstructured))
			}
			fileMap[path][idx] = resUnstructured[0]
		}
	}
	return nil
}

func patchCoordinatorAllowInsecure(resource any, usedPlatforms kuberesource.PlatformCollection, allowInsecure bool) {
	if !allowInsecure || !kuberesource.IsCoordinator(resource) {
		return
	}
	platformList := usedPlatforms.Platforms()
	if len(platformList) == 0 || slices.ContainsFunc(platformList, func(p platforms.Platform) bool { return !platforms.IsInsecure(p) }) {
		return
	}

	kuberesource.MapPodSpec(resource, func(spec *applycorev1.PodSpecApplyConfiguration) *applycorev1.PodSpecApplyConfiguration {
		if spec == nil {
			return nil
		}
		for i := range spec.Containers {
			container := &spec.Containers[i]
			if container.Name != nil && *container.Name == string(manifest.RoleCoordinator) {
				kuberesource.SetContainerEnv(container, allowInsecureEnvVar, "1")
			}
		}
		return spec
	})
}

func runVerifiers(fileMap map[string][]*unstructured.Unstructured, verifiers []verifier.Verifier) error {
	var findings error
	for _, v := range verifiers {
		_ = mapContrastWorkloads(fileMap, func(res any, path string, idx int) (any, error) {
			if err := v.Verify(res); err != nil {
				findings = errors.Join(findings, fmt.Errorf("failed to verify resource %q in file %q: %w", fileMap[path][idx].GetName(), path, err))
			}
			return res, nil
		})
	}
	if findings != nil {
		return findings
	}
	return nil
}

func findYamlFiles(args []string) ([]string, error) {
	var paths []string
	for _, path := range args {
		err := filepath.Walk(path, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil // Skip directories
			}
			switch {
			case strings.HasSuffix(info.Name(), ".yaml"):
				paths = append(paths, path)
			case strings.HasSuffix(info.Name(), ".yml"):
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", path, err)
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no .yml/.yaml files found")
	}

	return paths, nil
}

func extractTargets(paths []string, configFile io.Writer, logger *slog.Logger) (map[string][]*unstructured.Unstructured, string, error) {
	var extraResources []*unstructured.Unstructured
	fileMap := make(map[string][]*unstructured.Unstructured)
	var coordinatorNamespace string

	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			logger.Warn("Could not read file", "path", path, "err", err)
			continue
		}
		objects, err := kuberesource.UnmarshalUnstructuredK8SResource(data)
		if err != nil {
			logger.Warn("Could not parse file into Kubernetes resources", "path", path, "err", err)
			continue
		}
		containsCC := false
		for _, object := range objects {
			if object.GetKind() == "ConfigMap" || object.GetKind() == "Secret" {
				extraResources = append(extraResources, object)
			}
			fileMap[path] = append(fileMap[path], object)
			applyConfig, err := kuberesource.UnstructuredToApplyConfiguration(object)
			if err != nil {
				logger.Warn("Could not convert resource into ApplyConfiguration", "path", path, "err", err)
			} else if kuberesource.IsContrastWorkload(applyConfig) {
				containsCC = true
				if kuberesource.IsCoordinator(applyConfig) {
					r, ok := applyConfig.(interface{ GetNamespace() *string })
					if ok {
						ns := r.GetNamespace()
						if ns != nil {
							coordinatorNamespace = *ns
						}
					}
				}
			}
		}
		if !containsCC {
			delete(fileMap, path)
		}
	}
	if len(fileMap) == 0 {
		return nil, "", fmt.Errorf("no .yml/.yaml files with 'contrast-cc' or 'contrast-insecure' runtime found")
	}

	extraData, err := kuberesource.EncodeUnstructured(extraResources)
	if err != nil {
		return nil, "", fmt.Errorf("encoding configmaps/secrets: %w", err)
	}
	if _, err := configFile.Write(extraData); err != nil {
		return nil, "", fmt.Errorf("writing configmaps/secrets to temp file: %w", err)
	}
	return fileMap, coordinatorNamespace, nil
}

func generatePolicies(ctx context.Context, flags *generateFlags, fileMap map[string][]*unstructured.Unstructured, extraPath string, logger *slog.Logger) error {
	cfg := genpolicy.NewConfig()
	if err := createFileWithDefault(flags.settingsPath, 0o644, func() ([]byte, error) { return cfg.Settings, nil }); err != nil {
		return fmt.Errorf("creating default policy file: %w", err)
	}
	if err := createFileWithDefault(flags.policyPath, 0o644, func() ([]byte, error) { return cfg.Rules, nil }); err != nil {
		return fmt.Errorf("creating default policy.rego file: %w", err)
	}

	runner, err := genpolicy.New(flags.policyPath, flags.settingsPath, flags.genpolicyCachePath, flags.insecureRegistries, cfg.Bin)
	if err != nil {
		return fmt.Errorf("preparing genpolicy: %w", err)
	}

	defer func() {
		if err := runner.Teardown(); err != nil {
			logger.Warn("Cleanup failed", "err", err)
		}
	}()

	return mapContrastWorkloads(fileMap, func(res any, path string, idx int) (any, error) {
		return kuberesource.MapPodSpecWithMetaAndErrors(res, func(
			meta *applymetav1.ObjectMetaApplyConfiguration, spec *applycorev1.PodSpecApplyConfiguration,
		) (*applymetav1.ObjectMetaApplyConfiguration, *applycorev1.PodSpecApplyConfiguration, error) {
			if meta == nil {
				meta = &applymetav1.ObjectMetaApplyConfiguration{}
			}
			if meta.Annotations == nil {
				meta.Annotations = make(map[string]string)
			}

			imageStoreSize := meta.Annotations[kuberesource.ImageStoreSizeAnnotationKey]
			shouldCalculatePodMemory := flags.calculatePodMemory && (!flags.injectImageStore || imageStoreSize == "0")

			initdataAnno, layersCache, err := runner.Run(ctx, res, extraPath, shouldCalculatePodMemory, logger)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to generate policy for %q in %q: %w", fileMap[path][idx].GetName(), path, err)
			}
			meta.Annotations[kuberesource.InitdataAnnotationKey] = initdataAnno

			if shouldCalculatePodMemory {
				podMemory, err := calculatePodMemory(spec, layersCache)
				if err != nil {
					return nil, nil, fmt.Errorf("calculating pod memory: %w", err)
				}
				spec.WithResources(
					kuberesource.ResourceRequirements().
						WithMemoryLimitAndRequest(podMemory / 1024 / 1024),
				)
			}
			return meta, spec, nil
		})
	})
}

func calculatePodMemory(spec *applycorev1.PodSpecApplyConfiguration, podLayers *genpolicy.LayersCache) (int64, error) {
	var images []string
	var containerMemory, initContainerMemory int64
	for _, c := range spec.Containers {
		if c.Image != nil && !slices.Contains(images, *c.Image) {
			images = append(images, *c.Image)
		}
		if c.Resources != nil && c.Resources.Limits != nil && c.Resources.Limits.Memory() != nil {
			containerMemory += c.Resources.Limits.Memory().Value()
		}
	}
	for _, c := range spec.InitContainers {
		if c.Image != nil && !slices.Contains(images, *c.Image) {
			images = append(images, *c.Image)
		}
		if c.Resources != nil && c.Resources.Limits != nil && c.Resources.Limits.Memory() != nil {
			if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				containerMemory += c.Resources.Limits.Memory().Value()
			} else {
				initContainerMemory += c.Resources.Limits.Memory().Value()
			}
		}
	}
	podMemory := max(containerMemory, initContainerMemory)
	for _, image := range images {
		imageRef, err := reference.ParseNormalizedNamed(image)
		if err != nil {
			return 0, fmt.Errorf("parsing image reference %s: %w", image, err)
		}
		index, ok := podLayers.Index[imageRef.String()]
		if !ok {
			return 0, fmt.Errorf("no layer information for image %s", imageRef.String())
		}
		for _, layer := range index.Layers {
			podMemory += int64(layer.CompressedSize)
			diffLayer, ok := podLayers.Layers[layer.DiffID]
			if !ok {
				return 0, fmt.Errorf("no information for layer with DiffID %s", layer.DiffID)
			}
			podMemory += int64(diffLayer.UncompressedSize)
		}
	}
	return podMemory, nil
}

func patchTargets(fileMap map[string][]*unstructured.Unstructured, imageReplacementsFile, runtimeHandler, coordinatorNamespace string, flags *generateFlags, mnf *manifest.Manifest, usedPlatforms kuberesource.PlatformCollection) error {
	var replacements map[string]string
	var err error
	if imageReplacementsFile != "" {
		f, err := os.Open(imageReplacementsFile)
		if err != nil {
			return fmt.Errorf("opening image replacements file %s: %w", imageReplacementsFile, err)
		}
		defer f.Close()

		replacements, err = kuberesource.ImageReplacementsFromFile(f)
		if err != nil {
			return fmt.Errorf("parsing image definition file %s: %w", imageReplacementsFile, err)
		}
	} else {
		replacements, err = kuberesource.ImageReplacementsFromFile(bytes.NewReader(ReleaseImageReplacements))
		if err != nil {
			return fmt.Errorf("parsing release image definitions %s: %w", ReleaseImageReplacements, err)
		}
	}

	return mapContrastWorkloads(fileMap, func(res any, _ string, _ int) (any, error) {
		if flags.collateralProxyURL != "" && kuberesource.IsCoordinator(res) {
			res = kuberesource.SetCollateralProxyEnv([]any{res}, flags.collateralProxyURL)[0]
		}
		memoryProfile := kuberesource.MemoryProfile(flags.calculatePodMemory)
		if flags.insecureEnableDebugShell {
			if _, err := kuberesource.AddDebugShell(res, kuberesource.DebugShell(memoryProfile)); err != nil {
				return nil, fmt.Errorf("injecting debug shell container: %w", err)
			}
		}
		if !flags.skipInitializer {
			if err := injectInitializer(res, coordinatorNamespace, flags.collateralProxyURL, memoryProfile); err != nil {
				return nil, fmt.Errorf("injecting Initializer: %w", err)
			}
		}
		if !flags.skipServiceMesh {
			if err := injectServiceMesh(res, memoryProfile); err != nil {
				return nil, fmt.Errorf("injecting Service Mesh: %w", err)
			}
		}
		if flags.injectImageStore {
			kuberesource.AddImageStore([]any{res})
		}
		patchCoordinatorAllowInsecure(res, usedPlatforms, flags.allowInsecureRuntimes)

		kuberesource.PatchImages([]any{res}, replacements)

		replaceRuntimeClassName := patchRuntimeClassName(runtimeHandler)
		res, err = kuberesource.MapPodSpecWithErrors(res, replaceRuntimeClassName)
		if err != nil {
			return nil, err
		}

		if err := patchIDBlockAnnotation(res, mnf); err != nil {
			return nil, fmt.Errorf("injecting ID block annotations: %w", err)
		}

		return res, nil
	})
}

func injectInitializer(resource any, coordinatorNamespace, collateralProxyURL string, memoryProfile kuberesource.MemoryProfile) error {
	if kuberesource.IsCoordinator(resource) {
		return nil
	}
	if coordinatorNamespace == "" {
		coordinatorNamespace = "default"
	}
	coordinatorHost := fmt.Sprintf("coordinator-ready.%s", coordinatorNamespace)
	initializer := kuberesource.Initializer(coordinatorHost, memoryProfile)
	if collateralProxyURL != "" {
		initializer.WithEnv(kuberesource.NewEnvVar(constants.CollateralProxyEnvVar, collateralProxyURL))
	}
	if _, err := kuberesource.AddInitializer(resource, initializer); err != nil {
		return err
	}
	return nil
}

func injectServiceMesh(resource any, memoryProfile kuberesource.MemoryProfile) error {
	if kuberesource.IsCoordinator(resource) {
		return nil
	}
	if _, err := kuberesource.AddServiceMesh(resource, kuberesource.ServiceMeshProxy(memoryProfile)); err != nil {
		return err
	}
	return nil
}

func validateInsecurePlatforms(usedPlatforms kuberesource.PlatformCollection, allowInsecure bool) error {
	if !slices.ContainsFunc(usedPlatforms.Platforms(), platforms.IsInsecure) {
		return nil
	}
	if !allowInsecure {
		return fmt.Errorf("insecure runtime platforms detected but --INSECURE flag not set (the flag is only available with the %s environment variable set to true)", allowInsecureEnvVar)
	}
	return nil
}

func validateOutputFile(outputFile string) error {
	if outputFile == "" {
		return nil
	}
	dir := filepath.Dir(outputFile)
	if stat, err := os.Stat(dir); err != nil {
		return err
	} else if !stat.IsDir() {
		return fmt.Errorf("not a directory: %s", dir)
	}
	if fi, err := os.Stat(outputFile); err == nil && fi.IsDir() {
		return fmt.Errorf("output file %s is a directory", outputFile)
	}
	return nil
}

func writeOutputFiles(fileMap map[string][]*unstructured.Unstructured, outputFile string) error {
	var filesToWrite map[string][]*unstructured.Unstructured
	if outputFile != "" {
		var outputResources []*unstructured.Unstructured
		for _, resources := range fileMap {
			outputResources = append(outputResources, resources...)
		}
		filesToWrite = map[string][]*unstructured.Unstructured{
			outputFile: outputResources,
		}
	} else {
		filesToWrite = fileMap
	}
	for path, resources := range filesToWrite {
		data, err := kuberesource.EncodeUnstructured(resources)
		if err != nil {
			return fmt.Errorf("encoding resources: %w", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return fmt.Errorf("writing resource to %s: %w", path, err)
		}
	}
	return nil
}

func addWorkloadOwnerKeyToManifest(manifst *manifest.Manifest, keyPath string) error {
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("reading workload owner key: %w", err)
	}
	publicKey, err := manifest.ExtractWorkloadOwnerPublicKey(keyData)
	if err != nil {
		return fmt.Errorf("reading workload owner key: %w", err)
	}

	hexString := manifest.NewHexString(publicKey)
	if slices.Contains(manifst.WorkloadOwnerPubKeys, hexString) {
		return nil
	}
	manifst.WorkloadOwnerPubKeys = append(manifst.WorkloadOwnerPubKeys, hexString)
	return nil
}

func addSeedshareOwnerKeyToManifest(manifst *manifest.Manifest, keyPath string) error {
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("reading seedshare owner key: %w", err)
	}
	publicKey, err := manifest.ExtractSeedshareOwnerPublicKey(keyData)
	if err != nil {
		return fmt.Errorf("extracting seed share public key: %w", err)
	}
	if !slices.Contains(manifst.SeedshareOwnerPubKeys, publicKey) {
		manifst.SeedshareOwnerPubKeys = append(manifst.SeedshareOwnerPubKeys, publicKey)
	}

	return nil
}

func generateWorkloadOwnerKey(flags *generateFlags) error {
	if flags.disableUpdates || len(flags.workloadOwnerKeys) != 1 {
		// No need to generate keys
		// either updates are disabled or
		// the user has provided a set of (presumably already generated) public keys
		return nil
	}
	keyPath := flags.workloadOwnerKeys[0]

	if err := createFileWithDefault(keyPath, 0o600, manifest.NewWorkloadOwnerKey); err != nil {
		return fmt.Errorf("creating default workload owner key file: %w", err)
	}
	return nil
}

func generateSeedshareOwnerKey(flags *generateFlags) error {
	if len(flags.seedshareOwnerKeys) != 1 {
		// No need to generate keys
		// the user has provided a set of (presumably already generated) public keys
		return nil
	}
	keyPath := flags.seedshareOwnerKeys[0]

	if err := createFileWithDefault(keyPath, 0o600, manifest.NewSeedShareOwnerPrivateKey); err != nil {
		return fmt.Errorf("creating default seedshare owner key file: %w", err)
	}
	return nil
}

func runtimeClassesFromUnstructured(fileMap map[string][]*unstructured.Unstructured) (kuberesource.PlatformCollection, error) {
	var res []any
	for _, resources := range fileMap {
		for _, r := range resources {
			applyConfig, err := kuberesource.UnstructuredToApplyConfiguration(r)
			if err != nil {
				return nil, err
			}
			res = append(res, applyConfig)
		}
	}
	runtimeClasses := kuberesource.PlatformCollection{}
	if err := runtimeClasses.AddFromResources(res); err != nil {
		return nil, err
	}
	return runtimeClasses, nil
}

func patchRuntimeClassName(defaultRuntimeHandler string) func(*applycorev1.PodSpecApplyConfiguration) (*applycorev1.PodSpecApplyConfiguration, error) {
	return func(spec *applycorev1.PodSpecApplyConfiguration) (*applycorev1.PodSpecApplyConfiguration, error) {
		if spec == nil || spec.RuntimeClassName == nil {
			return spec, nil
		}
		if *spec.RuntimeClassName == "kata-cc-isolation" || kuberesource.IsBareContrastRuntimeClass(*spec.RuntimeClassName) {
			// Only allow the bare runtime class names if the default runtime handler is compatible.
			// For example, `contrast-cc` should only resolve when `--reference-values` is set to a CC-enabled platform,
			// and `contrast-insecure` should only resolve when `--reference-values` is set to an insecure platform.
			if *spec.RuntimeClassName == "contrast-insecure" && !strings.HasPrefix(defaultRuntimeHandler, "contrast-insecure-") {
				return nil, fmt.Errorf("bare 'contrast-insecure' runtime class requires --reference-values to be set to an insecure platform")
			}
			if (*spec.RuntimeClassName == "contrast-cc" || *spec.RuntimeClassName == "kata-cc-isolation") &&
				strings.HasPrefix(defaultRuntimeHandler, "contrast-insecure-") {
				return nil, fmt.Errorf("bare %q runtime class is incompatible with insecure --reference-values platform %q", *spec.RuntimeClassName, defaultRuntimeHandler)
			}
			spec.RuntimeClassName = &defaultRuntimeHandler
			if kuberesource.PodSpecRequiresGPU(spec) {
				platform, err := platforms.FromRuntimeClassString(*spec.RuntimeClassName)
				if err != nil {
					return nil, fmt.Errorf("could not determine platform for runtime class %q: %w", *spec.RuntimeClassName, err)
				}
				gpuHandler, err := manifest.RuntimeHandler(platform.WithGPU())
				if err != nil {
					return nil, fmt.Errorf("could not get runtime handler for GPU variant of platform %q: %w", platform, err)
				}
				spec.RuntimeClassName = &gpuHandler
			}
			return spec, nil
		}
		if !kuberesource.IsContrastPod(spec) {
			return spec, nil
		}
		overridePlatform, err := platforms.FromRuntimeClassString(*spec.RuntimeClassName)
		if err != nil {
			return nil, fmt.Errorf("could not determine platform for runtime class %q: %w", *spec.RuntimeClassName, err)
		}
		overrideRuntimeHandler, err := manifest.RuntimeHandler(overridePlatform)
		if err != nil {
			return nil, fmt.Errorf("could not get runtime handler for platform %q: %w", overridePlatform, err)
		}
		spec.RuntimeClassName = &overrideRuntimeHandler
		return spec, nil
	}
}

// computeAndAnnotateIDBlockAnnotations computes the ID Block annotations for the given platform and vCPU count,
// and modifies the passed annotations map to include them.
func computeAndAnnotateIDBlockAnnotations(targetPlatform platforms.Platform, cpuCount string, productName string, mnf *manifest.Manifest, annotations map[string]string) error {
	cpus, err := strconv.ParseUint(cpuCount, 10, 64)
	if err != nil {
		return fmt.Errorf("parse CPU count: %w", err)
	}

	// Retrieve the guest policy from the manifest for the specific product.
	policy, ok := snpGuestPolicyForProduct(mnf.ReferenceValues.AllSNP(), targetPlatform, productName)
	if !ok {
		return fmt.Errorf("no SNP reference values with product %q found in manifest for platform %q", productName, targetPlatform)
	}

	// Derive the exact launch digest for the given vCPU count from the 1-vCPU seed and APEIP.
	seed, apeip, ok := snpSeedAndAPEIPForProduct(mnf.ReferenceValues.AllSNP(), targetPlatform, productName)
	if !ok || apeip == "" {
		return fmt.Errorf("no SNP reference values with APEIP for product %q on platform %q", productName, targetPlatform)
	}
	seedBytes, err := seed.Bytes()
	if err != nil {
		return fmt.Errorf("decode %s TrustedMeasurement: %w", productName, err)
	}
	apEIPBytes, err := apeip.Bytes()
	if err != nil {
		return fmt.Errorf("decode APEIP: %w", err)
	}
	vcpuSig, err := snp.CPUSigForProduct(productName)
	if err != nil {
		return fmt.Errorf("lookup CPU signature for product %q: %w", productName, err)
	}
	derived, err := snp.ExtendSNPLaunchDigest([48]byte(seedBytes), int(cpus), binary.BigEndian.Uint32(apEIPBytes), vcpuSig)
	if err != nil {
		return fmt.Errorf("derive launch digest for %d vCPUs: %w", cpus, err)
	}
	digestBytes := derived[:]

	// Compute ID blocks from launch digest + guest policy.
	idBlk, idAuth, err := idblock.IDBlocksFromLaunchDigest([48]byte(digestBytes), policy)
	if err != nil {
		return fmt.Errorf("compute %s ID blocks: %w", productName, err)
	}

	idBlkBytes, err := idBlk.MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshal %s ID block: %w", productName, err)
	}
	idAuthBytes, err := idAuth.MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshal %s ID auth: %w", productName, err)
	}

	// Populate annotations
	annotations[kuberesource.IDBlockAnnotationKey+productName] = base64.StdEncoding.EncodeToString(idBlkBytes)
	annotations[kuberesource.IDAuthAnnotationKey+productName] = base64.StdEncoding.EncodeToString(idAuthBytes)
	annotations[kuberesource.GuestPolicyAnnotationKey+productName] = strconv.FormatUint(abi.SnpPolicyToBytes(policy), 10)

	return nil
}

// snpSeedAndAPEIPForProduct looks up the TrustedMeasurement (1-vCPU seed) and APEIP
// for the given platform and CPU product from the SNP reference values.
func snpSeedAndAPEIPForProduct(refVals []manifest.SNPReferenceValues, platform platforms.Platform, product string) (manifest.HexString, manifest.HexString, bool) {
	for _, rv := range refVals {
		if rv.Platform == platform.String() && string(rv.ProductName) == product {
			return rv.TrustedMeasurement, rv.APEIP, true
		}
	}
	return "", "", false
}

// patchIDBlockAnnotation computes the SNP ID block and ID auth for each CC workload and injects
// them as Kata annotations. The guest policy is read from the manifest's SNP reference values;
// the launch digest is derived at generate time from the 1-vCPU seed and APEIP via snp.ExtendSNPLaunchDigest,
// and the resulting digest is then combined with the guest policy via idblock.IDBlocksFromLaunchDigest.
func patchIDBlockAnnotation(res any, mnf *manifest.Manifest) error {
	mapFunc := func(meta *applymetav1.ObjectMetaApplyConfiguration, spec *applycorev1.PodSpecApplyConfiguration) (*applymetav1.ObjectMetaApplyConfiguration, *applycorev1.PodSpecApplyConfiguration, error) {
		if spec == nil || spec.RuntimeClassName == nil {
			return meta, spec, nil
		}

		targetPlatform, err := platforms.FromRuntimeClassString(*spec.RuntimeClassName)
		if err != nil {
			return meta, spec, fmt.Errorf("could not determine platform for runtime class %q: %w", *spec.RuntimeClassName, err)
		}
		if !platforms.IsSNP(targetPlatform) {
			return meta, spec, nil
		}

		cpuCount := strconv.FormatInt(kuberesource.PodVCPUCount(spec), 10)

		if meta == nil {
			meta = &applymetav1.ObjectMetaApplyConfiguration{}
		}
		if meta.Annotations == nil {
			meta.Annotations = make(map[string]string)
		}

		products := []string{string(manifest.Genoa), string(manifest.Milan), string(manifest.Turin)}
		var errs error
		var found bool
		for _, product := range products {
			if err := computeAndAnnotateIDBlockAnnotations(targetPlatform, cpuCount, product, mnf, meta.Annotations); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			found = true
		}

		if !found {
			return meta, spec, fmt.Errorf("could not compute ID block for any product: %w", errs)
		}

		return meta, spec, nil
	}

	_, err := kuberesource.MapPodSpecWithMetaAndErrors(res, mapFunc)
	return err
}

func snpGuestPolicyForProduct(refVals []manifest.SNPReferenceValues, platform platforms.Platform, product string) (abi.SnpPolicy, bool) {
	for _, rv := range refVals {
		if rv.Platform == platform.String() && string(rv.ProductName) == product {
			return rv.GuestPolicy, true
		}
	}
	return abi.SnpPolicy{}, false
}

func selectTDXReferenceValues(fileMap map[string][]*unstructured.Unstructured, mnf *manifest.Manifest, embedded manifest.EmbeddedReferenceValues) error {
	required := make(map[string][]manifest.HexString)
	err := mapContrastWorkloads(fileMap, func(res any, _ string, _ int) (any, error) {
		return kuberesource.MapPodSpecWithErrors(res, func(spec *applycorev1.PodSpecApplyConfiguration) (*applycorev1.PodSpecApplyConfiguration, error) {
			if spec == nil || spec.RuntimeClassName == nil {
				return spec, nil
			}
			handler := *spec.RuntimeClassName
			platform, err := platforms.FromRuntimeClassString(handler)
			if err != nil {
				return nil, err
			}
			if platform != platforms.MetalQEMUTDX {
				return spec, nil
			}
			values, ok := embedded[handler]
			if !ok || len(values.RTMR0ByVCPU) == 0 {
				return nil, fmt.Errorf("no vCPU measurement mapping for runtime handler %s", handler)
			}
			cpus := kuberesource.PodVCPUCount(spec)
			rtmr0, ok := values.RTMR0ByVCPU[int(cpus)]
			if !ok {
				return nil, fmt.Errorf("no RTMR0 for %d vCPUs with runtime handler %s", cpus, handler)
			}
			if !slices.Contains(required[handler], rtmr0) {
				required[handler] = append(required[handler], rtmr0)
			}
			return spec, nil
		})
	})
	if err != nil {
		return err
	}
	for handler, selected := range required {
		platform, err := manifest.PlatformFromHandler(handler)
		if err != nil {
			return err
		}
		slices.Sort(selected)
		found := false
		for i := range mnf.ReferenceValues.TDX {
			ref := &mnf.ReferenceValues.TDX[i]
			if ref.Platform != platform.String() {
				continue
			}
			matched := false
			for _, base := range embedded[handler].TDX {
				if ref.MrTd != base.MrTd || !slices.Equal(ref.Rtmrs[1:], base.Rtmrs[1:]) {
					continue
				}
				matched = true
				ref.Rtmrs[0] = selected[0]
				ref.Rtmr0Alternatives = slices.Clone(selected[1:])
				break
			}
			if !matched {
				return fmt.Errorf("manifest MRTD or RTMR1–3 do not match embedded reference values for %s; update the runtime reference values before generating", handler)
			}
			found = true
		}
		if !found {
			return fmt.Errorf("manifest has no TDX reference values for %s", handler)
		}
	}
	return nil
}

type generateFlags struct {
	policyPath                string
	settingsPath              string
	manifestPath              string
	genpolicyCachePath        string
	referenceValuesPlatform   platforms.Platform
	referenceValuePatches     manifest.ReferenceValuePatches
	purgeReferenceValues      bool
	manifestCompatibilityMode bool
	workloadOwnerKeys         []string
	seedshareOwnerKeys        []string
	disableUpdates            bool
	workspaceDir              string
	imageReplacementsFile     string
	skipInitializer           bool
	skipServiceMesh           bool
	collateralProxyURL        string
	injectImageStore          bool
	insecureEnableDebugShell  bool
	calculatePodMemory        bool
	insecureRegistries        []string
	allowInsecureRuntimes     bool
	outputFile                string
}

func parseGenerateFlags(cmd *cobra.Command) (*generateFlags, error) {
	policyPath, err := cmd.Flags().GetString("policy")
	if err != nil {
		return nil, err
	}
	settingsPath, err := cmd.Flags().GetString("settings")
	if err != nil {
		return nil, err
	}
	genpolicyCachePath, err := cmd.Flags().GetString("genpolicy-cache-path")
	if err != nil {
		return nil, err
	}
	manifestPath, err := cmd.Flags().GetString("manifest")
	if err != nil {
		return nil, err
	}
	referenceValues, err := cmd.Flags().GetString("reference-values")
	if err != nil {
		return nil, err
	}
	referenceValuesPlatform, err := platforms.FromStringOrEmpty(referenceValues)
	if err != nil {
		return nil, fmt.Errorf("invalid reference-values platform: %w", err)
	}
	referenceValuePatchFiles, err := cmd.Flags().GetStringArray("reference-value-patches")
	if err != nil {
		return nil, err
	}
	referenceValuePatches, err := manifest.PatchesFromFiles(referenceValuePatchFiles)
	if err != nil {
		return nil, err
	}
	purgeReferenceValues, err := cmd.Flags().GetBool("purge-empty-reference-values")
	if err != nil {
		return nil, err
	}
	manifestCompatibilityMode, err := cmd.Flags().GetBool("manifest-compatibility-mode")
	if err != nil {
		return nil, err
	}
	workloadOwnerKeys, err := cmd.Flags().GetStringArray("add-workload-owner-key")
	if err != nil {
		return nil, err
	}
	seedshareOwnerKeys, err := cmd.Flags().GetStringArray("add-seedshare-owner-key")
	if err != nil {
		return nil, err
	}
	disableUpdates, err := cmd.Flags().GetBool("disable-updates")
	if err != nil {
		return nil, err
	}
	workspaceDir, err := cmd.Flags().GetString("workspace-dir")
	if err != nil {
		return nil, err
	}
	if workspaceDir != "" {
		// Prepend default paths with workspaceDir
		if !cmd.Flags().Changed("settings") {
			settingsPath = filepath.Join(workspaceDir, settingsFilename)
		}
		if !cmd.Flags().Changed("genpolicy-cache-path") {
			genpolicyCachePath = filepath.Join(workspaceDir, genpolicyCachePath)
		}
		if !cmd.Flags().Changed("policy") {
			policyPath = filepath.Join(workspaceDir, rulesFilename)
		}
		if !cmd.Flags().Changed("manifest") {
			manifestPath = filepath.Join(workspaceDir, manifestFilename)
		}
		if !cmd.Flags().Changed("add-workload-owner-key") {
			workloadOwnerKeys = []string{filepath.Join(workspaceDir, workloadOwnerKeys[0])}
		}
		if !cmd.Flags().Changed("add-seedshare-owner-key") {
			seedshareOwnerKeys = []string{filepath.Join(workspaceDir, seedshareOwnerKeys[0])}
		}
	}
	imageReplacementsFile, err := cmd.Flags().GetString("image-replacements")
	if err != nil {
		return nil, err
	}
	skipInitializer, err := cmd.Flags().GetBool("skip-initializer")
	if err != nil {
		return nil, err
	}
	skipServiceMesh, err := cmd.Flags().GetBool("skip-service-mesh")
	if err != nil {
		return nil, err
	}
	collateralProxyURL, err := cmd.Flags().GetString("collateral-proxy")
	if err != nil {
		return nil, err
	}
	injectImageStore, err := cmd.Flags().GetBool("inject-image-store")
	if err != nil {
		return nil, err
	}
	insecureEnableDebugShell, err := cmd.Flags().GetBool("insecure-enable-debug-shell-access")
	if err != nil {
		return nil, err
	}
	calculatePodMemory, err := cmd.Flags().GetBool("calculate-pod-memory")
	if err != nil {
		return nil, err
	}
	insecureRegistries, err := cmd.Flags().GetStringArray("insecure-registry")
	if err != nil {
		return nil, err
	}
	allowInsecureRuntimes := false
	if cmd.Flags().Lookup("INSECURE") != nil {
		allowInsecureRuntimes, err = cmd.Flags().GetBool("INSECURE")
		if err != nil {
			return nil, err
		}
	}
	outputFile, err := cmd.Flags().GetString("output")
	if err != nil {
		return nil, err
	}
	if err := validateOutputFile(outputFile); err != nil {
		return nil, err
	}

	return &generateFlags{
		policyPath:                policyPath,
		settingsPath:              settingsPath,
		genpolicyCachePath:        genpolicyCachePath,
		manifestPath:              manifestPath,
		referenceValuesPlatform:   referenceValuesPlatform,
		referenceValuePatches:     referenceValuePatches,
		purgeReferenceValues:      purgeReferenceValues,
		manifestCompatibilityMode: manifestCompatibilityMode,
		workloadOwnerKeys:         workloadOwnerKeys,
		seedshareOwnerKeys:        seedshareOwnerKeys,
		disableUpdates:            disableUpdates,
		workspaceDir:              workspaceDir,
		imageReplacementsFile:     imageReplacementsFile,
		skipInitializer:           skipInitializer,
		skipServiceMesh:           skipServiceMesh,
		collateralProxyURL:        collateralProxyURL,
		injectImageStore:          injectImageStore,
		insecureEnableDebugShell:  insecureEnableDebugShell,
		calculatePodMemory:        calculatePodMemory,
		insecureRegistries:        insecureRegistries,
		allowInsecureRuntimes:     allowInsecureRuntimes,
		outputFile:                outputFile,
	}, nil
}

// createFileWithDefault creates the file at path with the default value,
// if it doesn't exist.
func createFileWithDefault(path string, perm fs.FileMode, dflt func() ([]byte, error)) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	content, err := dflt()
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	return err
}

func addGPUCount(podSpec *applycorev1.PodSpecApplyConfiguration, data *initdata.Initdata) error {
	var mainGPUs int64
	var initGPUs int64
	for _, c := range podSpec.InitContainers {
		if c.Resources == nil || c.Resources.Limits == nil {
			continue
		}
		for name, quantity := range *c.Resources.Limits {
			if !strings.HasPrefix(name.String(), "nvidia.com/") {
				continue
			}
			n, ok := quantity.AsInt64()
			if !ok {
				return fmt.Errorf("container %s: can't parse extended resource quantity %q as integer", *c.Name, quantity.String())
			}
			if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				mainGPUs += n
			} else {
				initGPUs = max(initGPUs, n)
			}
		}
	}
	for _, c := range podSpec.Containers {
		if c.Resources == nil || c.Resources.Limits == nil {
			continue
		}
		for name, quantity := range *c.Resources.Limits {
			if !strings.HasPrefix(name.String(), "nvidia.com/") {
				continue
			}
			n, ok := quantity.AsInt64()
			if !ok {
				return fmt.Errorf("container %s: can't parse extended resource quantity %q as integer", *c.Name, quantity.String())
			}
			mainGPUs += n
		}
	}

	gpuCount := max(initGPUs, mainGPUs)
	if data.Data == nil {
		data.Data = make(map[string]string, 0)
	}
	data.Data[constants.GPUCountInitdataKey] = fmt.Sprint(gpuCount)
	return nil
}
