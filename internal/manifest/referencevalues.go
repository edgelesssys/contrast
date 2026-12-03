// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package manifest

import (
	"bytes"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/edgelesssys/go-sev-guest/abi"
	"github.com/edgelesssys/go-sev-guest/kds"
	"github.com/edgelesssys/go-sev-guest/verify/trust"
	jsonpatch "github.com/evanphx/json-patch/v5"
)

// embeddedReferenceValuesJSON contains the embedded reference values in JSON format.
//
//go:embed assets/reference-values.json
var embeddedReferenceValuesJSON []byte

// EmbeddedReferenceValues is a map of runtime handler names to a list of reference values
// for the runtime handler, as embedded in the binary.
type EmbeddedReferenceValues map[string]EmbeddedRuntimeReferenceValues

// EmbeddedRuntimeReferenceValues includes build-time metadata used during generation.
type EmbeddedRuntimeReferenceValues struct {
	ReferenceValues
	RTMR0ByVCPU map[int]HexString `json:"rtmr0ByVCPU,omitempty"`
}

// GetEmbeddedReferenceValues returns the reference values embedded in the binary.
func GetEmbeddedReferenceValues() (EmbeddedReferenceValues, error) {
	decoder := json.NewDecoder(bytes.NewReader(embeddedReferenceValuesJSON))
	decoder.DisallowUnknownFields()
	var mapping EmbeddedReferenceValues
	if err := decoder.Decode(&mapping); err != nil {
		return nil, fmt.Errorf("unmarshal embedded reference values mapping: %w", err)
	}
	return mapping, nil
}

// ForPlatform returns the reference values for the given platform.
func (e *EmbeddedReferenceValues) ForPlatform(platform platforms.Platform) (*ReferenceValues, error) {
	for handler, referenceValues := range *e {
		p, err := PlatformFromHandler(handler)
		if err != nil {
			return nil, fmt.Errorf("invalid handler name: %w", err)
		}

		if p == platform {
			return &referenceValues.ReferenceValues, nil
		}
	}

	return nil, fmt.Errorf("no embedded reference values found for platform: %s", platform)
}

// ReferenceValues contains the workload-independent reference values for each TEE type.
type ReferenceValues struct {
	// SNP holds the reference values for SNP.
	SNP []SNPReferenceValues `json:"snp,omitempty"`
	// SNPTurin holds SNP reference values for Turin only.
	// Clients before v1.28 reject manifests with Turin in SNP, but ignore this field.
	SNPTurin []SNPReferenceValues `json:"snpTurin,omitempty"`
	// TDX holds the reference values for TDX.
	TDX []TDXReferenceValues `json:"tdx,omitempty"`
}

// AllSNP returns the reference values of SNP and SNPTurin.
func (r ReferenceValues) AllSNP() []SNPReferenceValues {
	return slices.Concat(r.SNP, r.SNPTurin)
}

// MoveTurinToSNPTurin moves all Turin reference values from SNP to SNPTurin.
func (r *ReferenceValues) MoveTurinToSNPTurin() {
	var snp []SNPReferenceValues
	for _, v := range r.SNP {
		if v.ProductName == Turin {
			r.SNPTurin = append(r.SNPTurin, v)
		} else {
			snp = append(snp, v)
		}
	}
	r.SNP = snp
}

// Validate checks the validity of all fields in the reference values.
func (r ReferenceValues) Validate() error {
	var errs []error
	validateSNP := func(field string, values []SNPReferenceValues) {
		for i, v := range values {
			var ve *ValidationError
			err := v.Validate()
			if errors.As(err, &ve) && ve.OnlyExpectedMissingReferenceValues() {
				errs = append(errs, ExpectedMissingReferenceValueError{Err: fmt.Errorf("%s[%d]", field, i)})
			} else if err != nil {
				errs = append(errs, newValidationError(fmt.Sprintf("%s[%d]", field, i), err))
			}
		}
	}
	validateSNP("snp", r.SNP)
	validateSNP("snpTurin", r.SNPTurin)
	for i, v := range r.SNPTurin {
		if v.ProductName != Turin {
			errs = append(errs, newValidationError(fmt.Sprintf("snpTurin[%d]", i), fmt.Errorf("product name must be %s, got %s", Turin, v.ProductName)))
		}
	}
	for i, v := range r.TDX {
		var ve *ValidationError
		err := v.Validate()
		if errors.As(err, &ve) && ve.OnlyExpectedMissingReferenceValues() {
			errs = append(errs, ExpectedMissingReferenceValueError{Err: fmt.Errorf("tdx[%d]", i)})
		} else if err != nil {
			errs = append(errs, newValidationError(fmt.Sprintf("tdx[%d]", i), err))
		}
	}

	if len(r.SNP)+len(r.SNPTurin)+len(r.TDX) == 0 {
		errs = append(errs, fmt.Errorf("reference values in manifest cannot be empty. Is the chosen platform supported?"))
	}

	return errors.Join(errs...)
}

// PurgeEmpty modifies r in-place to remove empty/not-filled-in reference values.
// Emptyness is decided by checking if validation only returns ExpectedMissingReferenceValueError errors.
func (r *ReferenceValues) PurgeEmpty() {
	purgeSNP := func(values []SNPReferenceValues) []SNPReferenceValues {
		snp := []SNPReferenceValues{}
		for _, v := range values {
			var ve *ValidationError
			err := v.Validate()
			if errors.As(err, &ve) && ve.OnlyExpectedMissingReferenceValues() {
				continue
			}
			snp = append(snp, v)
		}
		return snp
	}
	r.SNP = purgeSNP(r.SNP)
	r.SNPTurin = purgeSNP(r.SNPTurin)

	tdx := []TDXReferenceValues{}
	for _, v := range r.TDX {
		var ve *ValidationError
		err := v.Validate()
		if errors.As(err, &ve) && ve.OnlyExpectedMissingReferenceValues() {
			continue
		}
		tdx = append(tdx, v)
	}
	r.TDX = tdx
}

// ReferenceValuePatches is a slice of json-patch patchsets.
type ReferenceValuePatches []json.RawMessage

// PatchesFromFiles takes a slice of file paths and returns a patchset.
func PatchesFromFiles(files []string) (ReferenceValuePatches, error) {
	if len(files) == 0 {
		return nil, nil
	}

	patches := ReferenceValuePatches{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("failed to read file %s: %w", file, err)
		}
		var p ReferenceValuePatches
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("failed to unmarshal JSON in file %s: %w", file, err)
		}
		patches = append(patches, p...)
	}
	return patches, nil
}

// Patch applies each patch in the given ReferenceValuePatches to r.
// Patches rooted at /snp or /tdx apply to r; all others apply to each reference value.
// The json-patches can contain "test"-ops, most commonly for the Platform and/or ProductName.
// If application of a patch fails due to one of the "test"-ops failing, we interpret this
// as the patch not being intended for the ReferenceValues under consideration.
func (r *ReferenceValues) Patch(patches ReferenceValuePatches) error {
	applyPatch := func(refVals any, patch jsonpatch.Patch) error {
		refValBytes, err := json.Marshal(refVals)
		if err != nil {
			return fmt.Errorf("marshaling reference values for patching: %w", err)
		}
		modifiedrefValBytes, err := patch.Apply(refValBytes)
		if errors.Is(err, jsonpatch.ErrTestFailed) {
			// The patch was not meant for these refVals.
			return nil
		} else if err != nil {
			return fmt.Errorf("applying specs patch to reference values: %w", err)
		}
		if err := json.Unmarshal(modifiedrefValBytes, refVals); err != nil {
			return fmt.Errorf("unmarshaling patched reference values: %w", err)
		}
		return nil
	}

	for i, refValPatch := range patches {
		patch, err := jsonpatch.DecodePatch(refValPatch)
		if err != nil {
			return fmt.Errorf("decoding specs patch[%d]: %w", i, err)
		}

		applyToCollection := false
		for j, operation := range patch {
			path, err := operation.Path()
			if err != nil {
				return fmt.Errorf("decoding specs patch[%d] operation[%d] path: %w", i, j, err)
			}
			if path == "/snp" || strings.HasPrefix(path, "/snp/") ||
				path == "/snpTurin" || strings.HasPrefix(path, "/snpTurin/") ||
				path == "/tdx" || strings.HasPrefix(path, "/tdx/") {
				applyToCollection = true
				break
			}
		}
		if applyToCollection {
			if err := applyPatch(r, patch); err != nil {
				return fmt.Errorf("applying patch[%d] to reference values: %w", i, err)
			}
			continue
		}

		for j := range r.SNP {
			if err := applyPatch(&r.SNP[j], patch); err != nil {
				return fmt.Errorf("applying patch[%d] to SNP reference values: %w", i, err)
			}
		}

		for j := range r.SNPTurin {
			if err := applyPatch(&r.SNPTurin[j], patch); err != nil {
				return fmt.Errorf("applying patch[%d] to SNP Turin reference values: %w", i, err)
			}
		}

		for j := range r.TDX {
			if err := applyPatch(&r.TDX[j], patch); err != nil {
				return fmt.Errorf("applying patch[%d] to TDX reference values: %w", i, err)
			}
		}
	}
	return nil
}

// SNPReferenceValues contains reference values for SEV-SNP.
type SNPReferenceValues struct {
	Platform    string
	ProductName ProductName
	// TrustedMeasurement is the launch measurement for a single vCPU.
	// At verify time the CLI derives measurements for vCPU counts 2–220 on
	// the fly using ExtendSNPLaunchDigest together with APEIP.
	TrustedMeasurement HexString
	// APEIP is the SEV-ES AP reset EIP read from the OVMF footer table.
	// It is required to reconstruct per-vCPU-count launch measurements.
	// Optional: when absent, TrustedMeasurement is treated as an exact match
	// (backwards compatibility with manifests generated before this field existed).
	APEIP                   HexString
	MinimumTCB              SNPTCB
	GuestPolicy             abi.SnpPolicy
	PlatformInfo            abi.SnpPlatformInfo
	MinimumMitigationVector uint64
	AllowedChipIDs          []HexString
}

// Validate checks the validity of all fields in the AKS reference values.
func (r SNPReferenceValues) Validate() error {
	if p, err := platforms.FromString(r.Platform); err == nil && platforms.IsInsecure(p) {
		return nil
	}
	var minTCBErrs []error
	if r.MinimumTCB.BootloaderVersion == nil {
		minTCBErrs = append(minTCBErrs, newValidationError("BootloaderVersion", ExpectedMissingReferenceValueError{Err: errors.New("field cannot be empty")}))
	}
	if r.MinimumTCB.TEEVersion == nil {
		minTCBErrs = append(minTCBErrs, newValidationError("TEEVersion", ExpectedMissingReferenceValueError{Err: errors.New("field cannot be empty")}))
	}
	if r.MinimumTCB.SNPVersion == nil {
		minTCBErrs = append(minTCBErrs, newValidationError("SNPVersion", ExpectedMissingReferenceValueError{Err: errors.New("field cannot be empty")}))
	}
	if r.MinimumTCB.MicrocodeVersion == nil {
		minTCBErrs = append(minTCBErrs, newValidationError("MicrocodeVersion", ExpectedMissingReferenceValueError{Err: errors.New("field cannot be empty")}))
	}
	// Only Turin's TCB layout has an FMC component.
	switch {
	case r.ProductName == Turin && r.MinimumTCB.FMCVersion == nil:
		minTCBErrs = append(minTCBErrs, newValidationError("FMCVersion", ExpectedMissingReferenceValueError{Err: errors.New("field cannot be empty")}))
	case r.ProductName != Turin && r.MinimumTCB.FMCVersion != nil:
		minTCBErrs = append(minTCBErrs, newValidationError("FMCVersion", fmt.Errorf("field is only valid for product %s", Turin)))
	}
	errs := []error{newValidationError("MinimumTCB", minTCBErrs...)}

	switch r.ProductName {
	case Milan, Genoa, Turin:
		// These are valid. We don't need to report an error.
	default:
		errs = append(errs, newValidationError("ProductName", fmt.Errorf("unknown product name: %s", r.ProductName)))
	}

	if r.TrustedMeasurement == "" {
		errs = append(errs, newValidationError("TrustedMeasurement", fmt.Errorf("field cannot be empty")))
	} else {
		if err := validateHexString(r.TrustedMeasurement, abi.MeasurementSize); err != nil {
			errs = append(errs, newValidationError("TrustedMeasurement", err))
		}
	}
	if r.APEIP != "" {
		if err := validateHexString(r.APEIP, 4); err != nil {
			errs = append(errs, newValidationError("APEIP", err))
		}
	}

	// GuestPolicy is intentionally not validated here: it is user-configurable.
	// Validation occurs during generate.

	for i, chipID := range r.AllowedChipIDs {
		if err := validateHexString(chipID, abi.ChipIDSize); err != nil {
			errs = append(errs, newValidationError(fmt.Sprintf("AllowedChipIDs[%d]", i), err))
		}
	}

	return errors.Join(errs...)
}

// SNPTCB represents a set of SEV-SNP TCB values.
type SNPTCB struct {
	BootloaderVersion *SVN
	TEEVersion        *SVN
	SNPVersion        *SVN
	MicrocodeVersion  *SVN
	// FMCVersion is the minimum FMC SVN. It only exists in the TCB layout of Turin and later.
	FMCVersion *SVN `json:",omitempty"`
}

// KDSTCB returns the TCB in the layout used by the given product line.
// It must only be called on validated reference values.
func (t SNPTCB) KDSTCB(productName ProductName) kds.TCBVersion {
	if productName == Turin {
		return kds.TCBVersionV1{
			FmcSpl:   t.FMCVersion.UInt8(),
			BlSpl:    t.BootloaderVersion.UInt8(),
			TeeSpl:   t.TEEVersion.UInt8(),
			SnpSpl:   t.SNPVersion.UInt8(),
			UcodeSpl: t.MicrocodeVersion.UInt8(),
		}
	}
	return kds.TCBVersionV0{
		BlSpl:    t.BootloaderVersion.UInt8(),
		TeeSpl:   t.TEEVersion.UInt8(),
		SnpSpl:   t.SNPVersion.UInt8(),
		UcodeSpl: t.MicrocodeVersion.UInt8(),
	}
}

// ProductName is the name mentioned in the VCEK/ASK/ARK.
type ProductName string

const (
	// Milan is the product name for 3rd generation EPYC CPUs.
	Milan ProductName = "Milan"
	// Genoa is the product name for 4th generation EPYC CPUs.
	Genoa ProductName = "Genoa"
	// Turin is the product name for 5th generation EPYC CPUs.
	Turin ProductName = "Turin"
)

var (
	// source: https://kdsintf.amd.com/vcek/v1/Milan/cert_chain
	//go:embed Milan.pem
	askArkMilanVcekBytes []byte
	// source: https://kdsintf.amd.com/vcek/v1/Genoa/cert_chain
	//go:embed Genoa.pem
	askArkGenoaVcekBytes []byte
	// source: https://kdsintf.amd.com/vcek/v1/Turin/cert_chain
	//go:embed Turin.pem
	askArkTurinVcekBytes []byte
)

func amdTrustedRootCerts(productName ProductName) (map[string][]*trust.AMDRootCerts, error) {
	trustedRoots := make(map[string][]*trust.AMDRootCerts)

	switch productName {
	case Milan:
		milanCerts := trust.AMDRootCertsProduct("Milan")
		if err := milanCerts.FromKDSCertBytes(askArkMilanVcekBytes); err != nil {
			panic(fmt.Errorf("failed to parse cert: %w", err))
		}
		trustedRoots["Milan"] = []*trust.AMDRootCerts{milanCerts}
	case Genoa:
		genoaCerts := trust.AMDRootCertsProduct("Genoa")
		if err := genoaCerts.FromKDSCertBytes(askArkGenoaVcekBytes); err != nil {
			panic(fmt.Errorf("failed to parse cert: %w", err))
		}
		trustedRoots["Genoa"] = []*trust.AMDRootCerts{genoaCerts}
	case Turin:
		turinCerts := trust.AMDRootCertsProduct("Turin")
		if err := turinCerts.FromKDSCertBytes(askArkTurinVcekBytes); err != nil {
			panic(fmt.Errorf("failed to parse cert: %w", err))
		}
		trustedRoots["Turin"] = []*trust.AMDRootCerts{turinCerts}
	default:
		return nil, fmt.Errorf("unknown product name: %s", productName)
	}

	return trustedRoots, nil
}

// TDXReferenceValues contains reference values for TDX.
type TDXReferenceValues struct {
	Platform                   string
	MinTCBEvaluationDataNumber int
	MrTd                       HexString
	MrSeam                     HexString
	Rtmrs                      [4]HexString
	Rtmr0Alternatives          []HexString `json:",omitempty"`
	Xfam                       HexString
	AllowedPIIDs               []HexString
	MemoryIntegrity            bool
	SMTDisabled                bool
	StaticPlatform             bool
}

// Validate checks the validity of all fields in the bare metal TDX reference values.
func (r TDXReferenceValues) Validate() error {
	if p, err := platforms.FromString(r.Platform); err == nil && platforms.IsInsecure(p) {
		return nil
	}
	var errs []error
	if err := validateHexString(r.MrTd, 48); err != nil {
		errs = append(errs, newValidationError("MrTd", err))
	}
	if err := validateHexString(r.MrSeam, 48); err != nil {
		errs = append(errs, newValidationError("MrSeam", ExpectedMissingReferenceValueError{Err: err}))
	}
	if err := validateHexString(r.Xfam, 8); err != nil {
		errs = append(errs, newValidationError("Xfam", err))
	}
	for i, rtmr := range r.Rtmrs {
		if err := validateHexString(rtmr, 48); err != nil {
			errs = append(errs, newValidationError(fmt.Sprintf("RTMR[%d]", i+1), err))
		}
	}
	seenRtmr0s := map[HexString]struct{}{r.Rtmrs[0]: {}}
	for i, rtmr0 := range r.Rtmr0Alternatives {
		if err := validateHexString(rtmr0, 48); err != nil {
			errs = append(errs, newValidationError(fmt.Sprintf("Rtmr0Alternatives[%d]", i), err))
		}
		if _, ok := seenRtmr0s[rtmr0]; ok {
			errs = append(errs, newValidationError(fmt.Sprintf("Rtmr0Alternatives[%d]", i), errors.New("duplicate RTMR0")))
		}
		seenRtmr0s[rtmr0] = struct{}{}
	}
	return errors.Join(errs...)
}

// The QE Vendor ID used by Intel.
var intelQeVendorID = []byte{0x93, 0x9a, 0x72, 0x33, 0xf7, 0x9c, 0x4c, 0xa9, 0x94, 0x0a, 0x0d, 0xb3, 0x95, 0x7f, 0x06, 0x07}

// SVN is a SNP secure version number.
type SVN uint8

// UInt8 returns the uint8 value of the SVN.
func (s *SVN) UInt8() uint8 {
	return uint8(*s)
}

// MarshalJSON marshals the SVN to JSON.
func (s SVN) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Itoa(int(s))), nil
}

// UnmarshalJSON unmarshals the SVN from a JSON.
func (s *SVN) UnmarshalJSON(data []byte) error {
	var value float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}

	if value < 0 || value > 255 { // Ensure the value fits into uint8 range
		return fmt.Errorf("value out of range for uint8")
	}

	*s = SVN(value)
	return nil
}

// Even though the vendored file has "SGX" in its name, it is the general "Provisioning Certificate for ECDSA Attestation"
// from Intel and used for both SGX *and* TDX.
//
// See https://api.portal.trustedservices.intel.com/content/documentation.html#pcs for more information.
//
// File Source: https://certificates.trustedservices.intel.com/Intel_SGX_Provisioning_Certification_RootCA.pem
//
//go:embed Intel_SGX_Provisioning_Certification_RootCA.pem
var tdxRootCert []byte

func tdxTrustedRootCerts() (*x509.CertPool, error) {
	rootCerts := x509.NewCertPool()
	if ok := rootCerts.AppendCertsFromPEM(tdxRootCert); !ok {
		return nil, fmt.Errorf("failed to append root certificate")
	}
	return rootCerts, nil
}
