// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

// runs-on: Metal-QEMU-SNP,Metal-QEMU-TDX
// test-if: nix:containers.memdump
// test-if: closure:nodeinstaller
// test-if: path:overlays/sets/debug.nix
// test-if: path:tools/kernelconfig

//go:build e2e

package pcihotplug

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/edgelesssys/contrast/e2e/internal/contrasttest"
	"github.com/edgelesssys/contrast/internal/kuberesource"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/stretchr/testify/require"
)

const (
	workloadDeployment = "listener"
	hostDeployment     = "memdump"
)

const hotplugWithQMPScript = `
set -euo pipefail

# Find the additional QMP socket for the pod.
sandbox=$(nsenter --target 1 --mount -- $CTR -n k8s.io c ls -q 'labels."io.kubernetes.pod.namespace"=="'"$NAMESPACE"'",labels."io.kubernetes.pod.name"=="'"$PODNAME"'",labels."io.cri-containerd.kind"=="sandbox"')
test -n "$sandbox"
sock=/host/run/vc/vm/$sandbox/extra-monitor.sock
test -S "$sock"
# Try to hotplug a PCI device. virtio-rng-pci doesn't need a backing host device.
{
  echo '{"execute":"qmp_capabilities"}'
  echo '{"execute":"device_add","arguments":{"driver":"virtio-rng-pci","bus":"pci-bridge-0","id":"hotplug-test"}}'
} | socat -t 3 - UNIX-CONNECT:"$sock"
`

const listPCIScript = `
for d in /sys/bus/pci/devices/*; do
  echo "$(basename "$d") $(cat "$d/vendor") $(cat "$d/device")"
done | sort
`

// TestPCIHotplug ensures that PCI devices plugged into the QEMU VM after VM launch are not accessible.
//
// We spin up two pods, one as a Contrast VM and one for accessing the VM's QMP socket. First, we
// record the PCI devices available to userspace after conrtainers start. Then we exec into the
// host-side container and add a PCI device via QMP. Finally, we query the available devices again
// and assert they didn't change.
func TestPCIHotplug(t *testing.T) {
	platform, err := platforms.FromString(contrasttest.Flags.PlatformStr)
	require.NoError(t, err)
	ct := contrasttest.New(t)

	runtimeHandler, err := manifest.RuntimeHandler(platform)
	require.NoError(t, err)

	resources := kuberesource.MemDump()
	resources = append(resources, kuberesource.CoordinatorBundle()...)
	resources = kuberesource.PatchRuntimeHandlers(resources, runtimeHandler)
	resources = kuberesource.AddPortForwarders(resources)

	ct.Init(t, resources)

	host := kuberesource.PatchImages(kuberesource.MemDumpTester(), ct.ImageReplacements)
	host = kuberesource.PatchNamespaces(host, ct.Namespace)
	hostUnstructured, err := kuberesource.ResourcesToUnstructured(host)
	require.NoError(t, err)
	require.NoError(t, ct.Kubeclient.Apply(t.Context(), hostUnstructured...))

	require.True(t, t.Run("generate", ct.Generate), "contrast generate needs to succeed for subsequent tests")
	require.True(t, t.Run("apply", ct.Apply), "Kubernetes resources need to be applied for subsequent tests")
	require.True(t, t.Run("set", ct.Set), "contrast set needs to succeed for subsequent tests")
	require.True(t, t.Run("contrast verify", ct.Verify), "contrast verify needs to succeed for subsequent tests")

	t.Run("hot-plugged PCI device is not visible in the guest", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), ct.FactorPlatformTimeout(3*time.Minute))
		defer cancel()
		require := require.New(t)

		require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, workloadDeployment))
		require.NoError(ct.Kubeclient.WaitForDeployment(ctx, ct.Namespace, hostDeployment))

		workloadPods, err := ct.Kubeclient.PodsFromDeployment(ctx, ct.Namespace, workloadDeployment)
		require.NoError(err)
		require.Len(workloadPods, 1)
		hostPods, err := ct.Kubeclient.PodsFromDeployment(ctx, ct.Namespace, hostDeployment)
		require.NoError(err)
		require.Len(hostPods, 1)

		guestExec := func(script string) string {
			stdout, stderr, err := ct.Kubeclient.ExecContainer(ctx, ct.Namespace, workloadPods[0].Name, workloadDeployment, []string{"/bin/sh", "-c", script})
			require.NoError(err, "stderr: %q", stderr)
			return stdout
		}

		pciDevicesBefore := guestExec(listPCIScript)
		require.NotEmpty(strings.TrimSpace(pciDevicesBefore), "guest has no PCI devices at all, something is wrong")

		ctrCmd := "k3s ctr"
		_, stderr, err := ct.Kubeclient.Exec(ctx, ct.Namespace, hostPods[0].Name, []string{"/bin/sh", "-c", "nsenter -t 1 -m -- which k3s"})
		if err != nil && len(stderr) == 0 {
			ctrCmd = "ctr"
		} else {
			require.NoError(err, "stderr: %q", stderr)
		}

		cmd := []string{
			"env",
			fmt.Sprintf("CTR=%s", ctrCmd),
			fmt.Sprintf("NAMESPACE=%s", ct.Namespace),
			fmt.Sprintf("PODNAME=%s", workloadPods[0].Name),
			"sh", "-xc", hotplugWithQMPScript,
		}

		stdout, stderr, err := ct.Kubeclient.Exec(ctx, ct.Namespace, hostPods[0].Name, cmd)
		require.NoError(err, "stderr: %q", stderr)
		require.NotContains(stdout, `"error"`, "QEMU returned a QMP error:\n%s", stdout)
		require.Equal(2, strings.Count(stdout, `"return"`), `unexpected QMP response (want two "return"s):\n%s`, stdout)

		// We want to be really certain that the kernel does not make the device available to
		// userspace, thus wait a couple of seconds.
		time.Sleep(10 * time.Second)

		pciDevicesAfter := guestExec(listPCIScript)
		require.Equal(pciDevicesBefore, pciDevicesAfter, "the guest kernel exposed a hot-plugged PCI device")
		// virtio-rng-pci is 1af4:1005 (transitional) or 1af4:1044 (modern).
		require.NotContains(pciDevicesAfter, "0x1af4 0x1044")
		require.NotContains(pciDevicesAfter, "0x1af4 0x1005")
	})
}

func TestMain(m *testing.M) {
	contrasttest.RegisterFlags()
	flag.Parse()

	os.Exit(m.Run())
}
