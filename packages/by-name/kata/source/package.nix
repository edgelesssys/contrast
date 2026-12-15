# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  fetchFromGitHub,
  applyPatches,
  callPackage,
  lib,
  stdenv,
  open-policy-agent,
}:

rec {
  version = "4.4.0";

  rustToolchain = {
    channel = (lib.importTOML "${src}/rust-toolchain.toml").toolchain.channel;
    sha256 = "sha256-A1abGIbOtcBSdrUMhDGrER3pRM1hQP4fp9gh3Y4PKc8=";
  };

  src = applyPatches {
    src = fetchFromGitHub {
      owner = "kata-containers";
      repo = "kata-containers";
      rev = version;
      hash = "sha256-62rh9yMp/VPKYpU/oEAtcWnF2Y5/c0U2GKdDah2PIHs=";
    };

    patches = [
      ./0001-emulate-CPU-model-that-most-closely-matches-the-host.patch

      #
      # Patch set to enable policy support for bare metal with Nydus guest pull.
      #

      # An attacker can set any OCI version they like, so we can't rely on it.
      # The policy must be secure no matter what OCI version is communicated.
      # TODO(katexochen): DROP once kata removes the OCI version check, see
      # https://github.com/kata-containers/kata-containers/issues/10632.
      # TODO(katexochen): Additional security measures should be taken to ensure the OCI
      # version is the same well use to create the container and the policy covers all the
      # fields of the spec.
      ./0002-genpolicy-rules-remove-check-for-OCI-version.patch
      # Mount configfs into the workload container from the UVM.
      # Based on https://github.com/kata-containers/kata-containers/pull/9554,
      # which wasn't accepted upstream.
      #
      # Rebase 3.8.0, changes squashed into patch:
      #   - fix 'field `annotations` of struct `oci_spec::runtime::Spec` is private'
      ./0003-runtime-agent-mounts-Mount-configfs-into-the-contain.patch

      # This is an alternative implementation of
      # packages/by-name/microsoft/genpolicy/0005-genpolicy-propagate-mount_options-for-empty-dirs.patch
      # that does not depend on the CSI enabling changes exclusive to the Microsoft fork.
      ./0004-genpolicy-support-mount-propagation-and-ro-mounts.patch

      # Disable a check in Kata that prevents to set both image and initrd.
      # For us, there's no practical reason not to do so.
      # No upstream patch available, changes first need to be discussed with Kata maintainers.
      # See https://katacontainers.slack.com/archives/C879ACQ00/p1731928491942299
      ./0005-runtime-allow-initrd-AND-image-to-be-set.patch

      # Simple genpolicy logging redaction of the policy annotation
      # This avoids printing the entire annotation on log level debug, which resulted in errors of the logtranslator.go
      # upstream didn't accept this patch: https://github.com/kata-containers/kata-containers/pull/10647
      ./0006-genpolicy-do-not-log-policy-annotation-in-debug.patch

      # Allow running generate with ephemeral volumes.
      #
      # Upstream PR https://github.com/kata-containers/kata-containers/pull/10947 (this patch) was closed
      # unmerged, and https://github.com/kata-containers/kata-containers/pull/10559 was merged for 4.1.0
      # without the genpolicy part, so genpolicy still lacks ephemeral volume support as of 4.3.0.
      ./0007-genpolicy-support-ephemeral-volume-source.patch

      # Don't add storages for volumes declared in the image config.
      # This fixes a security issue where the host is able to write untrusted content to paths
      # under these volumes, by failing the policy generation if volumes without mounts are found.
      # TODO(burgerdev): DROP once kata fixes https://github.com/kata-containers/kata-containers/issues/11546.
      ./0008-genpolicy-don-t-allow-mount-storage-for-declared-VOL.patch

      # Imagepulling has moved into the CDH in Kata 3.18.0. Since we are not using the CDH,we are instead starting our own Imagepuller.
      # This patch redirects calls by upstream's PullImage ttRPC client implementation to communicate with our imagepuller ttRPC server.
      # TODO(charludo): DROP once the RFC for loose coupling of agents and guest components is implemented:
      # https://github.com/kata-containers/kata-containers/issues/11532
      ./0009-agent-use-custom-implementation-for-image-pulling.patch

      # Changes the unix socket used for ttRPC communication with the imagepuller.
      # Necessary to allow a separate imagestore service.
      # TODO(charludo): DROP together with 0009-agent-use-custom-implementation-for-image-pulling.patch.
      ./0010-agent-use-separate-unix-socket-for-image-pulling.patch

      # Secure mounting is part of the CDH in Kata. Since we are not using the CDH, we are instead reimplementing it.
      # This patch redirects calls by upstream's SecureImageStore ttRPC client implementation to communicate with our own ttRPC server.
      # TODO(charludo): DROP once the RFC for loose coupling of agents and guest components is implemented:
      # https://github.com/kata-containers/kata-containers/issues/11532
      ./0011-agent-use-custom-implementation-for-secure-mounting.patch

      # We're using a dedicated initdata-processor job and don't want the Kata agent to manage
      # initdata for us.
      # TODO(burgerdev): DROP once the RFC for loose coupling of agents and guest components is implemented:
      # https://github.com/kata-containers/kata-containers/issues/11532
      ./0012-agent-remove-initdata-processing.patch

      # In addition to the initdata device, we also require the imagepuller's auth config
      # to be passed to the VM in a similar manner.
      ./0013-runtime-pass-imagepuller-config-device-to-vm.patch

      # Privatemode requires GPU sharing between containers of the same pod.
      # In the hook-based flow, this worked because all devices and libs were (accidentally) handed to all containers.
      # With the CDI-based flow, this no longer happens.
      # Instead, this patch ensures that if a container has NVIDIA_VISIBLE_DEVICES=all set as an env var,
      # that container receives ALL Nvidia GPU devices known to the pod.
      ./0014-runtime-assign-GPU-devices-to-multiple-containers.patch

      # With recent versions of the sandbox-device-plugin, a /dev/iommu device is added
      # to the container spec for GPU-enabled containers.
      # Since the same thing is done by the CTK within the PodVM, and we only want this
      # to influence VM creation, we remove this device from the container spec in the agent.
      # Upstream bug (closed as not planned): https://github.com/kata-containers/kata-containers/issues/12246.
      ./0015-runtime-remove-iommu-device.patch

      # We are observing frequent pull failures from genpolicy due to the connection being reset by the registry.
      # This patch allows genpolicy to retry these failed pulls multiple times.
      # Upstream didn't accept this patch: https://github.com/kata-containers/kata-containers/pull/12300.
      ./0016-genpolicy-retry-failed-image-pulls.patch

      # In clusters that don't use the sandbox-device-plugin's P_GPU_ALIAS, we will not be able to
      # look up the device via PodResources. This patch adds additional resolution logic for that
      # case, relaxing the matching requirement to just the name (without vendor and class).
      # This is unlikely to be fixed in Kata upstream, but rather in the NVIDIA components.
      # Upstream issue: https://github.com/NVIDIA/sandbox-device-plugin/issues/46
      # TODO(burgerdev): DROP once our clusters run a sandbox-device-plugin that includes
      # https://github.com/NVIDIA/sandbox-device-plugin/pull/45.
      ./0017-shim-guess-CDI-devices-without-direct-match.patch

      # Enables the Kata runtime to set the SNP ID blocks for the CPU model it is running on
      # based on Pod annotations. This allows us to run Pods with multiple CPUs.
      # The host CPU model is detected from CPUID family and model, and Milan, Genoa and Turin hosts are supported.
      # This patch relies on changes made by 0001-emulate-CPU-model-that-most-closely-matches-the-host.patch
      # together with being specific to our use case. There are no plans to upstream it.
      ./0018-runtime-add-SNP-ID-block-from-Pod-annotations.patch

      # We pass a custom config to the Kata agent via commandline argument to enable the debug console and customize logging.
      # The provided config should only be used as an override and not as a replacement, so the kernel cmdline is still respected
      # when we don't have any overrides.
      ./0019-agent-use-config-file-as-override.patch

      # Terminate the agent gracefully when it encounters problems with the policy. This allows
      # error messages to propagate to the runtime.
      # Upstream issue: https://github.com/kata-containers/kata-containers/issues/13031.
      # Upstream fixed the log flushing with a sleep before abort (kata#13052, in 4.1.0), the
      # switch from abort to panic remains ours.
      # TODO(burgerdev): DROP at earliest convenience
      ./0020-agent-don-t-abort-in-case-of-policy-problems.patch

      # Stop the kata shim's cleanup paths from hanging when the kata-agent
      # is unreachable. Without this, agent calls hang in commonDialer past
      # containerd's 5s per-shim cleanup deadline, the task dir is orphaned,
      # and accumulated leaks cascade through kubelet's Requires=containerd.
      # Upstream issue: https://github.com/kata-containers/kata-containers/issues/11328.
      # TODO(sespiros): DROP once contrast migrates to runtime-rs.
      ./0021-runtime-stop-shim-cleanup-from-hanging-on-a-dead-kat.patch

      # Don't clean up the Kata cgroup when cleaning up a failed pod. It's unnecessary because it
      # will be cleaned up by containerd, and it may hide problems if the cleanup takes too long.
      # No upstream issue because this is unlikely to be accepted upstream as is, and developing a
      # full fix for all potential configurations is not a good investment of time.
      # TODO(burgerdev): DROP once contrast migrates to runtime-rs.
      ./0022-runtime-don-t-attempt-to-clean-up-cgroup-scope.patch

      # Cache (un-)compressed image sizes and information to map image references to DiffIDs in the layers-cache.json.
      # For each image reference, compressed sizes are taken from the image manifest and are stored with a reference
      # to the corresponding DiffID. Entries with a DiffID key now also store the uncompressed size of the layer.
      # This allows us to calculate the pod memory requirements based on the image sizes.
      ./0023-genpolicy-cache-image-sizes-and-layer-info.patch

      # Cold-plugged VFIO devices (GPUs) land in the pause container's CreateContainerRequest, but the cdi.k8s.io/vfio<n> annotation
      # is only added to workload containers. The agent policy requires the device and its annotation to both exist, so the sandbox request can
      # never be authorized and GPU pods fail with PermissionDenied. Annotate the sandbox container with the missing CDI metadata,
      # and make genpolicy expect the pod's total cold-plugged GPU devices and annotations on the pause container.
      # TODO(charludo): open upstream issue and PR.
      ./0024-runtime-annotate-the-sandbox-container-with-VFIO-met.patch

      # We use force_guest_pull, where the generated policy already matches at runtime and no securityContext is required.
      # Until genpolicy can distinguish force_guest_pull from Nydus guest_pull, the check disabled in this patch will
      # always fail wrongfully.
      # TODO(charludo): DROP once kata fixes https://github.com/kata-containers/kata-containers/issues/11757.
      ./0025-genpolicy-unconditionally-skip-guest-pull-security-c.patch

      # The agent dialer retries failed vsock dials without any pause. While the guest boots, the shim then allocates sockets faster than
      # the kernel frees them, and the pod's memory cgroup OOM-kills QEMU.
      # Observed on Turin hosts, where ~120MiB of AF_VSOCK slab piled up within 10s.
      # TODO(charludo): upstream.
      ./0026-runtime-back-off-between-failed-agent-dials.patch

      # The following 3 patches are vulnerability fixes released with Kata 4.5.0, received via the
      # embargo-notice list.
      # TODO(burgerdev): DROP after updating to Kata 4.5.0
      ./0027-genpolicy-check-container_id-and-verify-rootfs-path.patch
      ./0028-genpolicy-fix-cgroup-path-traversal.patch
      ./0029-genpolicy-anchor-the-dev-shm-mount-source.patch
    ];

    # The rules.rego unit tests only run on linux, since open-policy-agent fails to build on darwin.
    nativeBuildInputs = lib.optionals stdenv.hostPlatform.isLinux [ open-policy-agent ];

    postPatch = lib.optionalString stdenv.hostPlatform.isLinux ''
      echo "running unit tests for rules.rego" >&2
      testdir=$(mktemp -d)
      cp src/tools/genpolicy/rules.rego ${./rules_test.rego} "$testdir"
      cp ${./rules_test_data.json} "$testdir/data.json"
      opa test "$testdir"
    '';
  };

  cargoNixPackage = callPackage ./Cargo.nix {
    localCratesSrc = path: src + path;
    # Build with the toolchain kata pins in rust-toolchain.toml, as upstream does, rather than nixpkgs' rustc.
    buildRustCrateForPkgs =
      pkgs:
      pkgs.crate2nixBuildRustCrate.override rec {
        rustc =
          let
            inherit (pkgs.buildPackages) fenix;
            native = (fenix.toolchainOf rustToolchain).withComponents [
              "cargo"
              "clippy"
              "rust-std"
              "rustc"
            ];
            inherit (pkgs.stdenv) hostPlatform buildPlatform;
          in
          # When cross-compiling (e.g. pkgsStatic's musl genpolicy), add the target's standard library.
          if hostPlatform.rust.rustcTarget == buildPlatform.rust.rustcTarget then
            native
          else
            fenix.combine [
              native
              (fenix.targets.${hostPlatform.rust.rustcTarget}.toolchainOf rustToolchain).rust-std
            ];
        cargo = rustc;
        clippy = rustc;
        defaultCodegenUnits = 16;
      };
    crate2nixConfig =
      { pkgs, ... }:
      {
        # nixpkgs' aws-lc-sys override links the system aws-lc; we build the vendored one instead (see crates.aws-lc-sys).
        defaultCrateOverrides = pkgs.defaultCrateOverrides // {
          aws-lc-sys = _: { };
        };
        allCrates = {
          nativeBuildInputs = with pkgs; [
            cmake
            pkg-config
            protobuf
          ];
          buildInputs = with pkgs; [
            openssl
            openssl.dev
            zlib
          ];
        };
        crates = {
          openssl-sys.env.OPENSSL_NO_VENDOR = "1";
          aws-lc-sys.env = {
            AWS_LC_SYS_USE_SYSTEM = "0";
            AWS_LC_SYS_CMAKE_BUILDER = "1";
          };
          # libseccomp and lvm2 are Linux-only, so they can't go in allCrates above.
          libseccomp-sys.buildInputs = with pkgs; [
            libseccomp
            libseccomp.dev
            libseccomp.lib
          ];
          kata-agent = {
            buildInputs = with pkgs; [
              rustPlatform.bindgenHook
              lvm2
              libseccomp
              libseccomp.dev
              libseccomp.lib
            ];
            env.LIBC = "gnu";
            preBuild = ''
              substitute src/version.rs.in src/version.rs \
                --replace-fail @AGENT_VERSION@ ${version} \
                --replace-fail @API_VERSION@ 0.0.1 \
                --replace-fail @VERSION_COMMIT@ ${version} \
                --replace-fail @COMMIT@ ""
            '';
          };
          shim.preBuild = ''
            substitute src/config.rs.in src/config.rs \
              --replace-fail @PROJECT_NAME@ "Kata Containers" \
              --replace-fail @RUNTIME_VERSION@ ${version} \
              --replace-fail @COMMIT@ none \
              --replace-fail @RUNTIME_NAME@ containerd-shim-kata-v2 \
              --replace-fail @CONTAINERD_RUNTIME_NAME@ io.containerd.kata.v2
          '';
          # On darwin, strip dylib load commands the linker leaves behind but no symbol references.
          # The instance prompting this is libc 0.2.x's `#[link(name = "iconv")]` on the apple FFI bindings:
          # rustc emits `-liconv` for every Rust binary that links libc, which the macOS linker resolves to a
          # build-host nix-store path inside LC_LOAD_DYLIB. See https://github.com/rust-lang/libc/issues/2870.
          # The darwin overlay in overlays/runtimepkgs.nix asserts the result.
          # TODO(sespiros): DROP once kata's Cargo.lock pins a libc that no longer emits the directive (libc 1.0 milestone).
          genpolicy.extraRustcOpts = lib.optionals pkgs.stdenv.hostPlatform.isDarwin [
            "-C"
            "link-arg=-Wl,-dead_strip_dylibs"
          ];
          genpolicy.preBuild = ''
            substitute src/version.rs.in src/version.rs \
              --replace-fail @COMMIT_INFO@ ""
          '';
        };
      };
  };
}
