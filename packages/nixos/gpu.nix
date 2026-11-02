# Copyright 2024 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  config,
  lib,
  pkgs,
  ...
}:

{
  options.contrast.gpu = {
    enable = lib.mkEnableOption "Enable GPU support";
  };

  config = lib.mkIf config.contrast.gpu.enable {
    hardware.nvidia = {
      open = true;
      package = pkgs.contrastPkgs.nvidia-driver;
      nvidiaPersistenced = true;
      # Disable NVIDIA's GUI settings tool.
      nvidiaSettings = false;
      # We don't need video acceleration on a server. Disabling this
      # saves quite some disk space.
      videoAcceleration = false;
    };

    # On Blackwell MPT, the NVIDIA module(s) being auto-loaded causes
    # problems: https://github.com/NVIDIA/nvtrust/issues/109
    # nvidia-persistenced *must* be the first to load the module.
    boot.extraModprobeConfig = ''
      blacklist nvidia
      blacklist nvidia_drm
      blacklist nvidia_modeset
      blacklist nvidia_uvm
    '';

    # WARNING: Kata sets systemd's default target to `kata-containers.target`. Thus, some upstream services may not work out-of-the-box,
    # as they are `WantedBy=multi-user.target` or similar. In such cases, the service needs to be adjusted to be `WantedBy=kata-containers.target`
    # instead.

    # Configure the persistenced for use with CC GPUs (e.g. H100).
    # See: https://docs.nvidia.com/cc-deployment-guide-snp.pdf (Page 23 & 24)
    # Note that the current setup does not support all use cases with non-CC-GPUs.
    # See: https://github.com/NVIDIA/open-gpu-kernel-modules/issues/531#issuecomment-1711195538
    # and https://github.com/AMDESE/AMDSEV/issues/174#issuecomment-1660103561
    systemd.services."nvidia-persistenced" = {
      wantedBy = [ "kata-containers.target" ];
      serviceConfig.ExecStart = lib.mkForce "${lib.getExe config.hardware.nvidia.package.persistenced} --uvm-persistence-mode --verbose";
    };

    # kata-containers.target needs to pull this in so that we get a valid
    # CDI configuration inside the PodVM. This is not necessary, as we use the
    # legacy mode as of now, but will be once we switch to CDI.
    systemd.services."nvidia-container-toolkit-cdi-generator" = {
      wantedBy = [ "kata-containers.target" ];
      before = [ "kata-agent.service" ];
      after = [
        # Even if not being auto-loaded, the CDI generator service still
        # competes with nvidia-persistenced for loading the module, which
        # causes the same problem as mentioned at the modprobe config.
        # Thus, we need to make sure that the CDI generator is loaded
        # after nvidia-persistenced.
        "nvidia-persistenced.service"
      ];
    };
    systemd.services."kata-agent" = {
      # Wait for the CDI generator to finish before the kata agent starts,
      # but tolerate failure (e.g. no NVIDIA device in the coordinator)
      wants = [ "nvidia-container-toolkit-cdi-generator.service" ];
      after = [ "nvidia-container-toolkit-cdi-generator.service" ];
    };

    hardware.nvidia-container-toolkit.enable = true;
    hardware.nvidia-container-toolkit.mount-nvidia-docker-1-directories = true;

    # Make NVIDIA the "default" graphics driver to replace Mesa,
    # which saves us another Perl dependency.
    hardware.graphics.package = pkgs.contrastPkgs.nvidia-driver;
    hardware.graphics.package32 = pkgs.contrastPkgs.nvidia-driver;

    services.xserver.videoDrivers = [ "nvidia" ];

    contrast.systemd.allowedUnits = [
      "nvidia-container-toolkit-cdi-generator.service"
      "nvidia-persistenced.service"
    ];
  };
}
