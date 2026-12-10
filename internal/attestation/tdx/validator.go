// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package tdx

import (
	"bytes"
	"context"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"

	"github.com/edgelesssys/contrast/internal/atls/validators"
	"github.com/edgelesssys/contrast/internal/attestation"
	"github.com/edgelesssys/contrast/internal/attestation/tdx/quote"
	"github.com/edgelesssys/contrast/internal/oid"
	"github.com/edgelesssys/go-tdx-guest/pcs"
	"github.com/edgelesssys/go-tdx-guest/proto/tdx"
	"github.com/edgelesssys/go-tdx-guest/validate"
	"github.com/edgelesssys/go-tdx-guest/verify"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Validator validates attestation statements.
type Validator struct {
	verifyOpts      *verify.Options
	validateOptsGen validateOptsGenerator
	allowedPIIDs    [][]byte
	reportSetter    attestation.ReportSetter
	logger          *slog.Logger
	name            string
}

type validateOptsGenerator interface {
	TDXValidateOpts(report *tdx.QuoteV4) (*validate.Options, error)
}

// StaticValidateOptsGenerator returns validate.Options generator that returns
// static validation options.
type StaticValidateOptsGenerator struct {
	Opts *validate.Options
}

// TDXValidateOpts return the TDX validation options.
func (v *StaticValidateOptsGenerator) TDXValidateOpts(_ *tdx.QuoteV4) (*validate.Options, error) {
	return v.Opts, nil
}

// RTMR0ValidateOptsGenerator accepts multiple RTMR0 values.
type RTMR0ValidateOptsGenerator struct {
	Opts          *validate.Options
	AllowedRtmr0s [][]byte
}

// TDXValidateOpts returns validation options for an allowed RTMR0 value.
func (v *RTMR0ValidateOptsGenerator) TDXValidateOpts(report *tdx.QuoteV4) (*validate.Options, error) {
	rtmrs := report.GetTdQuoteBody().GetRtmrs()
	if len(rtmrs) == 0 {
		return nil, fmt.Errorf("attestation has no RTMRs")
	}
	if !slices.ContainsFunc(v.AllowedRtmr0s, func(allowed []byte) bool {
		return bytes.Equal(rtmrs[0], allowed)
	}) {
		return nil, fmt.Errorf("RTMR[0] %x is not trusted", rtmrs[0])
	}
	if len(v.Opts.TdQuoteBodyOptions.Rtmrs) == 0 {
		return nil, fmt.Errorf("validation options have no RTMRs")
	}

	opts := *v.Opts
	opts.TdQuoteBodyOptions.Rtmrs = slices.Clone(v.Opts.TdQuoteBodyOptions.Rtmrs)
	opts.TdQuoteBodyOptions.Rtmrs[0] = nil
	return &opts, nil
}

// NewValidator returns a new Validator.
func NewValidator(VerifyOpts *verify.Options, optsGen validateOptsGenerator, allowedPIIDs [][]byte, log *slog.Logger, name string) *Validator {
	return &Validator{
		verifyOpts:      VerifyOpts,
		validateOptsGen: optsGen,
		allowedPIIDs:    allowedPIIDs,
		logger:          log,
		name:            name,
	}
}

// NewValidatorWithReportSetter returns a new Validator with a report setter.
func NewValidatorWithReportSetter(verifyOpts *verify.Options, optsGen validateOptsGenerator, allowedPIIDs [][]byte, log *slog.Logger, reportSetter attestation.ReportSetter, name string) *Validator {
	v := NewValidator(verifyOpts, optsGen, allowedPIIDs, log, name)
	v.reportSetter = reportSetter
	return v
}

// Validate a TDX attestation.
func (v *Validator) Validate(ctx context.Context, id asn1.ObjectIdentifier, attDocRaw []byte, reportData []byte) (err error) {
	if !oid.RawTDXReport.Equal(id) {
		return validators.ErrOIDNotSupported
	}
	v.logger.Info("Validate called", "name", v.name, "report-data", hex.EncodeToString(reportData))
	defer func() {
		if err != nil {
			v.logger.Debug("Validate failed", "name", v.name, "report-data", hex.EncodeToString(reportData), "error", err)
		} else {
			v.logger.Info("Validate succeeded", "name", v.name, "report-data", hex.EncodeToString(reportData))
		}
	}()

	// Parse the attestation document.

	quotev4 := &tdx.QuoteV4{}
	if err := proto.Unmarshal(attDocRaw, quotev4); err != nil {
		return fmt.Errorf("unmarshaling attestation: %w", err)
	}
	v.logger.Debug("Quote decoded", "quote", protojson.MarshalOptions{Multiline: false}.Format(quotev4))

	// Verify the report signature.

	verifyOpts := *v.verifyOpts

	if len(quotev4.ExtraBytes) > 0 {
		extensions, err := quote.GetExtensions(quotev4)
		switch {
		case err != nil:
			v.logger.Warn("error getting collateral from cert", "error", err)
		case extensions.Collateral == nil:
			v.logger.Debug("quote extensions contain no collateral")
		default:
			v.logger.Debug("extracted collateral from cert", "collateral", extensions.Collateral)
			collateral, err := extensions.Collateral.ToTDXGuest()
			if err != nil {
				v.logger.Warn("error converting collateral, falling back to PCS", "error", err)
			} else {
				verifyOpts.Collateral = collateral
			}
		}
	}

	if err := verify.TdxQuoteContext(ctx, quotev4, &verifyOpts); err != nil {
		return fmt.Errorf("verifying report signature: %w", err)
	}
	v.logger.Info("Successfully verified report signature")

	// Build the validation options.

	validateOpts, err := v.validateOptsGen.TDXValidateOpts(quotev4)
	if err != nil {
		return fmt.Errorf("generating validation options: %w", err)
	}
	validateOpts.TdQuoteBodyOptions.ReportData = reportData

	// XFAM carries host-CPU-dependent feature bits. QEMU 11 enables CET (XFAM bits 11/12) on hosts whose CPU supports it.
	// go-tdx-guest only offers exact-match XFAM, so we compare it ourselves while ignoring the CET bits.
	// Ignoring CET accepts hosts that opt into the extra hardening without rejecting those that don't.
	if refXfam := validateOpts.TdQuoteBodyOptions.Xfam; refXfam != nil {
		if err := validateXfamIgnoringCET(quotev4.GetTdQuoteBody().GetXfam(), refXfam); err != nil {
			return fmt.Errorf("validating xfam: %w", err)
		}
		validateOpts.TdQuoteBodyOptions.Xfam = nil
	}

	// Validate the report data.

	if err := validate.TdxQuote(quotev4, validateOpts); err != nil {
		return fmt.Errorf("validating report data: %w", err)
	}

	//
	// Additional checks.
	//

	// Check for allowed PIIDs.
	if len(v.allowedPIIDs) != 0 {
		piid, err := getPIID(quotev4)
		if err != nil {
			return fmt.Errorf("reading PIID from quote: %w", err)
		}
		if !slices.ContainsFunc(v.allowedPIIDs, func(id []byte) bool {
			return bytes.Equal(id, piid)
		}) {
			return fmt.Errorf("PIID %x not in allowed PIIDs", piid)
		}
	}

	if v.reportSetter != nil {
		report := &Report{Quote: quotev4}
		v.reportSetter.SetReport(report)
	}
	return nil
}

// String returns the name as identifier of the validator.
func (v *Validator) String() string {
	return v.name
}

// Report wraps a TDX quote to implement attestation.Report.
type Report struct {
	Quote *tdx.QuoteV4
}

// HostData allows extracting MRCONFIGID for manifest validation.
func (t Report) HostData() []byte {
	return t.Quote.TdQuoteBody.MrConfigId[:32]
}

// ClaimsToCertExtension converts the TDX quote claims to an X.509 certificate extension.
func (t Report) ClaimsToCertExtension() ([]pkix.Extension, error) {
	return claimsToCertExtension(t.Quote)
}

// xfamCETMask covers the CET XFAM bits CET_U (bit 11) and CET_S (bit 12).
// Whether they are set depends on host CPU support.
// Source: Intel SDM Vol. 1 Sec. 13.1, https://www.intel.com/content/www/us/en/developer/articles/technical/intel-sdm.html
const xfamCETMask = uint64(1)<<11 | uint64(1)<<12

// validateXfamIgnoringCET compares the quote's XFAM against the reference XFAM, but ignoring the CET bits.
func validateXfamIgnoringCET(quoteXfam, refXfam []byte) error {
	const xfamSize = 8
	if len(quoteXfam) != xfamSize {
		return fmt.Errorf("quote XFAM has length %d, want %d", len(quoteXfam), xfamSize)
	}
	if len(refXfam) != xfamSize {
		return fmt.Errorf("reference XFAM has length %d, want %d", len(refXfam), xfamSize)
	}
	got := binary.LittleEndian.Uint64(quoteXfam) &^ xfamCETMask
	want := binary.LittleEndian.Uint64(refXfam) &^ xfamCETMask
	if got != want {
		return fmt.Errorf("XFAM mismatch: got %x, want %x (ignoring CET bits)", quoteXfam, refXfam)
	}
	return nil
}

// getPIID extracts the PIID from the PCK certificate inside a TDX quote.
func getPIID(quotev4 *tdx.QuoteV4) ([]byte, error) {
	pck, err := quote.GetPCKCertificate(quotev4)
	if err != nil {
		return nil, fmt.Errorf("extracting PCK certificate: %w", err)
	}
	extensions, err := pcs.PckCertificateExtensions(pck)
	if err != nil {
		return nil, fmt.Errorf("extracting PCK certificate extensions: %w", err)
	}

	piid, err := hex.DecodeString(extensions.PIID)
	if err != nil {
		return nil, fmt.Errorf("decoding PIID from extension: %w", err)
	}

	const piidLen = 16
	if len(piid) != piidLen {
		return nil, fmt.Errorf("unexpected PIID length of %d, want %d", len(piid), piidLen)
	}

	return piid, nil
}
