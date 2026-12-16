# Selecting PodVM units at build time

This experiment applies a NixOS module to the regular x86_64 Kata image.
The default image build stays unchanged. From the repository root, run

```sh
nix build --impure -f tools/unit-selection check --no-link
nix build --impure -f tools/unit-selection selected.image -o result-selected
nix build --impure -f tools/unit-selection base.image -o result-base
```

The check compares the generators with the lists in `initrd.json` and
`system.json`. It also tests two changes.

* Add a service in both stages and a generator in the final system. They
  appear in the unfiltered directories. With selection enabled, the three
  output directories stay unchanged.
* Add `post-boot.service` to the Kata target's Wants. The selection
  permits the new dependency because both units are already installed.
  Reviewing unit names alone misses this change.

## Selection

The kernel configuration disables `kexec`, suspend, hibernation, Bluetooth,
audio, backlight control and RF kill. The inventories omit their units.
The image uses a fixed partition layout, so it also omits runtime
repartitioning and factory reset. The guest has no previous login database
to migrate from its tmpfs-backed `/var` and doesn't use `systemd-nspawn` or capsules.

Both Kata runtimes already mask the `networkd` service and socket. The
selection omits `networkd`, `machined` and `portabled`, including their D-Bus
aliases. It also drops the weekly `fstrim` timer and service. Long-lived
guests lose scheduled discard on filesystems that support it.

Neither stage uses `systemd.run=`, and the final system has no `/etc/clonetab`.
Both stages keep the debug generator for kernel command line masks, the
`fstab` generator for mounts and the verity generator for dm-verity.

## Scope

The inventories start from existing unit directories, including aliases
and masks. They haven't been audited for minimality. The module uses
NixOS's internal `generateUnits` helper and filters package entries
afterward. It keeps dependency directories and handles standalone
drop-ins separately.

The initrd filter covers individual generator paths. The final system masks
unlisted generators from systemd and replaces the normal generator directory
in `/etc`. This also drops generators contributed through packages and modules.
The experiment doesn't constrain dynamically created units, unit contents or
environment generators. It doesn't cover GPU or debug variants.
