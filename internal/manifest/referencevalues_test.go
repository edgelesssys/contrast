// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package manifest

import (
	"encoding/json"
	"testing"

	"github.com/edgelesssys/contrast/internal/platforms"
	"github.com/edgelesssys/go-sev-guest/kds"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedVCPUMapping(t *testing.T) {
	var embedded EmbeddedReferenceValues
	err := json.Unmarshal([]byte(`{"contrast-cc-metal-qemu-tdx-test":{"tdx":[{"Rtmrs":["01","11","22","33"]}],"rtmr0ByVCPU":{"1":"01","100":"64"}}}`), &embedded)
	require.NoError(t, err)
	require.Equal(t, HexString("64"), embedded["contrast-cc-metal-qemu-tdx-test"].RTMR0ByVCPU[100])
	values, err := embedded.ForPlatform(platforms.MetalQEMUTDX)
	require.NoError(t, err)
	encoded, err := json.Marshal(values)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "rtmr0ByVCPU")
}

func TestTrustedRoots(t *testing.T) {
	roots, err := amdTrustedRootCerts(Milan)
	assert.NoError(t, err)
	assert.Contains(t, roots, "Milan")
	assert.NotContains(t, roots, "Genoa")

	roots, err = amdTrustedRootCerts(Genoa)
	assert.NoError(t, err)
	assert.NotContains(t, roots, "Milan")
	assert.Contains(t, roots, "Genoa")

	roots, err = amdTrustedRootCerts(Turin)
	assert.NoError(t, err)
	assert.Contains(t, roots, "Turin")
	assert.Len(t, roots, 1)
}

func TestSNPTCBKDSTCB(t *testing.T) {
	tcb := SNPTCB{
		BootloaderVersion: new(SVN(1)),
		TEEVersion:        new(SVN(2)),
		SNPVersion:        new(SVN(3)),
		MicrocodeVersion:  new(SVN(4)),
		FMCVersion:        new(SVN(5)),
	}

	assert.Equal(t, kds.TCBVersionV0{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}, tcb.KDSTCB(Milan))
	assert.Equal(t, kds.TCBVersionV0{BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}, tcb.KDSTCB(Genoa))
	assert.Equal(t, kds.TCBVersionV1{FmcSpl: 5, BlSpl: 1, TeeSpl: 2, SnpSpl: 3, UcodeSpl: 4}, tcb.KDSTCB(Turin))
}

func TestSNPTCBJSONOmitsFMC(t *testing.T) {
	// Manifests without FMC must serialize as before, so that their hashes do not change.
	encoded, err := json.Marshal(SNPTCB{BootloaderVersion: new(SVN(1))})
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "FMCVersion")
}

func TestSVN(t *testing.T) {
	testCases := []struct {
		enc     string
		dec     SVN
		wantErr bool
	}{
		{enc: "0", dec: 0},
		{enc: "1", dec: 1},
		{enc: "255", dec: 255},
		{enc: "256", dec: 0, wantErr: true},
		{enc: "-1", dec: 0, wantErr: true},
	}

	t.Run("MarshalJSON", func(t *testing.T) {
		for _, tc := range testCases {
			if tc.wantErr {
				continue
			}
			t.Run(tc.enc, func(t *testing.T) {
				assert := assert.New(t)
				enc, err := json.Marshal(tc.dec)
				assert.NoError(err)
				assert.Equal(tc.enc, string(enc))
			})
		}
	})

	t.Run("UnmarshalJSON", func(t *testing.T) {
		for _, tc := range testCases {
			t.Run(tc.enc, func(t *testing.T) {
				assert := assert.New(t)
				var dec SVN
				err := json.Unmarshal([]byte(tc.enc), &dec)
				if tc.wantErr {
					assert.Error(err)
					return
				}
				assert.NoError(err)
				assert.Equal(tc.dec, dec)
			})
		}
	})
}

func TestPatchReferenceValuesCollection(t *testing.T) {
	patches := ReferenceValuePatches{
		json.RawMessage(`[
  {"op":"test","path":"/Platform","value":"Metal-QEMU-TDX-GPU"},
  {"op":"replace","path":"/MrSeam","value":"new"}
]`),
		json.RawMessage(`[
  {"op":"test","path":"/Platform","value":"Metal-QEMU-TDX"},
  {"op":"replace","path":"/MrSeam","value":"new"}
]`),
		json.RawMessage(`[
  {"op":"test","path":"/tdx/0/MrSeam","value":"new"},
  {"op":"replace","path":"/tdx/0/MrSeam","value":"old"},
  {"op":"copy","from":"/tdx/0","path":"/tdx/-"},
  {"op":"replace","path":"/tdx/0/MrSeam","value":"new"}
]`),
		json.RawMessage(`[
  {"op":"test","path":"/tdx/1/MrSeam","value":"new"},
  {"op":"replace","path":"/tdx/1/MrSeam","value":"old"},
  {"op":"copy","from":"/tdx/1","path":"/tdx/-"},
  {"op":"replace","path":"/tdx/1/MrSeam","value":"new"}
]`),
	}

	gpuOld := TDXReferenceValues{Platform: "Metal-QEMU-TDX-GPU", MrSeam: "old", AllowedPIIDs: []HexString{"b200", "b300"}}
	gpuNew := gpuOld
	gpuNew.MrSeam = "new"
	tdxOld := TDXReferenceValues{Platform: "Metal-QEMU-TDX", MrSeam: "old", AllowedPIIDs: []HexString{"b200", "b300"}}
	tdxNew := tdxOld
	tdxNew.MrSeam = "new"

	testCases := map[string]struct {
		input []TDXReferenceValues
		want  []TDXReferenceValues
	}{
		"single runtime class": {
			input: []TDXReferenceValues{gpuOld},
			want:  []TDXReferenceValues{gpuNew, gpuOld},
		},
		"multiple runtime classes": {
			input: []TDXReferenceValues{gpuOld, tdxOld},
			want:  []TDXReferenceValues{gpuNew, tdxNew, gpuOld, tdxOld},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			referenceValues := ReferenceValues{TDX: tc.input}
			assert.NoError(t, referenceValues.Patch(patches))
			assert.Equal(t, tc.want, referenceValues.TDX)
		})
	}
}
