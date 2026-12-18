# Copyright 2026 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  lib,
  buildGoModule,
}:

buildGoModule {
  pname = "tdxhost";
  version = "0.1.0";

  src = ../../../tools/tdxhost;

  proxyVendor = true;
  vendorHash = "sha256-oBgQBL1UDcP9z78ob5jJLnYrh23J709hqS8XCzKm0z0=";

  env.CGO_ENABLED = 0;

  ldflags = [ "-s" ];

  meta = lib.contrast.ourMeta { mainProgram = "tdxhost"; };
}
