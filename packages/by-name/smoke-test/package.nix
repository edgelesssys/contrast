# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  lib,
  writeShellApplication,
  runCommand,
  nixos,
  jq,
  snphost,
  tdxhost,
  coreutils,
  gnugrep,

  contrast,
  OVMF-SNP,
  OVMF-TDX,
  qemu-cc,
}:

let
  # Avoid shipping all of the unrelated OVMF build outputs (~hundreds of MB).
  ovmfSNP = runCommand "OVMF-SNP" { } ''
    cp ${OVMF-SNP}/FV/OVMF.fd $out
  '';
  ovmfTDX = runCommand "OVMF-TDX" { } ''
    cp ${OVMF-TDX}/FV/OVMF.fd $out
  '';

  # VM image that will be started with QEMU.
  # Provides kernel, kernel commandline and initrd.
  image = nixos [
    (_: {
      boot.loader.grub.enable = false;
      # Provide /dev/sev-guest or /dev/tdx_guest and the configfs-tsm report interface.
      boot.initrd.kernelModules = [
        "sev-guest"
        "tdx-guest"
      ];
      boot.initrd.systemd = {
        enable = true;

        # There is no root filesystem to switch to, so stay in the initrd and let it reach
        # initrd.target, which pulls in the report service.
        suppressedUnits = [
          "initrd-switch-root.service"
          "initrd-switch-root.target"
          "initrd-find-nixos-closure.service"
        ];

        storePaths = [
          contrast.initializer
        ];

        services = {
          report = {
            description = "generate TEE evidence and print report";
            wantedBy = [ "initrd.target" ];
            before = [ "initrd.target" ];

            # Power off the VM once the report command exits, regardless of its exit code. On
            # success, postStart makes QEMU exit before the poweroff happens.
            unitConfig = {
              SuccessAction = "poweroff-immediate";
              FailureAction = "poweroff-immediate";
            };

            serviceConfig = {
              Type = "oneshot";
              Environment = "CONTRAST_LOG_LEVEL=debug CONTRAST_LOG_SUBSYSTEMS=*";
              ExecStart = "${lib.getExe contrast.initializer} report";
              # The qemu invocation in ./smoke-test.sh forwards ttyS0 to the host's stdout.
              # Without console=ttyS0, kernel and journal output go to /dev/console (tty0) instead,
              # so redirecting the initializer's output to ttyS0 gets us only the report and its logs.
              # TTYPath is needed because "tty" defaults to /dev/console.
              StandardOutput = "tty";
              StandardError = "tty";
              TTYPath = "/dev/ttyS0";
            };

            # Runs only if ExecStart succeeded. Signals success to the host via QEMU's
            # isa-debug-exit device: writing a byte v to its I/O port makes QEMU exit with
            # (v << 1) | 1, here (0x10 << 1) | 1 = 33. Any other exit (plain poweroff, panic with
            # -no-reboot, ...) is treated as failure by the host.
            # See also https://github.com/qemu/qemu/blob/master/hw/misc/debugexit.c
            postStart = ''
              printf '\x10' | dd of=/dev/port bs=1 seek=$((0xf4)) count=1 status=none
            '';
          };
        };
      };

      system.stateVersion = "26.05";
    })
  ];
in

writeShellApplication {
  name = "smoke-test";
  runtimeInputs = [
    coreutils
    gnugrep
    jq
    qemu-cc
    snphost
    tdxhost
  ];
  runtimeEnv = {
    OVMF_SNP = ovmfSNP;
    OVMF_TDX = ovmfTDX;
    KERNEL = "${image.config.system.build.kernel}/bzImage";
    INITRD = "${image.config.system.build.initialRamdisk}/initrd";
    CMDLINE = lib.concatStringsSep " " image.config.boot.kernelParams;
  };
  text = builtins.readFile ./smoke-test.sh;
}
