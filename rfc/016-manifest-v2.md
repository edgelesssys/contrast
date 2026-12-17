# RFC 016: Manifest v2

## Background

The Contrast manifest structure was historically grown and shows several deficits that are hard to work around.
This section is a critique of structures taken from Contrast release `v1.26.0`.

### Top-level structure

```go
type Manifest struct {
  Policies map[HexString]PolicyEntry // Policy hash -> identity configuration
  ReferenceValues ReferenceValues
  WorkloadOwnerPubKeys []HexString
  SeedshareOwnerPubKeys []HexString
}
```

Policies and reference values are listed separately, but the policy keys are software configuration values (`HOSTDATA`), which also occur in evidence.
Furthermore, this structure forces every Contrast workload to have a policy, which prevents adding support for other CC use cases (for example, cloud CVMs for which `HOSTDATA` can't be set).

Workload owner and seed share owner keys are top-level items, which means that any further configuration for those also needs to go top-level.
Seedshare owner keys are hard-coded as `PKCS#1`, which doesn't provide a lot of cryptographic agility.
Workload owner keys are encoded as PKIX, which is an ok format but needs to be parsed to audit the key type.

### `Policies`

```go
type PolicyEntry struct {
  SANs             []string // Added to the certificate
  WorkloadSecretID string // Determines what workload secret the idenitified workload gets
  Role             Role // enum, currently only "coordinator" has meaning
}
```

The `PolicyEntry` struct by itself is fine, as a list of things granted to an authorized workload.
The association of one `PolicyEntry` per hash makes this hard to compose, and precludes CVMs without a policy.

### `ReferenceValues`

```go
type ReferenceValues struct {
  SNP []struct{
    TrustedMeasurement HexString
    MinimumTCB              SNPTCB
    GuestPolicy             abi.SnpPolicy
    PlatformInfo            abi.SnpPlatformInfo
    // ...
  }
  TDX []struct{
    MrTd                       HexString
    Rtmrs                      [4]HexString
    MrSeam                     HexString
    Xfam                       HexString
    // ...
  }
}
```

The most important problem in the reference values is that they are mixing hardware measurements (`MinimumTCB`, `MrSeam`) with software measurements for launch and early boot (`TrustedMeasurement`, `MrTd`).
This mandates a strict relationship between the hardware running the CVMs and what's running inside the CVMs.
Historically, this is explained by software measurements depending on hardware, for example when comparing Milan and Genoa.
If you wanted to allow running additional VM types on the same hardware, you'd need to replicate the entire reference value block.
There's also no way to restrict combinations of policies/software and hardware.

## Requirements

### Expressiveness

1. The manifest clearly separates workload evidence and authorization.
1. The manifest allows authorization based on software measurement values and, optionally, software configuration values.
1. A workload can obtain zero or more authorizations, depending on its evidence.
1. The manifest does not require repetitive listing of config-software-hardware reference value combinations.
1. The manifest can restrict certain workloads to certain hardware.

### Compatibility

1. Backwards compatibility (later versions of v2):
   1. It must be possible to add new kinds of hardware or software reference values (e.g. TPM, DICE, AMD Palermo) without breaking existing parsers.
   1. Newly added fields may not reduce security for validators that don't understand them.
      Those validators will just not accept CVMs using the new attestation kinds.
1. Backwards compatibility (to v1):
   1. It must be possible to convert a v1 manifest to v2 automatically.
   1. There should be a migration path for v1 manifest users to achieve the CVM support v2 is designed for.
      The integration for this in v1 doesn't have to be pretty.
      Analoguous to the new backwards compatibility, it's sufficient that clients ignore fields they don't understand.

### Other

1. JSON serialization of the manifest must be reproducible in Go.
1. There should be a canonical representation of the manifest, and digests should be based on that.
1. The design should accommodate cryptographic algorithm agility for keys referenced in the manifest.

## Proposal

### Structure

In order to mix and match the various concepts, we're organizing the manifest similar to Kubernetes RBAC.
The fundamental idea is to define a list of workload shapes, a list of things workloads can do, and means to tie the two together.
This gives rise to the following manifest layout:

```go
type ManifestV2 struct {
  Version        int
  Grants         map[string]Grant
  Evidence       map[string]Evidence
  Bindings       []Binding
  Authorisations Authorisations
}
```

The following sections are going to discuss the individual fields in more detail.

#### Grants

In the manifest, `Grants` is a mapping of names to `Grant` objects.
The names are used to identify individual grants in bindings.

Grants represent authorisation: what a workload can do after authenticating to the Coordinator or the user.
The grant fields follow the idea of the `Policies` field in manifest v1.
What's new is that a workload is not restricted to a single grant, but can obtain an arbitrary amount of them.
This allows creating groups of workloads for authorisation purposes. <!-- TODO(burgerdev): this is not a stated requirement -->

The grant fields are designed to be purely additive permissions.
This is why multiple grants can be merged without ambiguity.
More fields can be added as needed, provided that they aren't restrictions.

```go
type Grant struct {
  // SANs are added to the mesh certificate.
  SANs []string
  // WorkloadSecretIDs is the set of all secrets this grants access to.
  // It's for use with the transfer API and not compatible with the current initializer-provided secrets.
  WorkloadSecretIDs []string
  // Roles is a set of roles this grant allows to assume (e.g. Coordinator).
  // If a Role is not understood by the Coordinator, it MUST ignore it.
  Roles []string
}
```

#### Evidence

The manifests `Evidence` field assigns names to individual sets of reference values or other validators.
It contains hardware reference values, software reference values, and configurations.
In the future, it could also host validators for runtime measurements or other kinds of workload posture.

It's a flat map to avoid combinatoric explosion caused by combining hardware and software reference values.
`Evidence` objects can refer to others in the map, which allows creating hierarchies or dependencies.

Concrete implementations of validators come from a registry.
The manifest instantiates the validators using the registry, but the actual implementation is private.
That's why the validator parameters are an opaque JSON message for the manifest.
How validators are constructed and used is described in more detail in the [semantics](#semantics) section.

```go
type Evidence struct {
  // Profile is a name (and registry key) for a particular attestation variant.
  Profile string

  // Validator validates its input, possibly using sub-validators.
  Validator json.RawMessage
}
```

#### Bindings

The manifest contains a list of bindings that define prerequisites for grants.
All evidence referenced in one binding must be presented to obtain the grant.
Alternative ways of obtaining a grant are defined by additional binding objects.

```go
type Binding struct {
  // Grant is the name of the grant bound to.
  Grant string
  // RequiredEvidence is a list of evidence required to be eligible for this grant.
  RequiredEvidence []string
}
```

#### Authorisations

The `Authorisations` field defines how users may interact with the Contrast coordinator.
In its initial form, it just contains the workload and seedshare owner keys from the old manifest.
Future versions may include, for example, a seedshare quorum.

Contrary to the old list of encoded public key bytes, the new manifest uses the [JSON Web Keys (JWK)] format.
This format comes with metadata for the keys it references, most importantly the concrete algorithm.
The metadata allows the coordinator to accept signatures from and encrypt secrets to more than one type of key.

```go
type Authorisations struct {
  // WorkloadOwnerKeys are JWKs of use:sig and used to sign manifest transitions.
  WorkloadOwnerKeys []JWK
  // SeedshareOwnerKeys are JWKS of use:enc, from the HPKE family, and used to encrypt the secret seed for backups.
  SeedshareOwnerKeys []JWK
}
type JWK struct {
  Kty string // Key type (AKP for generic public/private pair)
  Use string // sign or encrypt
  Public string // For kty:AKP
}
```

[JSON Web Keys (JWK)]: https://www.rfc-editor.org/info/rfc7517

### Semantics

This section discusses the semantic changes of the new manifest format - that is, its interpretation by the various components.

#### CLI

The CLI is still the lead author of the manifest.
In the first version, it internally stays close to the structures of manifest version 1.
Just before writing the manifest to disk, it converts policies and reference values to the new schema.
It can directly use the [migration](#migration-from-v1) strategy for that.
The v2 equivalents of reference values are discussed there, too.

The CLI keeps injecting placeholders for hardware reference values.
As soon as a config file format is defined, the config should get an entry for a list of hardware reference values.
These will be combined with all software reference values (of the same CPU family).
Adding special purpose hardware reference values is left for post-processing by the user.

The CLI also gets a flag `--manifest-version=(v1|v2)`, and v1 stays supported for a limited amount of time.
This allows creating backwards compatible manifests from current CLIs in a reproducible way.

#### Coordinator

Analoguously, the Coordinator will accept both manifest versions for a limited amount of time.
The version it was `set` with is the canonical one, which is also returned from `verify`.
Internally, however, the Coordinator translates v1 to v2 and constructs validators according to the new scheme.

#### Validators

Validators are constructed from `Evidence` entries by passing their profile and the raw JSON value to the registry.
The registry holds builder definitions registered during program startup, which can create `Validator` instances and request sub-validators from the same registry.
The exact shape is left out of this RFC for clarity.

The primary responsibility of validators is to convert unverified evidence of upper layers into verified claims.
In this model, a nested validator may consider a verified claim of a parent as unverified evidence that itself validates.
That way, validation can start from a `raw` claim that corresponds to unverified evidence sent from the peer.

```go
type Claim struct {
  Type  string
  Value any
}
```

The verified claims are then collected into a claim set.
Claim sets can be queried and extended, but are otherwise opaque to the validator.
Validators create new claim sets for sub-validators with `Sub`, or define their own implementation and collect the childrens claims manually.

```go
type ClaimSet interface {
  // Find claims by type.
  Find(string)   []Claim
  // Extend a claim set with more claims.
  With(...Claim) Claims
  // Create a claim set for a named sub-validator.
  Sub(string)    Claims
}
```

Validators receive a claim set and produce a validation result, alongside an extended claimset with their verified output.
The validation result is a proper struct such that the caller can differentiate between validators that are just unmet and operational failures.
Some validators may require some sort of challenge that needs to be reflected in the evidence.
For example, the `aTLS` nonce or the constructed report data of HTTP API methods, but also an SNP report nonce for combined vTPM/SNP attestation.
The outermost layer always passes a challenge, primarily intended for outer SNP and TDX validators.

```go
type Validator interface {
  Validate(context.Context, Claims, ...Challenge) (Result, Claims, error)
}

type Result {
  Status int
  Reason string
}
```

#### Canonicalization

In the current manifest version, the manifest digest is computed from the JSON bytes as sent by the CLI and received by the Coordinator.
This is inconvenient for a couple of reasons:

1. We are often re-parsing the same manifest in different places.
2. We can't choose a different representation of a manifest (pretty-printed, `json5`, `YAML`) without changing the digest.
3. The Coordinator might deal with a manifest that it does not fully understand.
   <!-- TODO(burgerdev): is this maybe a feature, for migration to a future Coordinator? -->

Instead, we'd like to be able to construct a canonical version from the in-memory struct as well as from other formats that are convertible to JSON.
The `json/v2` package and its `jsontext` companion provide exactly this feature:
the [`jsontext.Value.Canonicalize`] method converts any JSON to its canonical representation, using the standardized [JSON Canonicalization Scheme].
This means that pretty-printed manifests can be passed around and hashed to the correct digest even without access to a Contrast CLI.

[`jsontext.Value.Canonicalize`]: https://pkg.go.dev/encoding/json/jsontext#Value.Canonicalize
[JSON Canonicalization Scheme]: https://www.rfc-editor.org/rfc/rfc8785.html

### Migration from v1

One of the primary motivations for the new manifest is to allow joining workloads to Contrast that are not Kata pods.
This should be possible without updating CLI or SDK, provided that the Coordinator still matches the existing reference values.

With the manifest version handling outlined above ([CLI](#cli), [Coordinator](#coordinator)), users can decide when to upgrade their manifest version and accommodate lagging clients.
But, since the old manifest can't model CVMs without assigned `HOSTDATA`, plain CVMs are still not supported.
This is why we make another change to the old manifest format to accommodate the transition.

```go
type Manifest struct {
  Policies map[HexString]PolicyEntry
  ReferenceValues ReferenceValues
  WorkloadOwnerPubKeys []HexString
  SeedshareOwnerPubKeys []HexString
  MinimumAPIVersion string

  // NEW:

  NoPolicy []struct {
    ReferenceValues
    PolicyEntry
  }
}
```

Workloads matching the `NoPolicy` reference values get mesh certificates without `HOSTDATA` checks.

---

Below sections are not quite ready yet.

### Security considerations

- Hand-crafted bindings may be too permissive. The CLI should come with a manifest linter that identifies such bindings.
- All fields need to get evolution guidance such that future changes don't compromise past validators.

### Performance

- Kubernetes evaluates RBAC rules on the fly, too.
- DoS potential is unchanged
- Quick win: memoize evaluations.
- Future improvement: turn bindings into a decision tree.

## Appendix

### Example structures

See [`assets/016.go`](assets/016.go) and [`assets/016.json`](assets/016.json).

### Alternatives considered

#### No manifest v2

Just use the transition format and keep adding more fields for new use cases.

#### CoRIM

The design is based on list of triples that converge to a fixpoint.
The triples convert evidence into claims, and claims into more claims (if I read it correctly).
The claims still need to be interpreted, so we'd still need a way to express groupings.
Mapping the triples to `go-*-guest` input seems hard.

#### Initializer could ask for grants

That would require every initializer to understand what grants it _could_ get.
If policy changes and a grant is removed, the initializer would need to be reconfigured.
