// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package snp

import (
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

func TestDecomposeReportTCB(t *testing.T) {
	turinTCB := kds.TCBVersionV1{FmcSpl: 5, BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}
	genoaTCB := kds.TCBVersionV0{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}
	want := reportTCBParts{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}

	testCases := map[string]struct {
		fms uint32
		raw uint64
	}{
		"Turin":                 {fms: 0x00b00f20, raw: turinTCB.Uint64()},
		"Turin dense":           {fms: 0x00b10f10, raw: turinTCB.Uint64()},
		"Genoa":                 {fms: 0x00a10f10, raw: genoaTCB.Uint64()},
		"Milan":                 {fms: 0x00a00f10, raw: genoaTCB.Uint64()},
		"no CPUID (v2 report)":  {fms: 0, raw: genoaTCB.Uint64()},
		"unknown product (Zen)": {fms: 0x00800f10, raw: genoaTCB.Uint64()},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			report := &sevsnp.Report{Cpuid1EaxFms: tc.fms}
			require.Equal(t, want, decomposeReportTCB(report, tc.raw))
		})
	}
}
