# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{ pkgs, ... }:
let
  generator = pkgs.writeShellScript "poc-generator" "exit 0";
  service = target: {
    description = "Selection test";
    wantedBy = [ target ];
    serviceConfig = {
      Type = "oneshot";
      ExecStart = "${pkgs.coreutils}/bin/true";
    };
  };
in
{
  systemd.services.poc-test = service "kata-containers.target";
  systemd.generators.poc-generator = generator;
  boot.initrd.systemd.services.poc-test = service "initrd.target";
}
