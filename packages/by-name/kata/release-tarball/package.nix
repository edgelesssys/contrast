# Copyright 2025 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  runtime,
  fetchzip,
  zstd,
}:

rec {
  inherit (runtime) version;
  go = fetchzip {
    url = "https://github.com/kata-containers/kata-containers/releases/download/${version}/kata-go-static-${version}-amd64.tar.zst";
    hash = "sha256-T7WAaOs4byf5R9dIvXI50Z0q2AxORbHkV8V0lw6hCtU=";
    stripRoot = false;
    nativeBuildInputs = [ zstd ];

    passthru.version = version;
    passthru.updateScript = ./update.sh;
  };

  rust = fetchzip {
    url = "https://github.com/kata-containers/kata-containers/releases/download/${version}/kata-static-${version}-amd64.tar.zst";
    hash = "sha256-3VrfLjUIrOjxKE3TKPkpbuC5rINp7ciTeA+ytKErH8Q=";
    stripRoot = false;
    nativeBuildInputs = [ zstd ];

    passthru.version = version;
    passthru.updateScript = ./update.sh;
  };
}
