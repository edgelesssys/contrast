# Copyright 2024 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  lib,
  stdenvNoCC,
  kata,
  OVMF-SNP,
}:

{
  os-image,
  withDebug ? false,
  vcpus,
  sev-snp-measure ? kata.sev-snp-measure,
}:

let
  ovmf-snp = "${OVMF-SNP}/FV/OVMF.fd";
  kernel = "${os-image}/bzImage";
  initrd = "${os-image}/initrd";

  cmdline = kata.cmdline.make { inherit os-image withDebug; };

in

stdenvNoCC.mkDerivation {
  name = "snp-launch-digest";
  inherit (os-image) version;

  dontUnpack = true;

  buildPhase = ''
    mkdir $out
    cmdline=$(cat "${cmdline}")
    ${lib.getExe sev-snp-measure} \
      --mode snp \
      --ovmf ${ovmf-snp} \
      --vcpus ${toString vcpus} \
      --vcpu-type EPYC-Milan \
      --kernel ${kernel} \
      --initrd ${initrd} \
      --append "$cmdline" \
      --output-format hex > $out/milan.hex
    ${lib.getExe sev-snp-measure} \
      --mode snp \
      --ovmf ${ovmf-snp} \
      --vcpus ${toString vcpus} \
      --vcpu-type EPYC-Genoa \
      --kernel ${kernel} \
      --initrd ${initrd} \
      --append "$cmdline" \
      --output-format hex > $out/genoa.hex
    ${lib.getExe sev-snp-measure} \
      --mode snp \
      --ovmf ${ovmf-snp} \
      --vcpus ${toString vcpus} \
      --vcpu-type EPYC-Turin \
      --kernel ${kernel} \
      --initrd ${initrd} \
      --append "$cmdline" \
      --output-format hex > $out/turin.hex

    # cut newlines
    for file in $out/*.hex; do
      truncate -s -1 "$file"
    done
  '';
}
