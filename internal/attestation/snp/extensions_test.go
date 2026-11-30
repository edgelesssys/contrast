// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package snp

import (
	"encoding/asn1"
	"testing"

	"github.com/edgelesssys/go-sev-guest/kds"
	"github.com/edgelesssys/go-sev-guest/proto/sevsnp"
	"github.com/stretchr/testify/require"
)

func TestClaimsToCertExtension(t *testing.T) {
	require := require.New(t)
	report := &sevsnp.Report{
		Policy: 0x00000000000f0000,
	}
	exts, err := claimsToCertExtension(report)
	require.NoError(err)

	// Check that no OIDs are used multiple times
	oidSet := make(map[string]struct{})
	for _, ext := range exts {
		oid := ext.Id.String()
		_, ok := oidSet[oid]
		require.False(ok, "OID %s used multiple times", oid)
		oidSet[oid] = struct{}{}
	}
}

func TestClaimsToCertExtensionFmcSpl(t *testing.T) {
	fmcOIDs := []string{
		currentTCBPartsFmcSplOID.String(), reportedTCBPartsFmcSplOID.String(),
		committedTCBPartsFmcSplOID.String(), launchTCBPartsFmcSplOID.String(),
	}
	turinTCB := kds.TCBVersionV1{FmcSpl: 5, BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}.Uint64()
	genoaTCB := kds.TCBVersionV0{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}.Uint64()

	testCases := map[string]struct {
		fms     uint32
		tcb     uint64
		wantFmc bool
	}{
		"Turin": {fms: 0x00b00f20, tcb: turinTCB, wantFmc: true},
		"Genoa": {fms: 0x00a10f10, tcb: genoaTCB, wantFmc: false},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			report := &sevsnp.Report{
				Policy:       0x00000000000f0000,
				Cpuid1EaxFms: tc.fms,
				CurrentTcb:   tc.tcb,
				ReportedTcb:  tc.tcb,
				CommittedTcb: tc.tcb,
				LaunchTcb:    tc.tcb,
			}
			exts, err := claimsToCertExtension(report)
			require.NoError(err)

			found := map[string][]byte{}
			for _, ext := range exts {
				found[ext.Id.String()] = ext.Value
			}
			for _, oid := range fmcOIDs {
				value, ok := found[oid]
				require.Equal(tc.wantFmc, ok, "FMC SPL extension %s", oid)
				if tc.wantFmc {
					var fmc int
					_, err := asn1.Unmarshal(value, &fmc)
					require.NoError(err)
					require.Equal(5, fmc)
				}
			}
		})
	}
}

func TestDecomposeReportTCB(t *testing.T) {
	turinTCB := kds.TCBVersionV1{FmcSpl: 5, BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}
	genoaTCB := kds.TCBVersionV0{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}
	v0Want := reportTCBParts{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}
	v1Want := reportTCBParts{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4, FmcSpl: 5, HasFmcSpl: true}

	testCases := map[string]struct {
		fms  uint32
		raw  uint64
		want reportTCBParts
	}{
		"Turin":                 {fms: 0x00b00f20, raw: turinTCB.Uint64(), want: v1Want},
		"Turin dense":           {fms: 0x00b10f10, raw: turinTCB.Uint64(), want: v1Want},
		"Genoa":                 {fms: 0x00a10f10, raw: genoaTCB.Uint64(), want: v0Want},
		"Milan":                 {fms: 0x00a00f10, raw: genoaTCB.Uint64(), want: v0Want},
		"no CPUID (v2 report)":  {fms: 0, raw: genoaTCB.Uint64(), want: v0Want},
		"unknown product (Zen)": {fms: 0x00800f10, raw: genoaTCB.Uint64(), want: v0Want},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			report := &sevsnp.Report{Cpuid1EaxFms: tc.fms}
			require.Equal(t, tc.want, decomposeReportTCB(report, tc.raw))
		})
	}
}
