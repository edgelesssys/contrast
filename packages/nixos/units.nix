# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

# Units and generators decide what runs in the podvm, and generators depend on its environment, which is largely
# controlled by the host. Thus, only allowed units and generators are installed.
# The units that can actually be started are checked by packages/by-name/kata/systemd-units.

{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.contrast.systemd;
  stage1 = config.boot.initrd.systemd;

  allowlist =
    description:
    lib.mkOption {
      type = with lib.types; listOf str;
      default = [ ];
      inherit description;
    };

  filterUnits =
    name: allowed: units:
    pkgs.runCommand name
      {
        allowed = lib.concatLines allowed;
        passAsFile = [ "allowed" ];
      }
      ''
        shopt -s nullglob
        allowed() {
          local template=$1
          if [[ $1 == *@*.* ]]; then
            template="''${1%%@*}@.''${1##*.}"
          fi
          grep -Fxq -e "$1" -e "$template" "$allowedPath"
        }

        cp -rP ${units} "$out"
        chmod -R u+w "$out"
        cd "$out"
        for entry in *; do
          case $entry in
          *.wants | *.requires | *.upholds | *.d) unit=''${entry%.*} ;;
          *) unit=$entry ;;
          esac
          if ! allowed "$unit"; then
            rm -r -- "$entry"
          elif [[ $entry != *.d && -d $entry ]]; then
            for dep in "$entry"/*; do
              allowed "$(basename -- "$dep")" || rm -- "$dep"
            done
          fi
        done

        for alias in *; do
          [[ -L $alias ]] || continue
          target=$(readlink -- "$alias")
          if [[ $target != /dev/null ]] && ! allowed "$(basename -- "$target")"; then
            echo "$alias is an alias of $target, which isn't allowed" >&2
            exit 1
          fi
        done
        while read -r unit; do
          if [[ ! -e $unit && ! -L $unit ]]; then
            echo "allowed unit $unit doesn't exist" >&2
            exit 1
          fi
          if [[ -L $unit && $(readlink -- "$unit") == /dev/null ]]; then
            echo "allowed unit $unit is masked" >&2
            exit 1
          fi
        done <"$allowedPath"
      '';

  isGenerator = path: lib.hasInfix "/system-generators/" path;
in

{
  options.contrast.systemd = {
    allowedUnits = allowlist "Units of the final system, including aliases. Templates allow their instances.";
    allowedGenerators = allowlist "Generators of the final system.";
    initrd = {
      allowedUnits = allowlist "Units of the initrd, including aliases. Templates allow their instances.";
      allowedGenerators = allowlist "Generators of the initrd.";
    };
  };

  config = {
    # The original entries can't be overridden, as the filtered ones are derived from them.
    environment.etc."systemd/system".enable = false;
    environment.etc.allowed-systemd-units = {
      target = "systemd/system";
      source =
        filterUnits "allowed-system-units" cfg.allowedUnits
          config.environment.etc."systemd/system".source;
    };
    boot.initrd.systemd.contents."/etc/systemd/system".enable = false;
    boot.initrd.systemd.contents.allowed-systemd-units = {
      target = "/etc/systemd/system";
      source =
        filterUnits "allowed-initrd-units" cfg.initrd.allowedUnits
          stage1.contents."/etc/systemd/system".source;
    };

    # systemd also runs the generators of its package, so those that aren't allowed are masked.
    environment.etc."systemd/system-generators".enable = false;
    environment.etc.allowed-systemd-generators = {
      target = "systemd/system-generators";
      source =
        pkgs.runCommand "allowed-system-generators"
          {
            allowed = lib.concatLines cfg.allowedGenerators;
            passAsFile = [ "allowed" ];
          }
          ''
            shopt -s nullglob
            builtin=${config.systemd.package}/lib/systemd/system-generators
            cp -rP ${config.environment.etc."systemd/system-generators".source} "$out"
            chmod u+w "$out"
            for generator in "$out"/* "$builtin"/*; do
              name=$(basename -- "$generator")
              grep -Fxq -- "$name" "$allowedPath" || ln -sfn /dev/null "$out/$name"
            done
            while read -r name; do
              if [[ -L $out/$name && $(readlink -- "$out/$name") == /dev/null ]] || [[ ! -e $out/$name && ! -e $builtin/$name ]]; then
                echo "allowed generator $name doesn't exist" >&2
                exit 1
              fi
            done <"$allowedPath"
          '';
    };

    # The initrd only contains the generators listed in its store paths.
    boot.initrd.systemd.suppressedStorePaths = map (path: path.source) (
      lib.filter (
        path: isGenerator path.source && !lib.elem (baseNameOf path.source) cfg.initrd.allowedGenerators
      ) stage1.storePaths
    );
    assertions = map (name: {
      assertion = lib.any (
        path:
        isGenerator path.source
        && baseNameOf path.source == name
        && path.enable
        && !lib.elem path.source stage1.suppressedStorePaths
      ) stage1.storePaths;
      message = "allowed initrd generator ${name} doesn't exist";
    }) cfg.initrd.allowedGenerators;

    contrast.systemd = {
      allowedUnits = [
        # keep-sorted start
        "-.slice"
        "basic.target"
        "blk-availability.service"
        "boot-complete.target"
        "cryptsetup-pre.target"
        "cryptsetup.target"
        "ctrl-alt-del.target"
        "dbus-broker.service"
        "dbus-org.freedesktop.hostname1.service"
        "dbus-org.freedesktop.login1.service"
        "dbus-org.freedesktop.resolve1.service"
        "dbus-org.freedesktop.timedate1.service"
        "dbus-org.freedesktop.timesync1.service"
        "dbus.service"
        "dbus.socket"
        "default.target"
        "dev-hugepages.mount"
        "dev-mqueue.mount"
        "emergency.service"
        "emergency.target"
        "exit.target"
        "final.target"
        "first-boot-complete.target"
        "fs.target"
        "generate-shutdown-ramfs.service"
        "graphical.target"
        "halt.target"
        "keys.target"
        "kmod-static-nodes.service"
        "linger-users.service"
        "local-fs-pre.target"
        "local-fs.target"
        "lvm-devices-import.path"
        "lvm-devices-import.service"
        "machine.slice"
        "machines.target"
        "modprobe@.service"
        "multi-user.target"
        "network-local-commands.service"
        "network-online.target"
        "network-pre.target"
        "network.target"
        "nscd.service"
        "nss-lookup.target"
        "nss-user-lookup.target"
        "paths.target"
        "post-boot.service"
        "poweroff.target"
        "printer.target"
        "reboot.target"
        "reload-systemd-vconsole-setup.service"
        "remote-cryptsetup.target"
        "remote-fs-pre.target"
        "remote-fs.target"
        "rescue.service"
        "rescue.target"
        "rpcbind.target"
        "run-initramfs.mount"
        "run-wrappers.mount"
        "shutdown.target"
        "sigpwr.target"
        "slices.target"
        "smartcard.target"
        "sockets.target"
        "soft-reboot.target"
        "suid-sgid-wrappers.service"
        "swap.target"
        "sys-fs-fuse-connections.mount"
        "sys-kernel-config.mount"
        "sys-kernel-debug.mount"
        "sys-kernel-tracing.mount"
        "sysinit-reactivation.target"
        "sysinit.target"
        "syslog.socket"
        "system.slice"
        "systemd-ask-password-console.path"
        "systemd-ask-password-console.service"
        "systemd-ask-password-wall.path"
        "systemd-ask-password-wall.service"
        "systemd-ask-password.socket"
        "systemd-ask-password@.service"
        "systemd-boot-random-seed.service"
        "systemd-coredump.socket"
        "systemd-coredump@.service"
        "systemd-creds.socket"
        "systemd-creds@.service"
        "systemd-exit.service"
        "systemd-fsck-root.service"
        "systemd-fsck@.service"
        "systemd-growfs-root.service"
        "systemd-growfs@.service"
        "systemd-halt.service"
        "systemd-hostnamed.service"
        "systemd-hostnamed.socket"
        "systemd-journal-catalog-update.service"
        "systemd-journal-flush.service"
        "systemd-journalctl.socket"
        "systemd-journalctl@.service"
        "systemd-journald-audit.socket"
        "systemd-journald-dev-log.socket"
        "systemd-journald-sync@.service"
        "systemd-journald-varlink@.socket"
        "systemd-journald.service"
        "systemd-journald.socket"
        "systemd-journald@.service"
        "systemd-journald@.socket"
        "systemd-localed.service"
        "systemd-logind.service"
        "systemd-loop@.service"
        "systemd-machine-id-commit.service"
        "systemd-modules-load.service"
        "systemd-mute-console.socket"
        "systemd-mute-console@.service"
        "systemd-oomd.service"
        "systemd-oomd.socket"
        "systemd-poweroff.service"
        "systemd-pstore.service"
        "systemd-random-seed.service"
        "systemd-reboot.service"
        "systemd-remount-fs.service"
        "systemd-resolved-monitor.socket"
        "systemd-resolved-varlink.socket"
        "systemd-resolved.service"
        "systemd-soft-reboot.service"
        "systemd-sysctl.service"
        "systemd-sysusers.service"
        "systemd-timedated.service"
        "systemd-timesyncd.service"
        "systemd-tmpfiles-clean.service"
        "systemd-tmpfiles-clean.timer"
        "systemd-tmpfiles-resetup.service"
        "systemd-tmpfiles-setup-dev-early.service"
        "systemd-tmpfiles-setup-dev.service"
        "systemd-tmpfiles-setup.service"
        "systemd-udev-trigger.service"
        "systemd-udevd-control.socket"
        "systemd-udevd-kernel.socket"
        "systemd-udevd-varlink.socket"
        "systemd-udevd.service"
        "systemd-update-done.service"
        "systemd-update-utmp.service"
        "systemd-user-sessions.service"
        "systemd-vconsole-setup.service"
        "time-set.target"
        "time-sync.target"
        "timers.target"
        "umount.target"
        "user-runtime-dir@.service"
        "user.slice"
        "user@.service"
        # keep-sorted end
      ];
      allowedGenerators = [
        # keep-sorted start
        "systemd-debug-generator"
        "systemd-fstab-generator"
        "systemd-veritysetup-generator"
        # keep-sorted end
      ];
      initrd.allowedUnits = [
        # keep-sorted start
        "basic.target"
        "ctrl-alt-del.target"
        "dbus.service"
        "dbus.socket"
        "default.target"
        "emergency.service"
        "emergency.target"
        "final.target"
        "halt.target"
        "initrd-cleanup.service"
        "initrd-find-etc.service"
        "initrd-find-nixos-closure.service"
        "initrd-fs.target"
        "initrd-nixos-activation.service"
        "initrd-parse-etc.service"
        "initrd-root-device.target"
        "initrd-root-fs.target"
        "initrd-switch-root.service"
        "initrd-switch-root.target"
        "initrd-udevadm-cleanup-db.service"
        "initrd.target"
        "kmod-static-nodes.service"
        "local-fs-pre.target"
        "local-fs.target"
        "modprobe@.service"
        "multi-user.target"
        "panic-on-fail.service"
        "paths.target"
        "poweroff.target"
        "reboot.target"
        "remote-veritysetup.target"
        "rescue.service"
        "rescue.target"
        "rpcbind.target"
        "run-nixos\\x2detc\\x2dmetadata.mount"
        "shutdown.target"
        "sigpwr.target"
        "slices.target"
        "sockets.target"
        "swap.target"
        "sys-kernel-config.mount"
        "sysinit.target"
        "syslog.socket"
        "sysroot-etc.mount"
        "sysroot-run.mount"
        "systemd-ask-password-console.path"
        "systemd-ask-password-console.service"
        "systemd-bsod.service"
        "systemd-fsck@.service"
        "systemd-halt.service"
        "systemd-journald-audit.socket"
        "systemd-journald-dev-log.socket"
        "systemd-journald.service"
        "systemd-journald.socket"
        "systemd-loop@.service"
        "systemd-modules-load.service"
        "systemd-poweroff.service"
        "systemd-reboot.service"
        "systemd-sysctl.service"
        "systemd-tmpfiles-setup-dev-early.service"
        "systemd-tmpfiles-setup-dev.service"
        "systemd-tmpfiles-setup-sysroot.service"
        "systemd-tmpfiles-setup.service"
        "systemd-udev-trigger.service"
        "systemd-udevd-control.socket"
        "systemd-udevd-kernel.socket"
        "systemd-udevd-varlink.socket"
        "systemd-udevd.service"
        "systemd-vconsole-setup.service"
        "timers.target"
        "umount.target"
        "veritysetup-pre.target"
        "veritysetup.target"
        # keep-sorted end
      ];
      initrd.allowedGenerators = [
        # keep-sorted start
        "systemd-debug-generator"
        "systemd-fstab-generator"
        "systemd-veritysetup-generator"
        # keep-sorted end
      ];
    };
  };
}
