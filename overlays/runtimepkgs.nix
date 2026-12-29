# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

final: prev:

if prev.stdenv.hostPlatform.system == "x86_64-linux" then
  { }
else
  {
    contrastPkgs = prev.contrastPkgs.overrideScope (
      _cFinal: cPrev: {
        # genpolicy needs to be built natively since macOS doesn't support static binaries.
        contrastPkgsStatic = final.runtimePkgs.contrastPkgsStatic.overrideScope (
          _: _: {
            kata = final.runtimePkgs.contrastPkgsStatic.kata.overrideScope (
              _: _: {
                # On darwin, assert the binary has no /nix/store dylib paths in its load commands.
                # kata/source/package.nix strips the unused iconv load command (crates.genpolicy.extraRustcOpts).
                genpolicy = cPrev.kata.genpolicy.overrideAttrs (oldAttrs: {
                  # Regression guard: assert the darwin binary only loads
                  # dylibs shipped with macOS. `otool -L`'s first line is the
                  # binary's own path, so skip it. Catches anything new
                  # dyld-linked from nixpkgs or the build host (Homebrew,
                  # /usr/local), not just iconv.
                  postInstall =
                    (oldAttrs.postInstall or "")
                    + prev.lib.optionalString prev.stdenv.hostPlatform.isDarwin ''
                      foreign_deps=$(otool -L "$out/bin/genpolicy" | tail -n +2 | grep -Ev '^[[:space:]]+(/usr/lib/|/System/Library/)' || true)
                      if [[ -n "$foreign_deps" ]]; then
                        echo "error: genpolicy loads dylibs that don't ship with macOS:" >&2
                        echo "$foreign_deps" >&2
                        exit 1
                      fi
                    '';
                });
              }
            );
          }
        );

        kata = cPrev.kata.overrideScope (
          _: _: {
            inherit (final.runtimePkgs.kata)
              agent
              image
              kernel-uvm
              kernel-uvm-gpu
              runtime
              runtime-rs
              calculateSnpLaunchDigest
              calculateTdxLaunchDigests
              qemuACPIBlobs
              ;
          }
        );

        contrast = cPrev.contrast.overrideScope (
          _: _: {
            inherit (final.runtimePkgs.contrast)
              coordinator
              initializer
              node-installer-image
              nodeinstaller
              reference-values
              snp-launch-digests
              ;
          }
        );

        inherit (final.runtimePkgs)
          badaml-payload
          debugshell
          service-mesh
          k8s-log-collector
          smoke-test
          tdxhost
          boot-microvm
          qemu-cc
          pause-bundle
          OVMF-SNP
          OVMF-TDX
          ;

        scripts = cPrev.scripts.overrideScope (
          _: _: {
            inherit (final.runtimePkgs.scripts)
              cleanup-bare-metal
              cleanup-images
              cleanup-containerd
              nix-gc
              sev-snp-measure-consistency
              ;
          }
        );

        inherit (final.runtimePkgs) containers;

        sbom = final.runtimePkgs.sbom.overrideAttrs (prevSbom: {
          passthru = prevSbom.passthru // {
            inherit (cPrev.sbom) cli;
          };
        });
      }
    );
  }
