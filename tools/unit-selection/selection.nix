# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  config,
  utils,
  lib,
  pkgs,
  ...
}:
let
  init = lib.importJSON ./initrd.json;
  root = lib.importJSON ./system.json;
  stage1 = config.boot.initrd.systemd;
  stage2 = config.systemd;

  select =
    type: cfg: policy:
    let
      allowed = policy.units ++ policy.upstream;
      allowedFile = pkgs.writeText "allowed-${type}" (lib.concatLines allowed);
      generated = utils.systemdUtils.lib.generateUnits {
        inherit type;
        inherit (cfg) package packages;
        inherit (policy) upstreamWants;
        upstreamUnits = policy.upstream;
        units = lib.filterAttrs (
          name: _: builtins.elem name (allowed ++ (policy.dropins or [ ]))
        ) cfg.units;
      };
    in
    pkgs.runCommand "selected-${type}" { } ''
      mkdir "$out"
      cp -rP ${generated}/. "$out/"
      chmod -R u+w "$out"
      # Packages and aliases also supply units. Keep only the selected names.
      for unit in "$out"/*; do
        if [[ -L $unit || -f $unit ]]; then
          grep -Fxq -- "$(basename "$unit")" ${allowedFile} || unlink "$unit"
        fi
      done
      while read -r name; do
        [[ -L "$out/$name" || -f "$out/$name" ]] || { echo "Missing $name" >&2; exit 1; }
      done < ${allowedFile}
    '';
in
{
  boot.initrd.systemd.contents."/etc/systemd/system".source = lib.mkForce (
    select "initrd" stage1 init
  );
  environment.etc."systemd/system".source = lib.mkForce (select "system" stage2 root);

  boot.initrd.systemd.suppressedStorePaths = lib.mkForce (
    map (x: x.source) (
      builtins.filter (
        x:
        lib.hasInfix "/system-generators/" (toString x.source)
        && !(builtins.elem (baseNameOf x.source) init.generators)
      ) stage1.storePaths
    )
  );

  environment.etc."systemd/system-generators".source = lib.mkForce (
    pkgs.runCommand "selected-generators" { } ''
      mkdir "$out"
      for gen in ${stage2.package}/lib/systemd/system-generators/*; do
        case "$(basename "$gen")" in
          ${lib.concatStringsSep "|" root.generators}) ;;
          *) ln -s /dev/null "$out/$(basename "$gen")" ;;
        esac
      done
    ''
  );
}
