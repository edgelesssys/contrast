# Copyright 2024 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  lib,
  pkgs,
  contrastPkgs,
  writeShellApplication,
  scripts,
}:

{
  generate = writeShellApplication {
    name = "generate";
    runtimeInputs = [
      scripts.generate-kata
      scripts.generate-go
      scripts.generate-docs
      scripts.generate-testdata
    ];
    text = ''
      generate-kata
      generate-go
      generate-docs
      generate-testdata
    '';
  };

  generate-kata = writeShellApplication {
    name = "generate-kata";
    runtimeInputs = [
      scripts.update-kata-cargo-nix
      scripts.update-kata-protos
      pkgs.gnused
      pkgs.jq
      pkgs.nix
    ];
    text = ''
      echo "Updating proto definitions from kata" >&2
      update-kata-protos

      echo "Updating src hash of kata.release-tarball" >&2
      ./packages/by-name/kata/release-tarball/update.sh

      echo "Regenerating kata Cargo.nix" >&2
      update-kata-cargo-nix

      echo "Updating hash of the kata Rust toolchain manifest" >&2
      toolchain=$(nix eval --json .#base.kata.source.rustToolchain)
      channel=$(jq -r .channel <<<"$toolchain")
      old_hash=$(jq -r .sha256 <<<"$toolchain")
      new_hash=$(nix store prefetch-file --json "https://static.rust-lang.org/dist/channel-rust-$channel.toml" | jq -r .hash)
      sed -i "s#$old_hash#$new_hash#" packages/by-name/kata/source/package.nix
    '';
  };

  generate-go = writeShellApplication {
    name = "generate-go";
    runtimeInputs = with pkgs; [
      go
      protobuf
      protoc-gen-go
      protoc-gen-go-grpc
      protoc-gen-go-ttrpc
      nix
      nix-update
      findutils
      gnugrep
      gnused
      scripts.go-directive-sync
      scripts.gofix
    ];
    text = ''
      echo "Syncing go directive versions in go.mod/go.work files" >&2
      go-directive-sync

      while IFS= read -r dir; do
        echo "Running go mod tidy on $dir" >&2
        go mod -C "$dir" tidy

        # go mod tidy bumps the go version if a dependency requires a newer one.
        # We need to run go-directive-sync again to sync the go version.
        go-directive-sync

        echo "Running go generate on $dir" >&2
        go generate -C "$dir" ./...
      done < <(go list -f '{{.Dir}}' -m)

      # nix-update skips empty hashes, so replace them with a fake hash it will update.
      { grep -rlZ --include='*.nix' 'vendorHash = "";' packages/by-name/ || [[ $? == 1 ]]; } |
        xargs -0r sed -i 's#vendorHash = "";#vendorHash = "${lib.fakeHash}";#'

      # Notice: Order matters! Packages must be updated before their dependents.
      echo "Updating vendorHash of tdx-measure package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.tdx-measure
      echo "Updating vendorHash of tdxhost package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.tdxhost
      echo "Updating vendorHash of debugshell package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.debugshell
      echo "Updating vendorHash of fifo package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.fifo
      echo "Updating vendorHash of service-mesh package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.service-mesh
      echo "Updating vendorHash of sev-snp-measure package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.kata.sev-snp-measure
      echo "Updating imagepuller package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.imagepuller
      echo "Updating imagestore package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.imagestore
      echo "Updating vendorHash of initdata-processor package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.initdata-processor
      echo "Updating vendorHash of contrast package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.contrast.contrast
      echo "Updating vendorHash of imagepuller-benchmark package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.imagepuller-benchmark
      echo "Updating vendorHash of kernelconfig package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.kernelconfig
      echo "Updating vendorHash of policy-test package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.policy-test
      echo "Updating vendorHash of reachable-units package" >&2
      nix-update --version=skip --flake legacyPackages.x86_64-linux.base.reachable-units

      gofix
    '';
  };

  generate-docs = writeShellApplication {
    name = "generate-docs";
    runtimeInputs = with pkgs; [
      nix
      nix-update
      yarn-berry_4.yarn-berry-fetcher
    ];
    text = ''
      echo "Updating yarn missing-hashes.json of contrast.docs package" >&2
      yarn-berry-fetcher missing-hashes docs/yarn.lock > docs/missing-hashes.json
      echo "Updating yarn offlineCache hash of contrast.docs package" >&2
      nix-update --version=skip --flake \
        --override-filename=packages/by-name/contrast/docs/package.nix \
        legacyPackages.x86_64-linux.base.contrast.docs
    '';
  };

  generate-testdata = writeShellApplication {
    name = "generate-testdata";
    runtimeInputs = [ pkgs.nix ];
    text = ''
      echo "Updating default kata-container configuration toml files" >&2
      nix run .#base.scripts.update-kata-configurations

      echo "Updating default kata kernel configuration files" >&2
      nix run .#base.scripts.update-kernel-configurations

      echo "Updating expected systemd units of the podvm image" >&2
      nix run .#base.scripts.update-systemd-units
    '';
  };

  govulncheck = writeShellApplication {
    name = "govulncheck";
    runtimeInputs = with pkgs; [
      go
      govulncheck
    ];
    text = ''
      exitcode=0

      tags="${lib.concatStringsSep "," contrastPkgs.contrast.contrast.tags}"
      while IFS= read -r dir; do
        echo "Running govulncheck -tags $tags on $dir"
        CGO_ENABLED=0 govulncheck -C "$dir" -tags "$tags" ./... || exitcode=$?
      done < <(go list -f '{{.Dir}}' -m)

      exit $exitcode
    '';
  };

  govulncheck-fix = writeShellApplication {
    name = "govulncheck-fix";
    runtimeInputs = with pkgs; [
      go
      govulncheck
      jq
      gawk
      gnugrep
      gnused
      coreutils
      nix
      nix-update
      scripts.generate
    ];
    runtimeEnv.GOVULNCHECK_TAGS = lib.concatStringsSep "," contrastPkgs.contrast.contrast.tags;
    text = builtins.readFile ./govulncheck-fix.sh;
  };

  gofix = writeShellApplication {
    name = "gofix";
    runtimeInputs = with pkgs; [
      go
      gopls
      gotools
    ];
    text = ''
      exitcode=0

      export GOFLAGS="-tags=${lib.concatStringsSep "," contrastPkgs.contrast.contrast.tags}"
      export CGO_ENABLED=0

      while IFS= read -r dir; do
        echo "Running go fix on $dir"
        go fix -C "$dir" ./... || exitcode=$?
      done < <(go list -f '{{.Dir}}' -m)

      while IFS= read -r dir; do
        echo "Running modernize on $dir"
        (cd "$dir" && modernize -fix ./...) || exitcode=$?
      done < <(go list -f '{{.Dir}}' -m)

      exit $exitcode
    '';
  };

  golangci-lint = writeShellApplication {
    name = "golangci-lint";
    runtimeInputs = with pkgs; [
      go
      golangci-lint
    ];
    text = ''
      exitcode=0

      tags="${lib.concatStringsSep "," contrastPkgs.contrast.contrast.tags}"
      while IFS= read -r dir; do
        echo "Running golangci-lint with tags $tags on $dir" >&2
        CGO_ENABLED=0 golangci-lint run --build-tags "$tags" "$dir/..." || exitcode=$?
      done < <(go list -f '{{.Dir}}' -m)

      echo "Verifying golangci-lint config" >&2
      golangci-lint config verify || exitcode=$?

      exit $exitcode
    '';
  };

  go-licenses-check = writeShellApplication {
    name = "go-licenses-check";
    runtimeInputs = with pkgs; [
      go
      go-licenses
    ];
    text = ''
      exitcode=0

      ignoreFlags=(
        --ignore github.com/edgelesssys/contrast
        --ignore github.com/rootless-containers/proto/go-proto # Apache-2.0, but not correctly recognized https://github.com/rootless-containers/proto/issues/5
        --ignore github.com/cyphar/filepath-securejoin # MPL-2.0, which is reciprocal but only for the original source.
        --ignore filippo.io/nistec/internal/fiat # permissive fiat-crypto (BSD-1-Clause) license, misclassified as unknown by go-licenses.
      )

      tags="${lib.concatStringsSep "," contrastPkgs.contrast.contrast.tags}"
      while IFS= read -r dir; do
        echo "Downloading Go dependencies for license check" >&2
        go mod -C "$dir" download
        echo "Running go-licenses with tags $tags on $dir" >&2
        GOFLAGS="-tags=$tags" go-licenses check \
          "''${ignoreFlags[@]}" \
          --disallowed_types=restricted,reciprocal,forbidden,unknown \
          "$dir/..." || exitcode=$?
      done < <(go list -f '{{.Dir}}' -m)

      exit $exitcode
    '';
  };

  # Use: go-closure ./foo/... ./bar/...
  go-closure = writeShellApplication {
    name = "go-closure";
    runtimeInputs = with pkgs; [ go ];
    text = ''
      tags="${lib.concatStringsSep "," contrastPkgs.contrast.e2e.tags}"
      go list -tags "$tags" -deps -f '{{ if ne .Module nil }}{{ if .Module.Main }}{{ .ImportPath }}{{ end }}{{ end }}' "$@" | sort
    '';
  };

  kubectl-wait-ready = writeShellApplication {
    name = "kubectl-wait-ready";
    runtimeInputs = with pkgs; [ kubectl ];
    text = ''
      namespace=$1
      name=$2

      echo "Waiting for $name.$namespace to become ready" >&2

      timeout=180

      interval=4
      while [[ $timeout -gt 0 ]]; do
        if kubectl -n "$namespace" get pods -o custom-columns=LABELS:.metadata.labels | grep -q "app.kubernetes.io/name:$name"; then
          break
        fi
        sleep "$interval"
        timeout=$((timeout - interval))
      done

      kubectl wait \
         --namespace "$namespace" \
         --selector "app.kubernetes.io/name=$name" \
         --for=condition=Ready \
         --timeout="''${timeout}s" \
         pods
    '';
  };

  kubectl-wait-coordinator = writeShellApplication {
    name = "kubectl-wait-coordinator";
    runtimeInputs = with pkgs; [ kubectl ];
    text = ''
      namespace=$1
      name="coordinator-0"

      echo "Waiting for $name.$namespace to become ready" >&2

      timeout=180

      interval=4
      while [[ $timeout -gt 0 ]]; do
        if kubectl -n "$namespace" get pods "$name"; then
          break
        fi
        sleep "$interval"
        timeout=$((timeout - interval))
      done

      kubectl wait \
         --namespace "$namespace" \
         --for=jsonpath='{.status.phase}'=Running \
         --timeout="''${timeout}s" \
         pod/$name
    '';
  };

  update-contrast-releases = writeShellApplication {
    name = "update-contrast-releases";
    runtimeInputs = with pkgs; [ jq ];
    text = builtins.readFile ./update-contrast-releases.sh;
  };

  update-release-urls = writeShellApplication {
    name = "update-release-urls";
    runtimeInputs = with pkgs; [
      coreutils
      findutils
      gnused
    ];
    text = ''
      tag='[a-zA-Z0-9_.-]+'
      sha='(@sha256:([a-fA-F0-9]{64}|\.\.\.))*'

      while IFS= read -r replacement; do
        # Get the base name (no tag/sha) and escape dots.
        image_source=$(echo "$replacement" | sed "s/:.*//" | sed "s/\./\\\./g")

        # Get the pinned image that we want to insert, including tag and sha.
        image_target=$(echo "$replacement" | cut -d"=" -f2)

        # expr matches the images we want to replace.
        expr="$image_source:$tag($sha)?"

        # Run replace over all files.
        find "./docs/versioned_docs/version-$MAJOR_MINOR" -type f -exec sed -i -r "s#$expr#$image_target#g" {} \;
      done <"../image-replacements.txt"

      # Replace release artifact download links with the versioned ones.
      repo_url='github\.com/edgelesssys/contrast/releases'
      link_source="$repo_url/(latest/download|download/$tag)/"
      link_target="$repo_url/download/$VERSION/"
      find "./docs/versioned_docs/version-$MAJOR_MINOR" -type f -exec sed -i -r "s#$link_source#$link_target#g" {} \;

      # Pin the release version in the verification instructions, also replacing a previous patch release.
      version_source='^contrast_release=(\$\(gh release view --repo edgelesssys/contrast --json tagName -q \.tagName\)|v[0-9]+\.[0-9]+\.[0-9]+)$'
      find "./docs/versioned_docs/version-$MAJOR_MINOR" -type f -exec sed -i -r "s#$version_source#contrast_release=$VERSION#" {} \;
    '';
  };

  # Usage: cat events.log | parse-blocked-by-policy
  parse-blocked-by-policy = writeShellApplication {
    name = "parse-blocked-by-policy";
    runtimeInputs = with pkgs; [
      gnugrep
      gnused
    ];
    text = ''
      set -euo pipefail
      grep "CreateContainerRequest is blocked by policy" |
      sed 's| /run/measured-cfg/policy.rego:|\nagent_policy:|g' |
      sed 's/\\"/"/g'
    '';
  };

  # Usage: cat deployment.yml | extract-policies
  extract-policies = writeShellApplication {
    name = "extract-policies";
    runtimeInputs = with pkgs; [ yq-go ];
    text = ''
      set -euo pipefail
      while read -r line; do
          if [[ "$line" == "---" ]]; then
              continue
          fi
          name=$(echo "$line" | cut -d' ' -f1)
          namespace=$(echo "$line" | cut -d' ' -f2)
          policy=$(echo "$line" | cut -d' ' -f3)
          if [[ -z "$policy" ]]; then
              continue
          fi
          echo "Extracting policy for $namespace.$name" >&2
          echo "$policy" | base64 -d | gunzip > "$namespace.$name.initdata.toml"
          yq --input-format toml '.data["policy.rego"]' < "$namespace.$name.initdata.toml" > "$namespace.$name.policy.rego"
      done < <(
        yq '.metadata.name
          + " " + (
            .metadata.namespace
            // "default"
          ) + " " + (
            .spec.template.metadata.annotations["io.katacontainers.config.hypervisor.cc_init_data"]
            // .metadata.annotations["io.katacontainers.config.hypervisor.cc_init_data"]
          )'
      )
    '';
  };

  merge-kube-config = writeShellApplication {
    name = "merge-kube-config";
    runtimeInputs = with pkgs; [ yq-go ];
    text = ''
      set -euo pipefail
      mergedConfig=$(mktemp)
      KUBECONFIG_BAK=''${KUBECONFIG:-~/.kube/config}
      KUBECONFIG=$1:''${KUBECONFIG_BAK} kubectl config view --flatten > "$mergedConfig"
      newContext=$(yq -r '.contexts.[0].name' "$1")
      declare -x newContext
      yq -i '.current-context = env(newContext)' "$mergedConfig"
      targetFile="''${KUBECONFIG_BAK%%:*}"
      mkdir -p "$(dirname "$targetFile")"
      mv "$mergedConfig" "$targetFile"
    '';
  };

  # Usage: get-credentials $gcloudSecretRef $platformString
  get-credentials = writeShellApplication {
    name = "get-credentials";
    runtimeInputs = with pkgs; [
      google-cloud-sdk
      scripts.merge-kube-config
      gnused
    ];
    text = ''
      set -euo pipefail
      tmpConfig=$(mktemp)
      gcloud secrets versions access "$1" --out-file="$tmpConfig"
      merge-kube-config "$tmpConfig"
      sed --follow-symlinks -i "s/^default_platform=.*/default_platform=\"$2\"/" justfile.env
    '';
  };

  # Usage: get-ghcr-read-token $gcloudSecretRef
  get-ghcr-read-token = writeShellApplication {
    name = "get-ghcr-read-token";
    runtimeInputs = with pkgs; [
      google-cloud-sdk
    ];
    text = ''
      set -euo pipefail
      gcloud secrets versions access "$1"
    '';
  };

  cleanup-bare-metal = writeShellApplication {
    name = "cleanup-bare-metal";
    runtimeInputs = with pkgs; [
      busybox
      kubectl
      yq-go
      scripts.cleanup-images
    ];
    text = builtins.readFile ./cleanup-bare-metal.sh;
  };

  cleanup-images = writeShellApplication {
    name = "cleanup-images";
    runtimeInputs = with pkgs; [
      gnugrep
      busybox
      containerd
    ];
    text = builtins.readFile ./cleanup-images.sh;
  };

  # Sync the go directive between go.mod/go.work files (that is, the 'go' statement of these files).
  # We take the latest version we find and use that everywhere.
  go-directive-sync = writeShellApplication {
    name = "go-directive-sync";
    runtimeInputs = with pkgs; [
      go
      findutils
      coreutils
      gnused
    ];
    text = ''
      set -euo pipefail

      modFiles=$(find . -regex '.*/go[.]\(mod\|work\)$')

      goVers=()
      while IFS= read -r f; do
        ver=$(grep -E '^go [0-9]+[.][0-9]+([.][0-9]+)?$' "$f")
        goVers+=("$ver")
      done <<< "$modFiles"

      maxVer=$(printf "%s\n" "''${goVers[@]}" | sort -V | tail -n1)

      while IFS= read -r f; do
        sed -i "s/^go [0-9]\+\.[0-9]\+\(\.[0-9]\+\)\?$/''${maxVer}/" "$f"
      done <<< "$modFiles"
    '';
  };

  lint-no-debug = writeShellApplication {
    name = "lint-no-debug";
    runtimeInputs = with pkgs; [ gnugrep ];
    text = ''
      exitcode=0
      for file in "$@"; do
        if grep -i -q -E 'debug.* \? true,' "$file"; then
          echo "Found enabled debug option in $file" >&2
          exitcode=1
        fi
      done
      exit $exitcode
    '';
  };

  cleanup-namespaces = writeShellApplication {
    name = "cleanup-namespaces";
    runtimeInputs = [
      pkgs.kubectl
      contrastPkgs.fifo
    ];
    text = builtins.readFile ./cleanup-namespaces.sh;
  };

  cleanup-containerd = writeShellApplication {
    name = "cleanup-containerd";
    runtimeInputs = with pkgs; [ cri-tools ];
    text = ''
      declare address
      if [[ -S "/host/run/k3s/containerd/containerd.sock" ]]; then
        address="/host/run/k3s/containerd/containerd.sock"
      elif [[ -S "/host/run/containerd/containerd.sock" ]]; then
        address="/host/run/containerd/containerd.sock"
      else
        echo "No containerd socket found at /run/containerd/containerd.sock or /run/k3s/containerd/containerd.sock"
        exit 1
      fi
      crictl --runtime-endpoint "unix://$address" rmi --prune
    '';
  };

  update-kata-configurations =
    let
      update-kata-configurations = pkgs.buildGoModule {
        inherit (contrastPkgs.contrast.contrast) vendorHash;
        name = "nodeinstaller-kataconfig-update-testdata";
        src =
          let
            inherit (lib) fileset path hasSuffix;
            root = ../.;
          in
          lib.fileset.toSource {
            inherit root;
            fileset = fileset.unions [
              (path.append root "go.mod")
              (path.append root "go.sum")
              (path.append root "apitypes/go.mod")
              (path.append root "apitypes/go.sum")
              (path.append root "sdk/go.mod")
              (path.append root "sdk/go.sum")
              (fileset.fileFilter (file: hasSuffix ".go" file.name) (path.append root "internal/platforms"))
              (fileset.fileFilter (file: hasSuffix ".go" file.name) (path.append root "nodeinstaller"))
            ];
          };
        proxyVendor = true;
        subPackages = [ "nodeinstaller/internal/kataconfig/update-testdata" ];
        env.CGO_ENABLED = 0;
        ldflags = [ "-s" ];
        doCheck = false;
      };
      update-kata-configurations-rs = update-kata-configurations.overrideAttrs (
        _finalAttrs: prevAttrs: {
          tags = prevAttrs.tags or [ ] ++ [ "runtimers" ];
          postInstall = prevAttrs.postInstall or "" + ''
            mv $out/bin/update-testdata $out/bin/update-testdata-rs
          '';
        }
      );
    in
    writeShellApplication {
      name = "update-kata-configurations";
      runtimeInputs = [
        update-kata-configurations
        update-kata-configurations-rs
        pkgs.git
      ];
      text = # bash
        ''
          update-testdata ${contrastPkgs.kata.release-tarball.go} "$(git rev-parse --show-toplevel)"
          update-testdata-rs ${contrastPkgs.kata.release-tarball.rust} "$(git rev-parse --show-toplevel)"
        '';
    };

  update-kata-protos = writeShellApplication {
    name = "update-kata-protos";
    runtimeInputs = with pkgs; [
      git
      gnused
    ];
    text = # bash
      ''
        proto_src="src/libs/protocols/protos/confidential_data_hub.proto"
        proto_target="$(git rev-parse --show-toplevel)/internal/katacomponents/katacomponents.proto"
        cat > "$proto_target"<< EOF
        // Copied from kata-containers/$proto_src
        // Version: ${contrastPkgs.kata.runtime.version}

        EOF
        sed '/package api;/a         option go_package = "github.com/edgelesssys/contrast/internal/katacomponents";' \
          "${contrastPkgs.kata.runtime.src}/$proto_src" >> "$proto_target"
      '';
  };

  update-kernel-configurations = writeShellApplication {
    name = "update-kernel-configurations";
    runtimeInputs = [
      (contrastPkgs.kernelconfig.overrideAttrs (_: {
        # This is supposed to run after changes were made to the config and to update them in the expected testdata,
        # but the tests require the testdata to be up-to-date.
        doCheck = false;
      }))
      pkgs.git
    ];
    text = # bash
      ''
        update-base ${contrastPkgs.kata.release-tarball.go} "$(git rev-parse --show-toplevel)"
      '';
  };

  update-systemd-units = writeShellApplication {
    name = "update-systemd-units";
    runtimeInputs = [ pkgs.git ];
    text = # bash
      ''
        dir="$(git rev-parse --show-toplevel)/e2e/systemd-units"
        install -m 644 ${contrastPkgs.kata.systemd-units} "$dir/expected-units.txt"
        install -m 644 ${
          contrastPkgs.kata.systemd-units.override {
            inherit (contrastPkgs.contrast.node-installer-image.gpu) os-image;
          }
        } "$dir/expected-units-gpu.txt"
      '';
  };

  # Usage: update-nvidia-driver [version]
  # Without an argument, only the hashes of the currently pinned version are refreshed.
  update-nvidia-driver = writeShellApplication {
    name = "update-nvidia-driver";
    runtimeInputs = with pkgs; [
      git
      gnused
      nix
      nix-update
    ];
    text = # bash
      ''
        driverFile="packages/by-name/nvidia-driver/driver.nix"
        cd "$(git rev-parse --show-toplevel)"

        if [[ $# -gt 0 ]]; then
          echo "Pinning NVIDIA driver to $1" >&2
          sed -i -E "s|^([[:space:]]*)version = \"[0-9.]+\";|\1version = \"$1\";|" "$driverFile"
        fi

        echo "Realising the kernel config the driver is built against" >&2
        nix eval --raw .#legacyPackages.x86_64-linux.base.nvidia-driver.src.outputHash >/dev/null

        echo "Updating sha256_64bit of the NVIDIA driver" >&2
        nix-update --version=skip --override-filename="$driverFile" --flake \
          legacyPackages.x86_64-linux.base.nvidia-driver

        echo "Updating openSha256 of the NVIDIA open kernel modules" >&2
        nix-update --version=skip --override-filename="$driverFile" --flake \
          legacyPackages.x86_64-linux.base.nvidia-driver.open
      '';
  };

  nix-gc = writeShellApplication {
    name = "nix-gc";
    runtimeInputs = with pkgs; [ busybox ];
    text = ''
      total=$(df -P /host/nix | tail -1 | awk '{print $2}')
      avail=$(df -P /host/nix | tail -1 | awk '{print $4}')
      over=$((total * 1 / 4 - avail)) # Keep 25% of the disk space free
      over=$((over < 0 ? 0 : over * 1024)) # Convert to bytes
      echo "Running nix garbage collection, deleting $over Bytes of store paths"
      nsenter --target 1 --mount -- /root/.nix-profile/bin/nix store gc --max "$over"
    '';
  };

  get-nvidia-rim-ids = writeShellApplication {
    name = "get-nvidia-rim-ids";
    runtimeInputs = with pkgs; [
      curl
      jq
    ];
    text = ''
      curl -fsSL https://rim.attestation.nvidia.com/v1/rim/ids | jq 'del(.request_id)'
    '';
  };

  get-nvidia-cc-gpus = writeShellApplication {
    name = "get-nvidia-cc-gpus";
    runtimeInputs = with pkgs; [
      curl
      jq
      gnused
    ];
    text = ''
      readonly url="https://www.nvidia.com/content/dam/en-zz/Solutions/data-center/solutions/confidential-computing/compatibility-matrix/secure-ai-compatibility-matrix-v0.01.js"

      driverVer="$1"
      export driverVer

      curl -fsSL  "$url" \
        | sed -n '/const matrix = \[/,/];/p' \
        | sed 's/const matrix = //' \
        | sed 's/];/{}]/' \
        | jq -r --arg driverVer "$driverVer" '.[]
          | select(."CUDA Driver" == $driverVer)
          | select(."Confidential Computing Mode" == "Single GPU Passthrough")
          | select(."RIM Status" == "Released")
          | .Description
        ' \
        | sort -u
    '';
  };

  get-sync-ticket = writeShellApplication {
    name = "get-sync-ticket";
    runtimeInputs = [ contrastPkgs.fifo ];
    text = ''
      echo "Waiting for sync ticket" >&2
      fifo acquire "$@"
    '';
  };

  release-sync-ticket = writeShellApplication {
    name = "release-sync-ticket";
    runtimeInputs = [ contrastPkgs.fifo ];
    text = ''
      echo "Releasing fifo ticket $1" >&2
      if ! fifo release "$1"; then
        echo "Warning: failed to release sync ticket $1" >&2
      else
        echo "Successfully released fifo with ticket $1" >&2
      fi
    '';
  };

  check-sidebar = writeShellApplication {
    name = "check-sidebar";
    runtimeInputs = [ pkgs.nodejs ];
    text = ''
      node ${./check-sidebar.cjs} "$@"
    '';
  };

  # ascii-lint ensures that documentation files are restricted to the ASCII character set.
  ascii-lint = writeShellApplication {
    name = "ascii-lint";
    runtimeInputs = [ pkgs.gnugrep ];
    text = ''
      # The range expression below is locale-dependent, we want it to work in standard ASCII.
      export LC_ALL="C"
      # Printable ASCII range is 0x20 SPACE to 0x7E TILDE.
      if grep -n '[^ -~]' "$@"; then
        echo "Found non-ASCII characters in above files. Is this an AI generated text?" >&2
        exit 1
      fi
    '';
  };

  docs-selfref-lint = writeShellApplication {
    name = "docs-selfref-lint";
    runtimeInputs = with pkgs; [ gnugrep ];
    text = ''
      echo "Checking for internal documentation references to docs.edgeless.systems/contrast" >&2
      if grep -lF 'docs.edgeless.systems/contrast' "$@"; then
        echo "Found a references to docs.edgeless.systems/contrast" >&2
        echo "Please use relative links for internal documentation references." >&2
        exit 1
      fi
    '';
  };

  # Use after adding a new image to the imagepuller-benchmark, to write the
  # maximum allowed storage usage to the benchmark file.
  imagepuller-benchmark-update-sizes = writeShellApplication {
    name = "imagepuller-benchmark-update-sizes";
    runtimeInputs = with pkgs; [
      docker
      jq
    ];
    text = ''
      TOLERANCE=120 # storage must not exceed 120% of the uncompressed image size
      total_size=0

      INPUT_FILE="./tools/imagepuller-benchmark/benchmark.json"
      TMP_FILE="$(mktemp)"
      cp "$INPUT_FILE" "$TMP_FILE"

      keys=$(jq -r 'keys[]' "$TMP_FILE")
      for key in $keys; do
          has_image=$(jq -r --arg k "$key" '.[$k] | has("image")' "$TMP_FILE")
          if [[ "$has_image" == "true" ]]; then
              image=$(jq -r --arg k "$key" '.[$k].image' "$TMP_FILE")
              docker pull "$image" > /dev/null
              size=$(docker inspect -f "{{ .Size }}" "$image")
              size_mb=$(( size / 1024 / 1024 ))
              size_mb_with_margin=$(( (size_mb * TOLERANCE) / 100 ))
              total_size=$(( total_size + size_mb_with_margin ))
              jq --arg k "$key" --argjson s "$size_mb_with_margin" \
                 '.[$k].storage = $s' \
                 "$TMP_FILE" > "''${TMP_FILE}.new"
              mv "''${TMP_FILE}.new" "$TMP_FILE"
          fi
      done

      jq --argjson total "$total_size" \
        '.continuous.storage = $total' \
        "$TMP_FILE" > "''${TMP_FILE}.new"

      mv "$TMP_FILE.new" "$INPUT_FILE"
    '';
  };

  imagepuller-benchmark = writeShellApplication {
    name = "imagepuller-benchmark";
    runtimeInputs = [
      contrastPkgs.imagepuller
      contrastPkgs.imagepuller-benchmark
    ];
    text = ''
      sudo ${lib.getExe contrastPkgs.imagepuller-benchmark} \
        ${lib.getExe contrastPkgs.imagepuller} \
        ./tools/imagepuller-benchmark/benchmark.json \
        -a imagepuller.toml
    '';
  };

  mdsh-fmt = writeShellApplication {
    name = "mdsh-fmt";
    runtimeInputs = with pkgs; [
      mdsh
      jq
    ];
    text = ''
      mdsh --inputs "$@"
    '';
  };

  bump-version = writeShellApplication {
    name = "bump-version";
    runtimeInputs = with pkgs; [ gnused ];
    text = ''
      version=$1
      echo -n "$version" > version.txt

      # The apitypes and sdk Go modules are released together with Contrast, as v0.<minor>.<patch>.
      release="''${version%%-*}"

      sed -i -E "s#(edgelesssys/contrast) v[^ ]+#\1 v$release#" sdk/go.mod
      sed -i -E "s#(edgelesssys/contrast/(apitypes|sdk)) v[^ ]+#\1 v0.''${release#*.}#" go.mod sdk/go.mod policy-test/go.mod
    '';
  };
}
