# Copyright 2025 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  lib,
  buildGoModule,
  contrast,
  cli,
  makeWrapper,
  openssl,
  scripts,
}:

buildGoModule {
  buildTestBinaries = true;

  pname = "${contrast.pname}-e2e";
  inherit (contrast)
    version
    proxyVendor
    vendorHash
    ;

  inherit (cli)
    preConfigure
    postConfigure
    ;

  src =
    let
      inherit (lib) fileset path hasSuffix;
      root = ../../../../.;
      toRootPath = p: path.append root p;
    in
    fileset.toSource {
      inherit root;
      fileset = fileset.unions (
        (lib.map toRootPath [
          "go.mod"
          "go.sum"
          "apitypes/go.mod"
          "apitypes/go.sum"
          "sdk/go.mod"
          "sdk/go.sum"
          "cli/cmd/assets/image-replacements.txt"
          "e2e/systemd-units/expected-units.txt"
          "e2e/systemd-units/expected-units-gpu.txt"
          "internal/manifest/Milan.pem"
          "internal/manifest/Genoa.pem"
          "internal/manifest/Turin.pem"
          "internal/manifest/Intel_SGX_Provisioning_Certification_RootCA.pem"
        ])
        ++ [
          (fileset.intersection (fileset.fileFilter (file: hasSuffix ".go" file.name) root) (
            fileset.unions (
              lib.map toRootPath [
                "apitypes"
                "e2e"
                "internal"
                "cli"
                "sdk"
              ]
            )
          ))
        ]
      );
    };

  tags = contrast.tags ++ [ "e2e" ];

  env.CGO_ENABLED = 0;

  subPackages = [
    # keep-sorted start
    "e2e/apiversion"
    "e2e/atls"
    "e2e/attestation"
    "e2e/badaml-sandbox"
    "e2e/badaml-vuln"
    "e2e/containerd-11644-reproducer"
    "e2e/coordinator"
    "e2e/genpolicy-unsupported"
    "e2e/gpu"
    "e2e/imagepuller-auth"
    "e2e/imagestore"
    "e2e/ipsec"
    "e2e/kds-pcs-downtime"
    "e2e/manifest-compatibility"
    "e2e/memdump"
    "e2e/multi-runtime-class"
    "e2e/multiple-cpus"
    "e2e/openssl"
    "e2e/peerrecovery"
    "e2e/policy"
    "e2e/proxy"
    "e2e/regression"
    "e2e/release"
    "e2e/servicemesh"
    "e2e/systemd-units"
    "e2e/vault"
    "e2e/volumestatefulset"
    "e2e/workloadsecret"
    # keep-sorted end
  ];

  nativeBuildInputs = [ makeWrapper ];

  postInstall = ''
    wrapProgram "$out/bin/coordinator.test" --prefix PATH : "${openssl}/bin"
    wrapProgram "$out/bin/release.test" --prefix PATH : "${scripts.get-logs}/bin"
  '';

  # Skip fixup as binaries are already stripped and we don't
  # need any other fixup, saving some seconds.
  dontFixup = true;
}
