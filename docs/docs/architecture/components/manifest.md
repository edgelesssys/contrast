# The manifest

The manifest is the configuration file for the Coordinator, defining your confidential deployment.
It's automatically generated from your deployment by the Contrast CLI and uses JSON format (`manifest.json`).

The manifest has the following higher level structure:

```json
{
  "Policies": {
    "<policy-hash>": {
      "SANs": [ "<san1>", "<san2>", ... ],
      "WorkloadSecretID": "<workload-secret-id>",
      "Role": "<role>"
    },
    ...
  },
  "ReferenceValues": {
    "snp": [
      {
        "ProductName": "<product-name>",
        "TrustedMeasurement": "<trusted-measurement>",
        "APEIP": "<ap-eip>",
        "MinimumTCB": { },
        "GuestPolicy": { },
        "PlatformInfo": { }
      },
      ...
    ],
    "tdx": [
      {
        "MrTd": "<mr-td>",
        "MrSeam": "<mr-seam>",
        "Rtmrs": [ "<rtmr0>", "<rtmr1>", "<rtmr2>", "<rtmr3>" ],
        "Xfam": "<xfam>",
        ...
      },
      ...
    ]
  },
  "WorkloadOwnerPubKeys": [ "<workload-owner-key1>", "<workload-owner-key2>", ... ],
  "SeedshareOwnerPubKeys": [ "<seedshare-owner-key1>", "<seedshare-owner-key2>", ... ]
}
```

## `Policies` {#policies}

The identities of your Pods, represented by the hashes of their respective initdata documents.

### `Policies.*.SANs` {#policies-sans}

The Coordinator will add the Subject Alternative Names (SANs) to the workload certificate for the workload with the respective policy hash after verification.
Allowed values are:

- IP addresses
- URIs
- DNS names

The Contrast CLI adds the workload resource name (for example, the `Deployment` name) to the manifest as a DNS SAN.
In addition, the Coordinator will add the pod IP address to the certificate.

If the pod is exposed via a different IP than the pod IP, for example a load balancer, and you want to include that IP in the certificate for verification,
insert the desired IP address into the list of SANs.
The change could look like this:

```diff
   "Policies": {
     ...
     "99dd77cbd7fe2c4e1f29511014c14054a21a376f7d58a48d50e9e036f4522f6b": {
       "SANs": [
-        "web"
+        "web",
+        "203.0.113.34"
       ],
     },
```

Some authentication and authorization schemes rely on URI SANs in X.509 certificates.
For example, [SPIFFE IDs] are URIs and are often found as certificate SANs.
The change to add such an URI SAN to the manifest could look like this:

```diff
   "Policies": {
     ...
     "99dd77cbd7fe2c4e1f29511014c14054a21a376f7d58a48d50e9e036f4522f6b": {
       "SANs": [
-        "web"
+        "web",
+        "spiffe://acme.com/billing/payments"
       ],
     },
```

[SPIFFE IDs]: https://spiffe.io/docs/latest/spiffe-about/spiffe-concepts/#spiffe-id

### `Policies.*.WorkloadSecretID` {#policies-workload-secret-id}

The `WorkloadSecretID` is used in addition to the secret seed to derive the workload secret.
It's a non-interpreted string and defaults to the qualified Kubernetes resource name of the pod.
As long as the `WorkloadSecretID` remains unchanged, the derived workload secret will remain stable across manifest updates and Coordinator recovery.

See [Workload secrets](../secrets.md#workload-secrets) for more information.

### `Policies.*.Role` {#policies-role}

Contrast role assigned to the workload.
The only supported value is `coordinator`, which identifies the Coordinator within the manifest.
Workloads don't set this field.

## `ReferenceValues` {#reference-values}

The remote attestation reference values for the confidential micro-VM that's the runtime environment of your Pods.
The reference values cover both the platform configuration as well as the guest TCB.
They're independent from the workload code, but can differ with the platform, Contrast version, and VM CPU count.

The reference values are grouped by confidential computing technology, there is a `snp` and a `tdx` section.
Each of those sections contains a list of reference value sets.
The Coordinator will accept a workload if its attestation report matches _any_ of the listed reverence value sets exactly.

### `ReferenceValues.snp.*.ProductName` {#snp-product-name}

The product name of your platform.
`Milan` and `Genoa` are supported by Contrast.

### `ReferenceValues.snp.*.TrustedMeasurement` {#snp-trusted-measurement}

The `TrustedMeasurement` is a hash over the initial memory contents and state of the confidential VM.
It covers the guest firmware, the initrd and kernel as well as the kernel command line.
The kernel command line contains the dm-verity hash of the root filesystem, which contains all Contrast components that run inside the guest.

It's the (launch) `MEASUREMENT` from the SNP `ATTESTATION_REPORT`, according to Table 23 in the [SEV ABI Spec].
Contrast is able to extrapolate from this single-vCPU measurement to those for up to 220 vCPUs.

### `ReferenceValues.snp.*.APEIP` {#snp-ap-eip}

The `APEIP` is the SEV-ES reset vector read from the OVMF firmware's footer GUID table.
It's used together with [`TrustedMeasurement`](#snp-trusted-measurement) to derive the expected launch measurement for any vCPU count between 2 and 220.

This field is injected automatically by `contrast generate` from the OVMF binary embedded in the CLI build and doesn't need to be set manually.

When absent (manifests generated by older CLI versions), verification falls back to treating `TrustedMeasurement` as an exact vCPU measurement.

### `ReferenceValues.snp.*.MinimumTCB` {#snp-minimum-tcb}

The `MinimumTCB` defines the minimum secure version numbers (SVNs) for the platform components.
The Contrast Coordinator compares these value against both the `COMMITTED_TCB` and `LAUNCH_TCB`,
where the `LAUNCH_TCB` is the TCB that was committed when the VM was first launched,
and the `COMMITTED_TCB` is the TCB that's currently committed on the platform.
Provisional firmware isn't considered, as it can be rolled back by a malicious platform operator at any time.

AMD doesn't provide an accessible way to acquire the latest TCB values for your platform.
Visit the [AMD SEV developer portal](https://www.amd.com/en/developer/sev.html) and download the latest firmware package for your processor family.
Unpack and inspect the contained release notes, which state the SNP firmware SVN (called `SPL` (security patch level) in that document).
Contact your hardware vendor or BIOS firmware provider for information about the other TCB components

To check the current TCB level of your platform, use [`snphost`]:

```sh
snphost show tcb
```
```console
Reported TCB: TCB Version:
  Microcode:   72
  SNP:         23
  TEE:         0
  Boot Loader: 9
  FMC:         None
Platform TCB: TCB Version:
  Microcode:   72
  SNP:         23
  TEE:         0
  Boot Loader: 9
  FMC:         None
```

The values listed as `Reported TCB` to should be greater or equal to the `MinimumTCB` values in `manifest.json`.
The `Platform TCB` can be higher than the `Reported TCB`, in this case, the platform has provisional firmware enrolled.
Contrast relies on the committed TCB values, as provisional firmware can be rolled back anytime by the platform operator.

:::warning

The TCB values observed on the target platform using `snphost` might not be trustworthy.
Your channel to the system or the system itself might be compromised.
The deployed firmware could be outdated and vulnerable.

:::

#### `ReferenceValues.snp.*.MinimumTCB.BootloaderVersion` {#snp-tcb-bootloader-version}

SVN of the bootloader of the secure processor.

#### `ReferenceValues.snp.*.MinimumTCB.TEEVersion` {#snp-tcb-tee-version}

SVN of the OS of the secure processor.
See [SEV ABI Spec], Section 2.2.

#### `ReferenceValues.snp.*.MinimumTCB.SNPVersion` {#snp-tcb-snp-version}

SVN of the SNP firmware.
See [SEV ABI Spec], Section 2.2.

#### `ReferenceValues.snp.*.MinimumTCB.MicrocodeVersion` {#snp-tcb-microcode-version}

SVN of the CPU microcode.
See [SEV ABI Spec], Section 2.2.

#### `ReferenceValues.snp.*.MinimumTCB.FMCVersion` {#snp-tcb-fmc-version}

Always `None` for Milan and Genoa platforms.

### `ReferenceValues.snp.*.GuestPolicy` {#snp-guest-policy}

This is the guest policy according to Section 4.3 of the [SEV ABI Spec].
It's enforced during the launch of the confidential VM.

The guest policy is configurable. `contrast generate` reads the policy from the manifest and uses it
to compute the SNP ID block that's injected as a pod annotation during generate.
Support for some guest policy configurations depends on the host kernel and firmware version.
A mismatch usually manifests in a QEMU message like this in the Kata logs: `qemu-system-x86_64: sev_snp_launch_start: SNP_LAUNCH_START ret=-22`.

:::warning

Changing the guest policy requires re-running `contrast generate` to update annotations on the confidential pods' YAML,
even if the deployment YAML itself hasn't changed.

:::

The default policy shipped with Contrast leaves all fields except for [`SMT`](#snp-guest-policy-smt) at their default value (0 or `false`).

#### `ReferenceValues.snp.*.GuestPolicy.ABIMinor` {#snp-guest-policy-abi-minor}

The minimum SEV-SNP ABI minor version the guest requires from the firmware.
Recommended: keep the default `0`, unless you depend on features of a newer ABI.

#### `ReferenceValues.snp.*.GuestPolicy.ABIMajor` {#snp-guest-policy-abi-major}

The minimum SEV-SNP ABI major version the guest requires from the firmware.
Recommended: keep the default `0`, unless you depend on features of a newer ABI.

#### `ReferenceValues.snp.*.GuestPolicy.SMT` {#snp-guest-policy-smt}

Whether the guest may run on a platform with simultaneous multithreading (SMT) enabled.
Recommended: keep the default `true`, as SMT is enabled on most cloud platforms and disabling it would reject them.
Set it to `false` only if you control the hardware and have SMT disabled, to mitigate SMT-based side-channel attacks.

#### `ReferenceValues.snp.*.GuestPolicy.MigrateMA` {#snp-guest-policy-migrate-ma}

Whether the guest may be associated with a migration agent.

:::danger

According to the [SEV ABI Spec], section 4.1.1, migration agents are considered part of the TCB and need to be verified alongside the VM.
Contrast doesn't support verification of migration agents, and thus can't ensure the integrity of a migrated VM.
**Don't enable this feature.**

:::

#### `ReferenceValues.snp.*.GuestPolicy.Debug` {#snp-guest-policy-debug}

Whether the guest may be launched in debug mode.

:::danger

The host can decrypt memory pages of VMs launched in debug mode.
**Don't enable this feature.**

:::

#### `ReferenceValues.snp.*.GuestPolicy.SingleSocket` {#snp-guest-policy-single-socket}

Whether the guest may only be activated on a single CPU socket.
Recommended: keep the default `false`, unless your threat model requires restricting the guest to one socket
(for example, to avoid the inter-socket interconnect).

#### `ReferenceValues.snp.*.GuestPolicy.CXLAllowed` {#snp-guest-policy-cxl-allowed}

Whether the platform may populate CXL with devices or memory.
CXL memory isn't protected by SEV-SNP in the same way as DRAM, so this should usually stay `false`.

#### `ReferenceValues.snp.*.GuestPolicy.MemAES256XTS` {#snp-guest-policy-mem-aes256xts}

If `true`, AES-256-XTS is required for memory encryption.
If `false`, the platform may use either AES-128-XEX or AES-256-XTS.
Recommended: `true` if your target platform supports it (Genoa and later), otherwise `false`.

#### `ReferenceValues.snp.*.GuestPolicy.RAPLDis` {#snp-guest-policy-rapl-dis}

If `true`, the Running Average Power Limit (RAPL) interface must be disabled.
RAPL exposes power measurements that have been used as a side channel.
Recommended: `true` if your platform supports disabling RAPL, see also [`PlatformInfo.RAPLDisabled`](#snp-platform-info-rapl-disabled).

#### `ReferenceValues.snp.*.GuestPolicy.CipherTextHidingDRAM` {#snp-guest-policy-ciphertext-hiding-dram}

If `true`, ciphertext hiding must be enabled.
Ciphertext hiding prevents the host from reading the ciphertext of guest memory pages, which defends against ciphertext side-channel attacks.
Recommended: `true` if your platform supports it, see also [`PlatformInfo.CiphertextHidingDRAMEnabled`](#snp-platform-info-ciphertext-hiding-dram-enabled).

#### `ReferenceValues.snp.*.GuestPolicy.PageSwapDisable` {#snp-guest-policy-page-swap-disable}

If `true`, the guest can't use the `SNP_PAGE_MOVE`, `SNP_SWAP_OUT` and `SNP_SWAP_IN` commands, which let the hypervisor move guest pages.
Disabling these commands defends against some side-channel attacks.
Recommended: `true` if firmware and host kernel support it, and the host KVM doesn't move pages (which is true for the upstream Linux kernel).

### `ReferenceValues.snp.*.PlatformInfo` {#snp-platform-info}

The `PLATFORM_INFO` structure according to Table 24 in the [SEV ABI Spec].

This has some overlap with the [`GuestPolicy`](#snp-guest-policy), but is checked as part of the attestation report.

Unless stated otherwise, the `PlatformInfo` fields are booleans and default to `false`.

#### `ReferenceValues.snp.*.PlatformInfo.SMTEnabled` {#snp-platform-info-smt-enabled}

Whether the platform may have SMT enabled.
Contrast enables this by default, see [`GuestPolicy.SMT`](#snp-guest-policy-smt) for details.

#### `ReferenceValues.snp.*.PlatformInfo.TSMEEnabled` {#snp-platform-info-tsme-enabled}

Whether the platform may have transparent secure memory encryption (TSME) enabled.
TSME encrypts all of DRAM with a platform key, in addition to the per-guest keys of SEV-SNP.
It doesn't weaken the guest's protection, so you may set `true` to accept platforms with TSME.

<!-- TODO(burgerdev): it's likely a bug in go-sev-guest that this needs to be allowed. -->

#### `ReferenceValues.snp.*.PlatformInfo.ECCEnabled` {#snp-platform-info-ecc-enabled}

If `true`, the platform must use ECC memory.
Recommended: `true` if you want to use ECC memory and your platform supports it.

#### `ReferenceValues.snp.*.PlatformInfo.RAPLDisabled` {#snp-platform-info-rapl-disabled}

If `true`, the platform must have RAPL disabled.
See [`GuestPolicy.RAPLDis`](#snp-guest-policy-rapl-dis) for details.

#### `ReferenceValues.snp.*.PlatformInfo.CiphertextHidingDRAMEnabled` {#snp-platform-info-ciphertext-hiding-dram-enabled}

If `true`, the platform must have ciphertext hiding enabled.
See [`GuestPolicy.CipherTextHidingDRAM`](#snp-guest-policy-ciphertext-hiding-dram) for details.

#### `ReferenceValues.snp.*.PlatformInfo.AliasCheckComplete` {#snp-platform-info-alias-check-complete}

If `true`, the platform must have completed the memory alias check since the last reset, and found no aliased addresses.
This is a mitigation for [BadRAM](https://badram.eu/), see [AMD-SB-3015](https://www.amd.com/en/resources/product-security/bulletin/amd-sb-3015.html#mitigation).
Recommended: `true` if your platform's firmware supports it.

#### `ReferenceValues.snp.*.PlatformInfo.IOMMUWriteSafe` {#snp-platform-info-iommu-write-safe}

If `true`, the platform must have the hardware fix for [CVE-2023-20585](https://nvd.nist.gov/vuln/detail/cve-2023-20585).
Platforms without the fix must set [`MinimumMitigationVector`](#snp-minimum-mitigation-vector) to a value that includes the mitigation bit for CVE-2023-20585.
The shipped reference values don't set this field, so the default verification doesn't check this mitigation.
See [AMD-SB-3016](https://www.amd.com/en/resources/product-security/bulletin/AMD-SB-3016.html) for details.
Recommended: `true` if your hardware has the fix (Turin and later).

#### `ReferenceValues.snp.*.PlatformInfo.TIOEnabled` {#snp-platform-info-tio-enabled}

Whether the platform may have SEV-TIO enabled.
SEV-TIO lets guests share trusted device interfaces, which extends the trust boundary to devices.
Recommended: keep `false`.

### `ReferenceValues.snp.*.MinimumMitigationVector` {#snp-minimum-mitigation-vector}

The minimum mitigation vector the guest must have during the lifetime of the guest.
The mitigation vector indicates the mitigation status of specific platform vulnerabilities, compare Section 3.5 of the [SEV ABI Spec].
The Contrast Coordinator compares these value against both `LAUNCH_MIT_VECTOR` and `CURRENT_MIT_VECTOR` from the SNP `ATTESTATION_REPORT`, according to Table 23 in the [SEV ABI Spec].

The bits for individual mitigations are published as part of AMD's security bulletins, for example on [CVE-2025-0033].
Notice that the mitigation might differ between different processor families.

[CVE-2025-0033]: https://www.amd.com/en/resources/product-security/bulletin/amd-sb-3020.html

### `ReferenceValues.snp.*.AllowedChipIDs` {#snp-allowed-chip-ids}

These are matched against the `CHIP_ID` field from the SNP attestation report, as documented in Table 23 in the [SEV ABI Spec].
If the list is empty or null, all chip IDs are accepted.

In case hardware is operated by you instead of a third party, or you are able to gain physical access to the hardware to audit it,
you can list the known-good chip IDs of the hardware to ensure that the hardware is genuine and operated in a trusted physical environment.

To show the chip ID of a system, use [`snphost`]:

```sh
snphost show identifier
```

The returned value can be inserted into the `AllowedChipIDs` list.

:::warning

The chip ID must be retrieved from a machine by physically accessing it.
If you retrieve the chip ID via a remote channel, your traffic could already be redirected to a hostile environment that allows an attacker physical access.

:::

### `ReferenceValues.tdx.*.MrTd` {#tdx-mr-td}

The TD measurement register (`MRTD`) is a hash over the initial memory content of the confidential VM.
The initial memory content for Contrast is the OVMF guest firmware.

See Table 3.50 (`TDINFO_BASE`) and Section 5.4.53.3.2 in the [TDX ABI Spec] for more information.

### `ReferenceValues.tdx.*.MrSeam` {#tdx-mr-seam}

`MrSeam` is the SHA384 hash of the TDX module that created the confidential VM, according to Table 3.46 (`TEE_TCB_INFO`) in the [TDX ABI Spec].

You should retrieve the TDX module via a trustworthy channel from Intel, for example by downloading the TDX module from [Intel's GitHub repository] and hashing the module on a trusted machine.
You can also reproduce the release artifact by following the build instructions linked in the release notes.

You can check the hash of the in-use TDX module by executing

```sh
sha384sum /boot/efi/EFI/TDX/TDX-SEAM.so | cut -d' ' -f1
```

This value changes whenever the TDX module is replaced, so re-extract it after updating the module.

:::warning

The TDX module hash (`MrSeam`) observed on the target platform might not be trustworthy.
Your channel to the system or the system itself might be compromised.
Make sure to retrieve or reproduce the value on a trusted machine.

:::

[Intel's GitHub repository]: https://github.com/intel/confidential-computing.tdx.tdx-module/releases

### `ReferenceValues.tdx.*.Rtmrs[4]` {#tdx-rtmrs}

For non-GPU TDX workloads, each `contrast generate` run selects RTMR0 values for the CPU counts required by the input resources.
It updates `Rtmrs[0]` and `Rtmr0Alternatives` even in an existing manifest, replacing manual edits to those fields.
Other TDX reference values are preserved. Generation fails if MRTD or RTMR1-3 differ from the CLI's embedded runtime measurements.

RTMRs are the runtime extendable measurement registers of TDX, as specified in Table 3.50 (`TDINFO_BASE`) in the [TDX ABI Spec].
They cover the guest firmware, the initrd and kernel as well as the kernel command line.
The kernel command line contains the dm-verity hash of the root filesystem, which contains all Contrast components that run inside the guest.

### `ReferenceValues.tdx.*.Xfam` {#tdx-xfam}

The extended features available mask (`XFAM`) determines the set of extended features available for use by the guest and is documented in Section 3.4.2 (`XFAM`) in the [TDX ABI Spec].

### `ReferenceValues.tdx.*.AllowedPIIDs` {#tdx-allowed-piids}

These are matched against the `PIID` field from the PCK certificate, as documented in section 1.3.5 of the [SGX PCK Spec].
If the list is empty or null, all PIIDs are accepted.

You can obtain the PIIDs for your hardware using Intel's [PoE Generator](https://github.com/intel/confidential-computing.tee.dcap.poe/blob/v1.26/poe-gen-tool/README.md).
Download the latest release, extract the binary and make it available in `PATH` (for example, place it in `/usr/local/bin`).
We recommend using the platform manifest to extract the PIID, which should be written to a file `pckid_retrieval.csv` by the [`PCKIDRetrievalTool`] during platform registration.
Consult the tool's documentation for other ways to extract the PIID.
The following command will print a JSON document, containing the hex-encoded PIID under the key `platformInstanceId`.

```bash
cut -d, -f6 pckid_retrieval.csv | poe-gen-tool extract --type pm /dev/stdin
```

:::warning

The `PIID` is derived from the platform's SGX provisioning keys.
Updating the platform firmware can regenerate those keys, which changes the `PIID` and requires the platform to be re-registered with Intel.
Until the re-registration is completed, Intel doesn't issue PCK certificates for the platform.
The platform fetches its PCK certificate while generating a quote, so quote generation itself fails rather than producing a quote that later fails verification.
After a firmware update, re-extract the `PIID` and update this list.

:::

### `ReferenceValues.tdx.*.MemoryIntegrity` {#tdx-memory-integrity}

The `MemoryIntegrity` field controls verification of the TDX memory integrity mode (see [TDX Module Spec], chapter 16).
Setting it to `true` enforces the _cryptographic integrity_ mode.
Any mode is allowed if the field is absent or `false` (the default).

### `ReferenceValues.tdx.*.SMTDisabled` {#tdx-smt-disabled}

The `SMTDisabled` field controls whether simultaneous multithreading (SMT) should be allowed.
Enforcing SMT to be disabled helps reduce the attack surface exposed to other guest VMs or the hypervisor, but significantly reduces performance and compute density.
Any mode is allowed if the field is absent or `false` (the default).

### `ReferenceValues.tdx.*.StaticPlatform` {#tdx-static-platform}

A TDX platform can be configured to allow new packages (processors) to be added after initial registration.
This is documented in the [SGX Remote Attestation for Mulit-Package Platforms] guide.
If `StaticPlatform` is set to true, verification ensures that dynamic addition of new packages is prohibited.
If the field is absent or `false` (the default), this configuration isn't checked.

### `ReferenceValues.tdx.*.MinTCBEvaluationDataNumber` {#tdx-min-tcb-evaluation-data-number}

The `TCBInfo` that's fetched from the Intel PCS is versioned with a `TCBEvaluationDataNumber`.
By default, the PCS serves `TCBInfo` that may be up to 12 months out of date.
The exact semantics of this number are documented in the [Intel PCS API Spec](https://api.portal.trustedservices.intel.com/content/documentation.html#pcs-tcb-info-tdx-v4).

If this field is set, TDX verification in CLI and Coordinator will request a `TCBInfo` at that number.
You can use this to force a more recent `TCBInfo` than what would normally be served.
Be aware, though, that older `TCBInfo` numbers are eventually removed from the PCS, at which point TDX verification will fail with an HTTP error 410.

## `WorkloadOwnerPubKeys` {#workload-owner-pub-keys}

A list of workload owner public keys.
Used for authenticating manifest updates.

By default, the list contains the key that was passed to the Contrast CLI on `contrast generate` via the `--add-workload-owner-key` flag.
If the flag wasn't used, the workload owner key was generated and stored in the workspace as `workload-owner.pem`.

The Coordinator uses this list to authenticate manifest updates submitted via `contrast set`.
The initial manifest is authenticated against its own list.
If multiple workload owner keys are specified, any of the corresponding private keys can be used to set a new manifest.

If the manifest is generated with the `--disable-updates` flag, the `WorkloadOwnerPubKeys` list is empty.
In this case, setting the initial manifest doesn't require authentication, and anyone who can reach the uninitialized Coordinator can set it (causing client-side verification to fail, of course).
Updates to the manifest are disabled and the [deployment is immutable](../../howto/immutable-deployments.md).

## `SeedshareOwnerPubKeys` {#seedshare-owner-pub-keys}

Public keys of seed share owners.
Used to authenticate user recovery and permission to handle the secret seed.

Setting a manifest where the `WorkloadOwnerPubKeys` has been removed will render the deployment [immutable](../../howto/immutable-deployments.md).
Doing the same for the `SeedshareOwnerKeys` field makes Coordinator recovery and workload secret recovery impossible.

[`snphost`]: https://github.com/virtee/snphost
[SEV ABI Spec]: https://www.amd.com/content/dam/amd/en/documents/developer/56860.pdf
[TDX ABI Spec]: https://www.intel.com/content/www/us/en/content-details/865802/intel-tdx-module-abi-specification.html
[TDX Module Spec]: https://www.intel.com/content/www/us/en/content-details/867568/intel-tdx-module-base-architecture-specification.html
[SGX PCK Spec]: https://api.trustedservices.intel.com/documents/Intel_SGX_PCK_Certificate_CRL_Spec-1.5.pdf
[`PCKIDRetrievalTool`]: https://github.com/intel/confidential-computing.tee.dcap/blob/717f2a91ca732c3309b0c59d21757463133eb440/tools/PCKRetrievalTool/README.txt
[SGX Remote Attestation for Mulit-Package Platforms]: https://cc-enabling.trustedservices.intel.com/intel-dcap-mp-ra/02/overview/#add-package-replace-package
