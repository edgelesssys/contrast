// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// MSRs used by the checks, see the Intel TDX Enabling Guide and the Intel SDM.
const (
	msrKeyIDPartitioning = 0x87   // IA32_MKTME_KEYID_PARTITIONING
	msrBIOSSignID        = 0x8b   // IA32_BIOS_SIGN_ID (microcode revision)
	msrSGXMCHECKStatus   = 0xa0   // SGX and MCHECK status
	msrPlatformInfo      = 0xce   // MSR_PLATFORM_INFO
	msrSGXDebugMode      = 0x503  // SGX "unlocked for debug" state
	msrTMECapability     = 0x981  // IA32_TME_CAPABILITY
	msrTMEActivate       = 0x982  // IA32_TME_ACTIVATE
	msrSEAMRRPhysMask    = 0x1401 // IA32_SEAMRR_PHYS_MASK
)

// Sections of the Intel TDX Enabling Guide that describe the checked configuration.
const (
	guideURL             = "https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide"
	refHardwareSelect    = guideURL + "/03/hardware_selection/"
	refKernelCmdline     = guideURL + "/05/host_os_setup/#configure-kernel-command-line-parameters"
	refTDXEnablement     = guideURL + "/05/host_os_setup/#check-intel-tdx-enablement"
	refQGSConfig         = guideURL + "/05/host_os_setup/#qgs-daemon-configuration"
	refRegistrationDebug = guideURL + "/02/infrastructure_setup/#troubleshooting"
)

func checks(qgsPort uint32) []check {
	// The order follows the Intel TDX Enabling Guide: first the MSR checks from "Check Intel TDX
	// enablement" (which verify the BIOS configuration), then the checks from the platform
	// registration troubleshooting, which only matter for attestation.
	msrChecks := []check{
		// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/05/host_os_setup/#check-intel-tdx-enablement
		// Bit 1 of IA32_TME_ACTIVATE is set if TME is enabled.
		msrBitCheck("Memory encryption (TME) enabled", msrTMEActivate, 1, 1, 1,
			"enable 'Memory Encryption (TME)' in the BIOS", refTDXEnablement),
		// MSR 0xa0 is 0 if SGX and MCHECK succeeded.
		msrBitCheck("SGX and MCHECK status", msrSGXMCHECKStatus, 63, 0, 0,
			"", refTDXEnablement),
		// Bit 11 of IA32_SEAMRR_PHYS_MASK is set if the SEAM range registers (and thus TDX) are enabled.
		msrBitCheck("TDX enabled (SEAM range registers)", msrSEAMRRPhysMask, 11, 11, 1,
			"enable 'Trust Domain Extension (TDX)' and 'TDX SEAM Loader' in the BIOS", refTDXEnablement),
		{name: "TME-MT/TDX key split", run: checkKeySplit, ref: refTDXEnablement},

		// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/02/infrastructure_setup/#troubleshooting
		// Bit 27 of MSR_PLATFORM_INFO is set on pre-production CPUs.
		msrBitCheck("Production CPU", msrPlatformInfo, 27, 27, 0,
			"pre-production CPU, register the platform with Intel's sandbox (SBX) environment", refRegistrationDebug),
		// MSR 0x503 is non-zero if SGX is unlocked for debug.
		msrBitCheck("SGX not unlocked for debug", msrSGXDebugMode, 63, 0, 0,
			"SGX is unlocked for debug; check for non-production microcode, Delayed Authentication Mode or 'SGX Debug Mode' in the BIOS", refRegistrationDebug),
		{name: "Production-signed microcode", run: checkMicrocode, ref: refRegistrationDebug},
	}

	cs := []check{
		{
			name: "Intel CPU",
			run:  checkIntelCPU,
			ref:  refHardwareSelect,
			children: []check{
				{name: "MSR access", run: checkMSRAccess, ref: refTDXEnablement, children: msrChecks},
			},
		},
		{
			name: "KVM available",
			run:  checkFileExists("/dev/kvm", "load the kvm_intel kernel module"),
			ref:  refKernelCmdline,
			children: []check{
				{name: "TDX enabled in KVM", run: checkKVMIntelTDX, ref: refKernelCmdline},
			},
		},
		{name: "TDX module initialized", run: checkTDXModule, ref: refTDXEnablement},
	}
	if qgsPort == 0 {
		cs = append(cs, check{name: "Quote Generation Service on " + qgsSocket, run: checkQGSUnix, ref: refQGSConfig})
	} else {
		cs = append(cs, check{
			name: fmt.Sprintf("Quote Generation Service on vsock port %d", qgsPort),
			run:  func() (status, string) { return checkQGSVsock(qgsPort) },
			ref:  refQGSConfig,
		})
	}
	return cs
}

// checkIntelCPU checks that the host has an Intel CPU.
// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/03/hardware_selection/
func checkIntelCPU() (status, string) {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return statusFail, err.Error()
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), ":")
		if ok && strings.TrimSpace(key) == "vendor_id" {
			vendor := strings.TrimSpace(value)
			if vendor != "GenuineIntel" {
				return statusFail, fmt.Sprintf("CPU vendor is %s", vendor)
			}
			return statusPass, ""
		}
	}
	if err := scanner.Err(); err != nil {
		return statusFail, err.Error()
	}
	return statusFail, "vendor_id not found in /proc/cpuinfo"
}

// checkMSRAccess checks that MSRs can be read, which requires root and the msr kernel module.
func checkMSRAccess() (status, string) {
	if _, err := readMSR(msrPlatformInfo); err != nil {
		return statusFail, fmt.Sprintf("%v: run as root and load the msr kernel module (modprobe msr)", err)
	}
	return statusPass, ""
}

// msrBitCheck checks that bits hi:lo of an MSR have the expected value. The optional hint
// tells the user how to fix a mismatch.
func msrBitCheck(name string, msr uint32, hi, lo uint, want uint64, hint, ref string) check {
	return check{
		name: name,
		ref:  ref,
		run: func() (status, string) {
			v, err := readMSR(msr)
			if err != nil {
				return statusFail, err.Error()
			}
			if got := bits(v, hi, lo); got != want {
				msg := fmt.Sprintf("MSR %#x[%d:%d] is %#x, expected %#x", msr, hi, lo, got, want)
				if hint != "" {
					msg += ": " + hint
				}
				return statusFail, msg
			}
			return statusPass, ""
		},
	}
}

// checkKeySplit checks that TDX private KeyIDs were assigned in the BIOS' TME-MT/TDX key split.
func checkKeySplit() (status, string) {
	v, err := readMSR(msrKeyIDPartitioning)
	if err != nil {
		return statusFail, err.Error()
	}
	tmeKeys, tdxKeys := bits(v, 31, 0), bits(v, 63, 32)
	msg := fmt.Sprintf("%d TME-MT keys, %d TDX keys", tmeKeys, tdxKeys)
	if capability, err := readMSR(msrTMECapability); err == nil {
		msg += fmt.Sprintf(" (max %d)", bits(capability, 50, 36))
	}
	if tdxKeys == 0 {
		return statusFail, msg + ": set 'TME-MT/TDX key split' to a non-zero value in the BIOS"
	}
	return statusPass, msg
}

// checkMicrocode checks that the microcode is production-signed, i.e., the most significant
// bit of the microcode revision in IA32_BIOS_SIGN_ID is not set.
func checkMicrocode() (status, string) {
	v, err := readMSR(msrBIOSSignID)
	if err != nil {
		return statusFail, err.Error()
	}
	rev := bits(v, 63, 32)
	if bits(v, 63, 63) != 0 {
		return statusFail, fmt.Sprintf("microcode revision %#x is not production-signed, ask your OEM/BIOS vendor for a BIOS with production microcode", rev)
	}
	return statusPass, fmt.Sprintf("revision %#x", rev)
}

// checkFileExists checks that path exists.
func checkFileExists(path, hint string) func() (status, string) {
	return func() (status, string) {
		if _, err := os.Stat(path); err != nil {
			return statusFail, fmt.Sprintf("%v: %s", err, hint)
		}
		return statusPass, ""
	}
}

// checkKVMIntelTDX checks that KVM has TDX enabled, i.e., kvm_intel.tdx=1 is set and the TDX
// module was initialized successfully.
// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/05/host_os_setup/#configure-kernel-command-line-parameters
func checkKVMIntelTDX() (status, string) {
	const path = "/sys/module/kvm_intel/parameters/tdx"
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return statusFail, "kvm_intel has no tdx parameter, the kernel lacks TDX host support"
	} else if err != nil {
		return statusFail, err.Error()
	}
	if v := strings.TrimSpace(string(data)); v != "Y" {
		return statusFail, fmt.Sprintf("%s is %q: add kvm_intel.tdx=1 to the kernel command line and check the kernel log for TDX errors", path, v)
	}
	return statusPass, ""
}

// checkTDXModule checks the kernel log for a successful TDX module initialization, like
// `dmesg | grep -i tdx`. The guide expects "tdx: TDX module initialized", while upstream kernels
// print "virt/tdx: module initialized" (up to v7.0) or "virt/tdx: TDX-Module initialized" (v7.1+).
// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/05/host_os_setup/#check-intel-tdx-enablement
func checkTDXModule() (status, string) {
	size, err := unix.Klogctl(unix.SYSLOG_ACTION_SIZE_BUFFER, nil)
	if err != nil {
		return statusFail, fmt.Sprintf("reading kernel log: %v", err)
	}
	buf := make([]byte, size)
	n, err := unix.Klogctl(unix.SYSLOG_ACTION_READ_ALL, buf)
	if err != nil {
		return statusFail, fmt.Sprintf("reading kernel log: %v", err)
	}
	for line := range strings.Lines(strings.ToLower(string(buf[:n]))) {
		if strings.Contains(line, "tdx") && strings.Contains(line, "module initialized") {
			return statusPass, ""
		}
	}
	return statusSkip, "no TDX module initialization message in the kernel log (it may have been rotated)"
}

// checkQGSVsock checks that the Quote Generation Service listens on the given vsock port.
// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/05/host_os_setup/#qgs-daemon-configuration
func checkQGSVsock(port uint32) (status, string) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		return statusSkip, fmt.Sprintf("creating vsock socket: %v (load the vsock kernel module)", err)
	}
	defer unix.Close(fd)

	// Listening sockets bound to VMADDR_CID_ANY are reachable via the loopback transport.
	err = unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_LOCAL, Port: port})
	switch {
	case err == nil:
		return statusPass, ""
	case errors.Is(err, unix.ECONNRESET):
		return statusFail, "nothing is listening, make sure the QGS is running and configured with port=" + fmt.Sprint(port)
	case errors.Is(err, unix.ENODEV):
		return statusSkip, fmt.Sprintf("cannot connect via vsock loopback: %v (load the vsock_loopback kernel module)", err)
	default:
		return statusFail, err.Error()
	}
}

// qgsSocket is the Unix domain socket the QGS listens on when no vsock port is configured.
const qgsSocket = "/var/run/tdx-qgs/qgs.socket"

// checkQGSUnix checks that the Quote Generation Service listens on its Unix domain socket.
// See https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/05/host_os_setup/#qgs-daemon-configuration
func checkQGSUnix() (status, string) {
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "unix", qgsSocket)
	if err != nil {
		return statusFail, fmt.Sprintf("%v: make sure the QGS is running without a port configured", err)
	}
	conn.Close()
	return statusPass, ""
}

// readMSR reads an MSR on CPU 0, like rdmsr does by default.
func readMSR(msr uint32) (uint64, error) {
	f, err := os.Open("/dev/cpu/0/msr")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var buf [8]byte
	if _, err := f.ReadAt(buf[:], int64(msr)); err != nil {
		return 0, fmt.Errorf("reading MSR %#x: %w", msr, err)
	}
	return binary.LittleEndian.Uint64(buf[:]), nil
}

// bits returns bits hi:lo (inclusive) of v.
func bits(v uint64, hi, lo uint) uint64 {
	width := hi - lo + 1
	if width >= 64 {
		return v >> lo
	}
	return (v >> lo) & (1<<width - 1)
}
