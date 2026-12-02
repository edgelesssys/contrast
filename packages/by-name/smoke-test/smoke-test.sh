#!/usr/bin/env bash
# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

# Boots a CVM that generates an attestation report and checks that it succeeded.

usage() {
  echo "Usage: smoke-test [--qgs-port PORT]" >&2
  echo "  --qgs-port PORT  vsock port of the TDX Quote Generation Service on the host (default: 4050)" >&2
  exit 2
}

qgs_port=4050
while [[ $# -gt 0 ]]; do
  case "$1" in
  --qgs-port) qgs_port="${2:-}" ;;
  *) usage ;;
  esac
  shift 2 || usage
done
[[ -n $qgs_port ]] || usage

snp_args() {
  # QEMU requires cbitpos to match the host's value exactly. snphost exits non-zero if any of
  # its checks fail, including ones irrelevant for running a CVM, so its exit code is ignored.
  # The JSON may also be missing or invalid if snphost fails early, in which case cbitpos stays empty.
  checks=$(snphost ok --output json || true)
  cbitpos=$(jq -r '.tests[] | select(.name == "C-bit location") | .message' <<<"$checks" 2>/dev/null || true)
  if [[ -z $cbitpos ]]; then
    echo "Could not determine the C-bit position. Running 'snphost ok' shows:" >&2
    snphost ok >&2 || true
    exit 1
  fi
  family=$(cat /proc/cpuinfo | grep "family" | cut -d: -f2 | grep -oE "[0-9]+" | head -n1)
  case "$family" in
  25) cpu=host ;;
  26) cpu=EPYC-Turin ;;
  *)
    printf "Unsupported family %02xh\n" "$family" >&2
    exit 1
    ;;
  esac
  qemu_args=(
    -machine "q35,accel=kvm,confidential-guest-support=snp"
    -object "sev-snp-guest,id=snp,cbitpos=$cbitpos,reduced-phys-bits=1,kernel-hashes=on"
    -bios "$OVMF_SNP"
    -cpu "$cpu"
  )
}

snp_diagnostics() {
  echo "Running 'snphost ok' to check if SEV-SNP is initialized correctly:" >&2
  snphost ok >&2 || true
}

tdx_args() {
  # The guest's quote request is forwarded to the Quote Generation Service (QGS) on the host.
  qemu_args=(
    -machine "q35,accel=kvm,confidential-guest-support=tdx"
    -object "{\"qom-type\":\"tdx-guest\",\"id\":\"tdx\",\"quote-generation-socket\":{\"type\":\"vsock\",\"cid\":\"2\",\"port\":\"$qgs_port\"}}"
    -bios "$OVMF_TDX"
    -cpu "host"
  )
}

tdx_diagnostics() {
  tdx=$(cat /sys/module/kvm_intel/parameters/tdx 2>/dev/null || echo "unknown")
  echo "TDX support of kvm_intel: $tdx (expected Y)" >&2
  echo "Make sure the TDX Quote Generation Service (QGS) is running and listening on vsock port $qgs_port (see --qgs-port)." >&2
}

vendor=$(grep -m1 '^vendor_id' /proc/cpuinfo | cut -d: -f2 | tr -d ' ' || true)
case "$vendor" in
AuthenticAMD) platform=snp ;;
GenuineIntel) platform=tdx ;;
*)
  echo "Unsupported CPU vendor: '$vendor'" >&2
  exit 1
  ;;
esac
echo "Running smoke test for $platform" >&2
"${platform}_args"

# The guest signals success via isa-debug-exit, which makes QEMU exit with 33. Every other
# exit code, including 0 from a plain poweroff, means the report was not generated.
code=0
timeout --foreground 180 qemu-system-x86_64 \
  -m 1024M \
  -serial stdio \
  -display none \
  -nodefaults \
  -no-reboot \
  -device isa-debug-exit,iobase=0xf4,iosize=0x04 \
  -kernel "$KERNEL" \
  -initrd "$INITRD" \
  -append "$CMDLINE" \
  "${qemu_args[@]}" </dev/null || code=$? # Add "console=ttyS0" to see kernel and journal output

if [[ $code -ne 33 ]]; then
  case $code in
  124) echo "QEMU timed out" >&2 ;;
  0) echo "VM shut down without reporting success" >&2 ;;
  *) echo "QEMU exited with code $code" >&2 ;;
  esac
  "${platform}_diagnostics"
  exit 1
fi
