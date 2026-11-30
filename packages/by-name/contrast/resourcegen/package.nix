# Copyright 2025 Edgeless Systems GmbH
# SPDX-License-Identifier: BUSL-1.1

{
  lib,
  buildGoModule,
  contrast,
  reference-values,
}:

buildGoModule (finalAttrs: {
  pname = "${contrast.pname}-resourcegen";
  inherit (contrast)
    version
    proxyVendor
    vendorHash
    ;

  # The source of the main module of this repo. We filter for Go files so that
  # changes in the other parts of this repo don't trigger a rebuild.
  src =
    let
      inherit (lib) fileset path hasSuffix;
      root = ../../../../.;
    in
    fileset.toSource {
      inherit root;
      fileset = fileset.unions [
        (path.append root "go.mod")
        (path.append root "go.sum")
        (path.append root "apitypes/go.mod")
        (path.append root "apitypes/go.sum")
        (path.append root "sdk/go.mod")
        (path.append root "sdk/go.sum")
        (fileset.fileFilter (file: hasSuffix ".yaml" file.name) (
          path.append root "internal/kuberesource/assets"
        ))
        (path.append root "internal/manifest/Milan.pem")
        (path.append root "internal/manifest/Genoa.pem")
        (path.append root "internal/manifest/Turin.pem")
        (path.append root "internal/manifest/Intel_SGX_Provisioning_Certification_RootCA.pem")
        (fileset.intersection (fileset.fileFilter (file: hasSuffix ".go" file.name) root) (
          fileset.unions [
            (path.append root "apitypes")
            (path.append root "internal/atls")
            (path.append root "internal/attestation")
            (path.append root "internal/constants")
            (path.append root "internal/idblock")
            (path.append root "internal/kuberesource")
            (path.append root "internal/logger")
            (path.append root "internal/manifest")
            (path.append root "internal/oid")
            (path.append root "internal/platforms")
            (path.append root "internal/retry")
            (path.append root "internal/userapi")
            (path.append root "internal/snp")
          ]
        ))
      ];
    };

  subPackages = [ "internal/kuberesource/resourcegen" ];

  postConfigure = ''
    install -D ${reference-values} internal/manifest/assets/reference-values.json
  '';

  env.CGO_ENABLED = 0;

  ldflags = [
    "-s"
    "-X github.com/edgelesssys/contrast/internal/constants.Version=v${finalAttrs.version}"
  ];

  tags = [ "contrast_unstable_api" ];

  # Skip fixup as binaries are already stripped and we don't
  # need any other fixup, saving some seconds.
  dontFixup = true;

  meta = lib.contrast.ourMeta { mainProgram = "resourcegen"; };
})
