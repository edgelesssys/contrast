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
* Add `lastlog2-import.service` to the Kata target's Wants. The selection
  permits the new dependency because both units are already installed.
  Reviewing unit names alone misses this change.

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
