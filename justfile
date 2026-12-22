default_cli := "contrast.cli"
default_deploy_target := "openssl"
default_platform := "${default_platform}"
default_set := "${set}"
workspace_dir := "workspace"
default_collateral_proxy := "http://collateral-proxy.default.svc"

# Undeploy, rebuild, deploy.
default target=default_deploy_target platform=default_platform cli=default_cli: soft-clean coordinator initializer openssl port-forwarder service-mesh-proxy memdump debugshell (deploy target cli platform) set-manifest verify (wait-for-workload target)

# Build and push a container image.
push target set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p {{ workspace_dir }}
    echo "Pushing container $container_registry/contrast/{{ target }}"
    nix run -L .#{{ set }}.scripts.containers.push-{{ target }} -- "$container_registry/contrast/{{ target }}" "{{ workspace_dir }}/just.containerlookup" "{{ workspace_dir }}/layers-cache.json"

coordinator: (push "coordinator")

openssl: (push "openssl")

port-forwarder: (push "port-forwarder")

service-mesh-proxy: (push "service-mesh-proxy")

initializer: (push "initializer")

memdump: (push "memdump")

debugshell: (push "debugshell")

k8s-log-collector: (push "k8s-log-collector")

strongswan: (push "strongswan")

large-compressed: (push "large-compressed")

# Download all logs (pod logs + host journal). Deploys the log-collector if not already running.
download-logs set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    # Only push if not already pushed (e.g. by _e2e).
    if ! grep -q "k8s-log-collector" "{{ workspace_dir }}/just.containerlookup" 2>/dev/null; then
      just k8s-log-collector
    fi
    namespace_file="{{ workspace_dir }}/just.namespace"
    if [[ ! -f "$namespace_file" ]]; then
      echo "No namespace file found at $namespace_file. Deploy something first." >&2
      exit 1
    fi
    nix run .#{{ set }}.scripts.get-logs -- download "$namespace_file"

containerd-reproducer set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    read tag digest < <(nix run -L .#{{ set }}.scripts.containers.push-containerd-reproducer -- $container_registry | tail -n 1)
    echo "ghcr.io/edgelesssys/contrast/containerd-reproducer:latest-tag=$container_registry/contrast/containerd-reproducer:$tag" >> {{ workspace_dir }}/just.containerlookup
    echo "ghcr.io/edgelesssys/contrast/containerd-reproducer:latest-digest=$container_registry/contrast/containerd-reproducer@$digest" >> {{ workspace_dir }}/just.containerlookup

# Build the node-installer, containerize and push it.
node-installer platform=default_platform:
    #!/usr/bin/env bash
    set -euo pipefail
    case {{ platform }} in
        "Metal-QEMU-SNP"|"Metal-QEMU-TDX"|"Metal-QEMU-Insecure")
            just push "node-installer-kata"
        ;;
        "Metal-QEMU-SNP-GPU"|"Metal-QEMU-TDX-GPU"|"Metal-QEMU-Insecure-GPU")
            just push "node-installer-kata-gpu"
        ;;
        *)
            echo "Unsupported platform: {{ platform }}"
            exit 1
        ;;
    esac

# Print the StorageClass our clusters label as the default one, if any.
_storage-class:
    @kubectl get storageclass -l ci.contrast.edgeless.systems/is-default-class=true -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true

# Get all used platform names in a comma-separated string
collect-platforms platform=default_platform set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    deployment=$( [[ -e "./{{ workspace_dir }}/deployment" ]] && printf '%s' "./{{ workspace_dir }}/deployment" || printf '' )
    nix shell .#{{ set }}.contrast.resourcegen --command resourcegen \
        --platform {{ platform }} \
        --deployment "$deployment" \
        collect-platforms

# Some e2e tests require a specific Nix package set and/or debug to build correctly. Auto-select these based on the test name.
e2e target=default_deploy_target platform=default_platform set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    declare -A required_sets=(
        [badaml-vuln]=badaml+no-aml-sandbox
        [badaml-sandbox]=badaml
        [systemd-units]=base # The expected units are generated for the base set only.
    )
    declare -A required_debug=(
        [badaml-vuln]=true
        [badaml-sandbox]=true
        [systemd-units]=true
    )
    RESOLVED_SET="{{ set }}"
    if [[ -v "required_sets[{{ target }}]" ]]; then
        RESOLVED_SET="${required_sets[{{ target }}]}"
    fi
    RESOLVED_DEBUG="${debug:-false}"
    if [[ -v "required_debug[{{ target }}]" ]]; then
        RESOLVED_DEBUG="${required_debug[{{ target }}]}"
    fi
    echo "Using set=$RESOLVED_SET, debug=$RESOLVED_DEBUG for test '{{ target }}'"
    set="$RESOLVED_SET" debug="$RESOLVED_DEBUG" just _e2e {{ target }} {{ platform }}

_e2e target=default_deploy_target platform=default_platform set=default_set: soft-clean coordinator initializer openssl port-forwarder service-mesh-proxy memdump debugshell k8s-log-collector strongswan large-compressed (node-installer platform)
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ {{ target }} == "gpu" ]] ; then
        just request-fifo-ticket 90m
    fi
    if [[ -n "${contrast_ghcr_read:-}" ]]; then
        export CONTRAST_GHCR_READ="$contrast_ghcr_read"
    fi
    if [[ {{ target }} == "multi-runtime-class" ]]; then
        # both are required
        just push "node-installer-kata"
        just push "node-installer-kata-gpu"
    fi
    if [[ {{ target }} == "containerd-11644-reproducer" ]]; then
        just containerd-reproducer
    fi
    get_logs=$(nix build .#{{ set }}.scripts.get-logs --no-link --print-out-paths)
    # get-logs start waits until the namespace file is created, then spawns self-cleaning background tasks and exits.
    "$get_logs/bin/get-logs" start ./{{ workspace_dir }}/just.namespace &
    nix shell .#{{ set }}.contrast.e2e --command {{ target }}.test -test.v \
            --image-replacements ./{{ workspace_dir }}/just.containerlookup \
            --genpolicy-cache-path ./{{ workspace_dir }}/layers-cache.json \
            --namespace-file ./{{ workspace_dir }}/just.namespace \
            --platform {{ platform }} \
            --namespace-suffix=${namespace_suffix-} \
            --sync-ticket-file ./{{ workspace_dir }}/just.sync-ticket \
            --insecure-enable-debug-shell-access=${debug:-false}

# Run additional tests for a PR. Set `post` to `true` to auto-post the comment.
e2e-ci target platforms="all" post="false" set="testcase-default" debug_shell="false" skip_undeploy="false":
    #!/usr/bin/env bash
    set -euo pipefail
    platforms="{{ platforms }}"
    case "$platforms" in
        "all")
            platforms="Metal-QEMU-SNP,Metal-QEMU-TDX,Metal-QEMU-SNP-GPU,Metal-QEMU-TDX-GPU"
            ;;
        "snp")
            platforms="Metal-QEMU-SNP,Metal-QEMU-SNP-GPU"
            ;;
        "tdx")
            platforms="Metal-QEMU-TDX,Metal-QEMU-TDX-GPU"
            ;;
        "gpu")
            platforms="Metal-QEMU-SNP-GPU,Metal-QEMU-TDX-GPU"
            ;;
        *)
            ;;
    esac

    pr_number=""
    branch=$(git branch --show-current)
    if [[ "{{ post }}" == "true" ]]; then
        pr_number=$(gh pr view --json number --jq '.number' 2>/dev/null || true)
        if [[ -z "$pr_number" ]]; then
            echo "error: could not auto-detect PR for branch '$branch'" >&2
            exit 1
        fi
    fi

    results=()
    IFS=',' read -ra platform_list <<< "$platforms"
    for platform in "${platform_list[@]}"; do
        run_url=$(gh workflow run e2e_manual.yml \
            --ref "$branch" \
            -f "test-name={{ target }}" \
            -f "platform=$platform" \
            -f "set={{ set }}" \
            -f "skip-undeploy={{ skip_undeploy }}" \
            -f "debug-shell={{ debug_shell }}" \
            2>&1 | grep -oE 'https://[^ ]+/actions/runs/[0-9]+' || echo "")
        line="- [ ] [$platform, {{ target }}]($run_url)"
        results+=("$line")
        echo "$line"
    done

    if [[ -n "$pr_number" ]]; then
        echo ""
        comment=$(printf '%s\n' "${results[@]}")
        gh pr comment "$pr_number" --body "$comment"
        echo "Posted comment to PR #$pr_number"
    fi

e2e-release source platform=default_platform set=default_set: soft-clean k8s-log-collector
    #!/usr/bin/env bash
    set -euo pipefail
    nix build .#{{ set }}.scripts.get-logs
    mkdir -p ./{{ workspace_dir }}
    # get-logs start waits until the namespace file is created, then spawns self-cleaning background tasks and exits.
    nix run .#{{ set }}.scripts.get-logs start ./{{ workspace_dir }}/just.namespace &
    trap "kubectl delete -f ./{{ workspace_dir }}/log-collector.yaml; rm -f ./{{ workspace_dir }}/just.namespace" EXIT

    # Decide the artifact source from the argument: an https:// URL is fetched from S3, anything else is treated as a Github release tag.
    if [[ "{{ source }}" == https://* ]]; then
        source_args=(--s3-base-url "{{ source }}")
    else
        source_args=(--tag "{{ source }}")
    fi
    nix shell .#{{ set }}.contrast.e2e --command release.test -test.v \
            "${source_args[@]}" \
            --platform {{ platform }} \
            --namespace-file ./{{ workspace_dir }}/just.namespace \
            --bin-name "contrast-$(nix eval --raw --impure --expr builtins.currentSystem)" \
            --use-loadbalancer=true

# Generate policies, apply Kubernetes manifests.
deploy target=default_deploy_target cli=default_cli platform=default_platform: (populate target platform) (runtime target) (write-namespace target) (apply "runtime" platform) (generate cli platform) (apply target platform)

# Populate the workspace with a runtime class deployment
runtime target=default_deploy_target set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    platforms=$(just collect-platforms)
    IFS=',' read -ra PLATFORMS <<< "$platforms"
    for platform in "${PLATFORMS[@]}"; do
        just node-installer "$platform"
    done

    mkdir -p "./{{ workspace_dir }}/runtime"
    nix shell .#{{ set }}.contrast.resourcegen --command resourcegen \
        --image-replacements ./{{ workspace_dir }}/just.containerlookup \
        --namespace {{ target }}${namespace_suffix-} \
        --platform "$platforms" \
        runtime > "./{{ workspace_dir }}/runtime/runtime.yml"

# Populate the workspace with a Kubernetes deployment
populate target=default_deploy_target platform=default_platform set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p ./{{ workspace_dir }}
    mkdir -p ./{{ workspace_dir }}/deployment
    target="{{ target }}"
    if [[ "${target}" == "custom" ]]; then
        target=""
        cp -r ./.custom/* ./{{ workspace_dir }}/deployment/
        ns="{{ target }}${namespace_suffix-}"
        for file in ./{{ workspace_dir }}/deployment/*.yml; do
            env ns="$ns" yq -i '.metadata.namespace = strenv(ns)' "$file"
        done
    fi
    if [[ -f ./{{ workspace_dir }}/deployment/deployment.yml ]]; then
        echo "---" >> ./{{ workspace_dir }}/deployment/deployment.yml
    fi
    dmesgFlag=""
    # For debug, we already add the debugshell container which exposes the full journal.
    if [[ "${debug:-}" != "true" ]]; then
        dmesgFlag="--add-dmesg"
    fi
    gpuFlags=()
    if [[ "{{ platform }}" == *-GPU ]]; then
        gpuClass=$(kubectl get nodes -o json | jq -er '
            [
                .items[].status.allocatable
                | to_entries[]
                | select(.value != "0")
                | .key
                | select(
                    . == "nvidia.com/GB100_B200"
                    or . == "nvidia.com/GB110_B300_SXM6_AC"
                    or . == "nvidia.com/GH100_H100_PCIE"
                )
            ]
            | unique
            | first // error("no supported GPU resource is allocatable")
        ')
        gpuFlags=("--gpu-class" "$gpuClass")
    fi
    storageClassFlags=()
    storageClass=$(just _storage-class)
    if [[ -n "$storageClass" ]]; then
        storageClassFlags=("--storage-class" "$storageClass")
    fi
    nix shell .#{{ set }}.contrast.resourcegen --command resourcegen \
        --image-replacements ./{{ workspace_dir }}/just.containerlookup \
        --namespace {{ target }}${namespace_suffix-} \
        --add-port-forwarders \
        --add-logging \
        ${dmesgFlag} \
        "${gpuFlags[@]}" \
        "${storageClassFlags[@]}" \
        --platform {{ platform }} \
        ${target} coordinator >> ./{{ workspace_dir }}/deployment/deployment.yml

# Write the namespace so it can be read by other scripts
write-namespace target=default_deploy_target:
    echo "{{ target }}${namespace_suffix-}" >> ./{{ workspace_dir }}/just.namespace

# Generate policies, update manifest.
generate cli=default_cli platform=default_platform set=default_set collateral_proxy=default_collateral_proxy:
    #!/usr/bin/env bash
    set -euo pipefail
    debugFlag=""
    if [[ "${debug:-}" == "true" ]]; then
        debugFlag="--insecure-enable-debug-shell-access"
    fi
    imageStoreFlag=""
    if [[ "${imageStore:-}" == "true" ]]; then
        imageStoreFlag="--inject-image-store"
    fi
    patch=$(mktemp)
    kubectl -n default get cm bm-tcb-specs -o jsonpath="{.data['specs']}" > "$patch"
    nix run -L .#{{ set }}.{{ cli }} -- generate \
        --workspace-dir ./{{ workspace_dir }} \
        --image-replacements ./{{ workspace_dir }}/just.containerlookup \
        --reference-values {{ platform }} \
        --reference-value-patches "$patch" \
        --purge-empty-reference-values \
        --collateral-proxy "{{ collateral_proxy }}" \
        ${debugFlag} \
        ${imageStoreFlag} \
        ./{{ workspace_dir }}/deployment/
    if [[ "${imageStore:-}" == "true" ]]; then
        sc=$(just _storage-class)
        if [[ -z "${sc}" ]]; then
            echo "imageStore=true, but no StorageClass carries ci.contrast.edgeless.systems/is-default-class=true." >&2
            echo "The image-store PVCs would stay Pending. Label one, or unset imageStore." >&2
            exit 1
        fi
        for file in ./{{ workspace_dir }}/deployment/*.yml; do
            env sc="${sc}" yq -i '(.. | select(tag == "!!map" and .name == "image-store" and has("ephemeral")).ephemeral.volumeClaimTemplate.spec.storageClassName) = strenv(sc)' "$file"
        done
    fi

# Apply Kubernetes manifests from /deployment
apply target=default_deploy_target platform=default_platform:
    #!/usr/bin/env bash
    set -euo pipefail
    ns=$(tail -1 ./{{ workspace_dir }}/just.namespace)
    kubectl create namespace $ns --dry-run=client -o yaml | kubectl apply -f -
    case {{ target }} in
        "runtime")
            config_json=$(kubectl get cm -n default contrast-e2e-nodeinstaller-config --ignore-not-found -o 'json')
            if [[ -n "${config_json}" ]]; then
              echo "${config_json}" \
                | jq --arg ns "$ns" '.metadata = {name: "contrast-node-installer-target-config", namespace: $ns}' \
                | kubectl apply -f -
            fi
            registryConfig=$(kubectl get secret -n default contrast-e2e-registry-auth --ignore-not-found -o 'jsonpath={.data.contrast-imagepuller\.toml}')
            if [[ -n "${registryConfig}" ]]; then
              echo "$registryConfig" \
              | base64 -d \
              | kubectl create secret generic -n "$ns" contrast-node-installer-imagepuller-config --from-file=contrast-imagepuller.toml=/dev/stdin
            elif [[ -n "${contrast_ghcr_read:-}" ]]; then
                cat > "./{{ workspace_dir }}/contrast-imagepuller.toml" <<EOF
    [registries]
    [registries."ghcr.io."]
    auth = "$(printf "user-not-required-here:%s" "$contrast_ghcr_read" | base64 -w0)"
    EOF
                kubectl create secret generic contrast-node-installer-imagepuller-config \
                    --from-file "contrast-imagepuller.toml"="./{{ workspace_dir }}/contrast-imagepuller.toml" \
                    --namespace $(tail -1 ./{{ workspace_dir }}/just.namespace)
            else
              echo "No image pull secret found in cluster or environment, proceeding unauthenticated." >&2
            fi
            kubectl apply -f ./{{ workspace_dir }}/runtime/runtime.yml
        ;;
        *)
            if [[ {{ target }} == "gpu" || {{ target }} == "custom" && {{ platform }} == *-GPU ]] ; then
                just request-fifo-ticket 90m
                trap 'just release-fifo-ticket' ERR
                kubectl label ns $(tail -1 ./{{ workspace_dir }}/just.namespace) contrast.edgeless.systems/sync-ticket=$(cat ./{{ workspace_dir }}/just.sync-ticket) --overwrite
            fi
            kubectl apply -f ./{{ workspace_dir }}/deployment
        ;;
    esac

# Delete Kubernetes manifests.
undeploy:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ ! -d ./{{ workspace_dir }} ]]; then
        echo "No workspace directory found, nothing to undeploy."
        exit 0
    fi
    if [[ ! -f ./{{ workspace_dir }}/just.namespace ]]; then
        echo "No namespace file found, nothing to undeploy."
        exit 0
    fi
    ns=$(cat ./{{ workspace_dir }}/just.namespace)
    kubectl delete namespace $ns --ignore-not-found --timeout 10m
    rm -f ./{{ workspace_dir }}/just.namespace
    just release-fifo-ticket

# Set the manifest at the coordinator.
set-manifest cli=default_cli set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    ns=$(tail -1 ./{{ workspace_dir }}/just.namespace)
    nix run -L .#{{ set }}.scripts.kubectl-wait-coordinator -- $ns
    nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns port-forwarder-coordinator
    kubectl -n $ns port-forward pod/port-forwarder-coordinator 1313 &
    PID=$!
    trap 'kill $PID 2>/dev/null; wait $PID 2>/dev/null || true' EXIT
    nix run -L .#{{ set }}.scripts.wait-for-port-listen -- 1313
    nix run -L .#{{ set }}.{{ cli }} -- set \
        --workspace-dir ./{{ workspace_dir }} \
        -c localhost:1313 \
        ./{{ workspace_dir }}/deployment/

# Verify the Coordinator.
verify cli=default_cli set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    rm -rf ./{{ workspace_dir }}/verify
    ns=$(tail -1 ./{{ workspace_dir }}/just.namespace)
    nix run -L .#{{ set }}.scripts.kubectl-wait-coordinator -- $ns
    kubectl -n $ns port-forward pod/port-forwarder-coordinator 1314:1313 &
    PID=$!
    trap 'kill $PID 2>/dev/null; wait $PID 2>/dev/null || true' EXIT
    nix run -L .#{{ set }}.scripts.wait-for-port-listen -- 1314
    nix run -L .#{{ set }}.{{ cli }} -- verify \
        --workspace-dir ./{{ workspace_dir }} \
        -c localhost:1314

# Recover the Coordinator.
recover cli=default_cli set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    ns=$(tail -1 ./{{ workspace_dir }}/just.namespace)
    nix run -L .#{{ set }}.scripts.kubectl-wait-coordinator -- $ns
    nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns port-forwarder-coordinator
    kubectl -n $ns port-forward pod/port-forwarder-coordinator 1313 &
    PID=$!
    trap 'kill $PID 2>/dev/null; wait $PID 2>/dev/null || true' EXIT
    nix run -L .#{{ set }}.scripts.wait-for-port-listen -- 1313
    nix run -L .#{{ set }}.{{ cli }} -- recover \
        --workspace-dir ./{{ workspace_dir }} \
        -c localhost:1313

# Wait for workloads to become ready.
wait-for-workload target=default_deploy_target set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    ns=$(tail -1 ./{{ workspace_dir }}/just.namespace)
    case {{ target }} in
        "openssl")
            nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns openssl-backend
            nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns openssl-frontend
        ;;
        "emojivoto" | "emojivoto-sm-ingress")
            nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns emoji
            nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns vote-bot
            nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns voting
            nix run -L .#{{ set }}.scripts.kubectl-wait-ready -- $ns web
        ;;
        "volume-stateful-set")
            nix run .#{{ set }}.scripts.kubectl-wait-ready -- $ns volume-tester
        ;;
        "mysql")
            nix run .#{{ set }}.scripts.kubectl-wait-ready -- $ns mysql-backend
            nix run .#{{ set }}.scripts.kubectl-wait-ready -- $ns mysql-client
        ;;
        "vault")
            nix run .#{{ set }}.scripts.kubectl-wait-ready -- $ns vault
        ;;
        "gpu")
            nix run .#{{ set }}.scripts.kubectl-wait-ready -- $ns gpu-tester
        ;;
        "custom")
            :
        ;;
        *)
            echo "Please register workloads of new targets in wait-for-workload"
            exit 1
        ;;
    esac

# Provision the collateral-proxy singleton in "default" from the published release manifest.
collateral-proxy-bootstrap:
    #!/usr/bin/env bash
    set -euo pipefail
    manifest=$(curl -fsSL https://github.com/edgelesssys/collateral-proxy/releases/latest/download/collateral-proxy.yml)
    # These clusters have no Kubernetes default StorageClass, so inject the labeled one into the StatefulSet's volumeClaimTemplates.
    storageClass=$(just _storage-class)
    if [[ -n "$storageClass" ]]; then
        manifest=$(env sc="$storageClass" yq '(select(.kind == "StatefulSet").spec.volumeClaimTemplates[].spec.storageClassName) = strenv(sc)' <<<"$manifest")
    fi
    kubectl -n default apply --server-side --force-conflicts -f - <<<"$manifest"
    kubectl -n default rollout status statefulset/collateral-proxy --timeout=120s

# Wipe the existing collateral-proxy and bootstrap a fresh one.
collateral-proxy-redeploy:
    #!/usr/bin/env bash
    set -euo pipefail
    kubectl -n default delete --ignore-not-found --wait=true \
        statefulset/collateral-proxy svc/collateral-proxy pvc/state-collateral-proxy-0
    just collateral-proxy-bootstrap

# Print the collateral-proxy /metrics endpoint.
collateral-proxy-stats:
    kubectl get --raw "/api/v1/namespaces/default/services/collateral-proxy:80/proxy/metrics"

request-fifo-ticket duration="":
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ -f ./{{ workspace_dir }}/just.sync-ticket ]]; then
        echo "Sync ticket already exists, not requesting a new one."
        exit 1
    fi
    flags=()
    if [[ -n "{{ duration }}" ]]; then
        flags=(--duration {{ duration }})
    fi
    ticket=$(nix run .#base.scripts.get-sync-ticket -- "${flags[@]}")
    mkdir -p ./{{ workspace_dir }}
    echo $ticket > ./{{ workspace_dir }}/just.sync-ticket

release-fifo-ticket:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ ! -f ./{{ workspace_dir }}/just.sync-ticket ]]; then
        echo "No sync ticket found, nothing to release."
        exit 0
    fi
    ticket=$(cat ./{{ workspace_dir }}/just.sync-ticket)
    nix run .#base.scripts.release-sync-ticket ${ticket}
    rm ./{{ workspace_dir }}/just.sync-ticket

# Load the kubeconfig for the given platform.
get-credentials platform=default_platform:
    #!/usr/bin/env bash
    set -euo pipefail
    case {{ platform }} in
        "Metal-QEMU-TDX"|"olimar")
            nix run -L .#base.scripts.get-credentials "projects/796962942582/secrets/olimar-kubeconfig/versions/latest" Metal-QEMU-TDX k3s
        ;;
        "Metal-QEMU-TDX-GPU"|"b13-gs01")
            nix run -L .#base.scripts.get-credentials "projects/796962942582/secrets/b13-gs01-kubeconfig/versions/latest" Metal-QEMU-TDX-GPU none
        ;;
        "Metal-QEMU-SNP"|"palutena")
            nix run -L .#base.scripts.get-credentials "projects/796962942582/secrets/palutena-kubeconfig/versions/latest" Metal-QEMU-SNP none
        ;;
        "Metal-QEMU-SNP-GPU"|"discovery")
            nix run -L .#base.scripts.get-credentials "projects/796962942582/secrets/discovery-kubeconf/versions/latest" Metal-QEMU-SNP-GPU k3s
        ;;
        "em-turin")
            nix run -L .#base.scripts.get-credentials "projects/796962942582/secrets/em-turin-kubeconfig/versions/latest" Metal-QEMU-SNP none
        ;;
        "dev"|"hetzner-ax162-snp")
            nix run -L .#base.scripts.get-credentials "projects/796962942582/secrets/hetzner-ax162-snp-kubeconfig/versions/latest" Metal-QEMU-SNP k3s
        ;;
        *)
            echo "Unsupported platform: {{ platform }}"
            exit 1
        ;;
    esac

# Load the kubeconfig from the dev cluster.
get-credentials-dev:
    just get-credentials dev

# Get the Github token with read access to Contrast's ghcr.io packages.
get-ghcr-read-token:
    #!/usr/bin/env bash
    set -euo pipefail
    token=$(nix run -L .#base.scripts.get-ghcr-read-token "projects/796962942582/secrets/ghcr-read-token/versions/latest")
    sed --follow-symlinks -i "s/^contrast_ghcr_read=.*/contrast_ghcr_read=\"${token}\"/" justfile.env

# Run code generators. Targets: all (default), go, kata, docs, testdata.
codegen target="all":
    nix run -L .#base.scripts.{{ if target == "all" { "generate" } else { "generate-" + target } }}

# Fix vulnerabilities reported by govulncheck. Pass --dry-run to only report them.
govulnfix *ARGS:
    nix run -L .#base.scripts.govulncheck-fix -- {{ ARGS }}

# Scan the SBOMs like the nightly vulnerability scan, and add entries for all findings to vuln-ignores.toml.
vulnscan-fill:
    #!/usr/bin/env bash
    set -euo pipefail
    findings=$(mktemp -d)
    trap 'rm -rf "$findings"' EXIT
    scan=$(nix build --no-link --print-out-paths .#base.scripts.vuln-scan)/bin/vuln-scan
    for sbom in cli runtimeConfidential runtimeNonConfidential; do
      echo "Scanning ${sbom} SBOM" >&2
      path=$(nix build --no-link --print-out-paths ".#base.sbom.${sbom}")
      vendored=$(nix build --no-link --print-out-paths ".#base.sbom.${sbom}.vendored")
      rc=0
      VENDORED_SBOMS="${vendored}" FINDINGS_OUT="${findings}/${sbom}.json" "${scan}" "${path}" || rc=$?
      [[ $rc -le 2 ]] || exit "$rc"
    done
    nix run -L .#base.scripts.vuln-ignore-fill -- vuln-ignores.toml "${findings}"/*.json

# Format code.
fmt:
    nix fmt

# Lint code.
lint:
    nix run -L .#base.scripts.golangci-lint -- run

# Run Go unit tests.
unit:
    CGO_ENABLED=1 go test -tags=contrast_unstable_api -v -race ./...
    # apitypes and sdk are separate modules, so they are not covered by the pattern above.
    CGO_ENABLED=1 go test -C apitypes -tags=contrast_unstable_api -v -race ./...
    CGO_ENABLED=1 go test -C sdk -tags=contrast_unstable_api -v -race ./...

# Run the policy test suite.
policy:
    nix shell .#base.policy-test --command policy-test.test -test.v

policy-rpc target="policy-rpc": soft-clean (runtime target) (write-namespace target) (apply "runtime" target) debugshell
    #!/usr/bin/env bash
    set -euo pipefail
    rc=$(yq 'select(.kind == "RuntimeClass") | .metadata.name' ./{{ workspace_dir }}/runtime/runtime.yml)
    ns=$(tail -1 ./{{ workspace_dir }}/just.namespace)
    rules=$(nix build .#base.kata.genpolicy.rules-allow-all --no-link --print-out-paths)
    settings=$(nix build .#base.kata.genpolicy.settings --no-link --print-out-paths)
    nix run -L .#base.scripts.get-agent-rpcs -- \
        --image-replacements ./{{ workspace_dir }}/just.containerlookup \
        --runtime-class "$rc" \
        --namespace "$ns" \
        --rules "$rules/genpolicy-rules.rego" \
        --settings "$settings/genpolicy-settings.json" \
        --testdata ./policy-test/testdata

# Check links.
check-links config="external":
    nix run .#base.nixpkgs.lychee -- --config tools/lychee/config-{{ config }}.toml .

# Serve "next" docs at http://localhost:3000/contrast/next/. full serves the production build with search but without live reload.
docs mode="live":
    #!/usr/bin/env bash
    set -euo pipefail
    case "{{ mode }}" in
        live) serve="yarn start" ;;
        full) serve="yarn build && yarn serve" ;;
        *) echo "mode must be live or full" >&2; exit 1 ;;
    esac
    nix develop .#docs --command bash -c "cd docs && yarn install && $serve"

demodir version="latest": undeploy
    #!/usr/bin/env bash
    set -euo pipefail
    v="$(echo {{ version }} | sed 's/\./-/g')"
    nix develop -u DIRENV_DIR -u DIRENV_FILE -u DIRENV_DIFF -u DIRENV_WATCHES .#base.demo-$v

push-release-images set=default_set:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ $container_registry != "ghcr.io/edgelesssys" ]]; then
        echo "WARNING: not using container registry ghcr.io/edgelesssys." >&2
    fi
    rm -f ./{{ workspace_dir }}/just.containerlookup
    images=(
      coordinator
      initializer
      service-mesh-proxy
      debugshell
      node-installer-kata
      node-installer-kata-gpu
    )
    for image in "${images[@]}"; do
      just push "$image" {{ set }}
    done
    # Insert the release version into the image references.
    version="v$(cat version.txt)"
    sed -i "s/@/:$version@/" ./{{ workspace_dir }}/just.containerlookup

# Push release images, build release artifacts for the host platform and x86_64-linux and upload them to the contrast-public S3 bucket.
# version is the release version without v prefix written to version.txt, e.g. 1.2.3.
release-artifacts version s3-bucket-path="":
    #!/usr/bin/env bash
    set -euo pipefail
    version="{{ version }}"
    if [[ ! $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-.*)?$ ]]; then
        echo "error: version '$version' is not of the form X.Y.Z[-suffix]" >&2
        exit 1
    fi
    if ! git diff --quiet version.txt cli/cmd/assets/image-replacements.txt go.mod **/go.mod; then
        echo "error: unstaged changes in release files" >&2
        exit 1
    fi
    # Default to the original version, so dev builds keep the -pre suffix.
    if [[ -z ${CONTRAST_IMAGE_TAG:-} ]]; then
        export CONTRAST_IMAGE_TAG="v$(cat version.txt)"
    fi
    trap 'git restore version.txt cli/cmd/assets/image-replacements.txt go.mod **/go.mod' EXIT
    nix run .#base.scripts.bump-version -- {{ version }}
    rm -f ./{{ workspace_dir }}/just.containerlookup
    just push-release-images base
    cp ./{{ workspace_dir }}/just.containerlookup cli/cmd/assets/image-replacements.txt
    rm -rf ./{{ workspace_dir }}/artifacts
    nix run .#base.scripts.build-release-artifacts -- \
        --image-replacements ./{{ workspace_dir }}/just.containerlookup \
        --out ./{{ workspace_dir }}/artifacts
    # Always build the Linux CLI, also on macOS.
    systems=("$(nix eval --raw --impure --expr builtins.currentSystem)")
    if [[ ${systems[0]} != x86_64-linux ]]; then
        systems+=(x86_64-linux)
    fi
    for system in "${systems[@]}"; do
        nix run .#base.scripts.build-release-cli -- \
            --system "$system" \
            --out ./{{ workspace_dir }}/artifacts
    done
    s3_path="{{ s3-bucket-path }}"
    s3_path="${s3_path:-just-artifacts/$(date +%Y-%m-%d_%H-%M-%S)}"
    aws s3 cp --recursive ./{{ workspace_dir }}/artifacts "s3://contrast-public/$s3_path"
    echo "Artifacts available at https://contrast-public.s3.eu-central-1.amazonaws.com/${s3_path}/"

# Remove deployment specific files.
soft-clean: undeploy
    rm -rf ./{{ workspace_dir }}

# Cleanup all auxiliary files, caches etc.
clean: soft-clean
    rm -rf ./{{ workspace_dir }}.cache
    rm -rf ./layers_cache
    rm -f ./layers-cache.json

# Template for the justfile.env file.

rctemplate := '''
# Container registry to push images to, i.e ghcr.io/<your username>
container_registry=""
# Platform to deploy on
default_platform="Metal-QEMU-SNP"
# Enable insecure debug features like debug shell access.
debug="false"
# Pull images onto a disk instead of into guest memory.
imageStore="false"
# Set of packages to use.
set="base"
# Namespace suffix, can be empty. Will be used when patching namespaces.
namespace_suffix=""
# Cache directory for the CLI.
CONTRAST_CACHE_DIR="./workspace.cache"
# Log level for the CLI.
CONTRAST_LOG_LEVEL=""
# A Github token with read access to the Contrast ghcr.io packages.
# Should be set by running just get-ghcr-read-token.
contrast_ghcr_read=""
# A GitHub token with `Contents: Read and write` on edgelesssys/contrast.
# Create a fine-grained PAT scoped to the repo.
#
# Used by:
#   - e2e-release: write permission is needed to see DRAFT releases
#   - just fmt / treefmt: zizmor calls the GitHub API; errors out
#     without a token.
GH_TOKEN=""
'''

# Developer onboarding.
onboard:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ -e ./justfile.env || -L ./justfile.env ]]; then
        echo "justfile.env already exists"
        exit 1
    fi
    mainTree=$(dirname "$(cd "$(git rev-parse --git-common-dir)" && pwd)")
    if [[ "${mainTree}" != "${PWD}" && -f "${mainTree}/justfile.env" ]]; then
        ln -s "${mainTree}/justfile.env" ./justfile.env
        echo "Linked ./justfile.env -> ${mainTree}/justfile.env"
        exit 0
    fi
    echo '{{ rctemplate }}' > ./justfile.env
    just get-ghcr-read-token
    echo "Created ./justfile.env. Please fill it out."

# Just configuration.

set dotenv-filename := "justfile.env"
set dotenv-load
set shell := ["bash", "-uc"]
