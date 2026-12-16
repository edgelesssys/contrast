# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

let
  inherit (builtins) getFlake;
  flake = getFlake (toString ../..);
  p = flake.legacyPackages.x86_64-linux.base;
  make =
    modules:
    p.kata.image.override {
      mkNixosConfig =
        args:
        let
          extended = (p.mkNixosConfig args).extendModules { inherit modules; };
        in
        extended // { image = extended.config.system.build.image; };
      buildVerityMicroVM =
        cfg:
        let
          c = cfg.config;
        in
        {
          image = p.buildVerityMicroVM cfg;
          init = c.boot.initrd.systemd.contents."/etc/systemd/system".source;
          root = c.environment.etc."systemd/system".source;
          gen = c.environment.etc."systemd/system-generators".source;
          ramdisk = c.system.build.initialRamdisk;
          systemd = c.systemd.package;
        };
    };
  base = make [ ];
  selected = make [ ./selection.nix ];
  probe = make [ ./probe.nix ];
  guarded = make [
    ./selection.nix
    ./probe.nix
  ];
  activation = make [
    ./selection.nix
    { systemd.targets.kata-containers.wants = [ "post-boot.service" ]; }
  ];
in
{
  inherit
    base
    selected
    probe
    guarded
    activation
    ;
  check =
    p.nixpkgs.runCommand "check-unit-selection"
      {
        nativeBuildInputs = [ p.nixpkgs.jq ];
        initrdContents = selected.ramdisk.contentsJSON;
        passAsFile = [ "initrdContents" ];
      }
      ''
        test -e ${probe.init}/poc-test.service
        test -e ${probe.root}/poc-test.service
        test -x ${probe.gen}/poc-generator
        diff -r --no-dereference ${selected.init} ${guarded.init}
        diff -r --no-dereference ${selected.root} ${guarded.root}
        diff -r --no-dereference ${selected.gen} ${guarded.gen}
        test ! -e ${guarded.init}/poc-test.service
        test ! -e ${guarded.root}/poc-test.service
        test ! -e ${guarded.gen}/poc-generator

        jq -r '.generators[]' ${./initrd.json} | sort > expected
        jq -r '.[].source | select(contains("/system-generators/")) | split("/")[-1]' "$initrdContentsPath" | sort > actual
        diff -u expected actual
        jq -r '.generators[]' ${./system.json} | sort > expected
        for gen in ${selected.systemd}/lib/systemd/system-generators/*; do
          name=$(basename "$gen")
          if [[ ! -L ${selected.gen}/$name ]]; then
            echo "$name"
          else
            test "$(readlink "${selected.gen}/$name")" = /dev/null
          fi
        done | sort > actual
        diff -u expected actual

        # Removing a unit must also remove links pulling it into a target.
        find -L ${selected.init} ${selected.root} -type l -print > broken
        test ! -s broken || { cat broken >&2; exit 1; }

        # Adding a dependency between approved units leaves the filenames unchanged.
        (cd ${selected.root} && find . | sort) > before
        (cd ${activation.root} && find . | sort) > after
        cmp before after
        test -f ${selected.root}/post-boot.service
        if grep '^Wants=.*post-boot[.]service' ${selected.root}/kata-containers.target; then exit 1; fi
        grep '^Wants=.*post-boot[.]service' ${activation.root}/kata-containers.target
        touch "$out"
      '';
}
