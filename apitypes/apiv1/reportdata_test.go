// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package apiv1

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestConstructReportDataGolden pins the byte layout of the report data digest.
//
// The digest is baked into attestation reports and reproduced independently by every client,
// so any change here breaks verification against already-deployed Coordinators.
// If this test fails, the change needs a new API version, not a new test value.
func TestConstructReportDataGolden(t *testing.T) {
	nonce := make([]byte, 32)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	transitionDigest := make([]byte, 32)
	for i := range transitionDigest {
		transitionDigest[i] = byte(0xa0 + i)
	}
	state := &CoordinatorState{
		RootCA: []byte("root-ca"),
		MeshCA: []byte("mesh-ca"),
	}

	for name, tc := range map[string]struct {
		got  [ReportDataSize]byte
		want string
	}{
		"legacy, without capabilities digest": {
			got: ConstructReportData(nonce, transitionDigest, state),
			want: "ec25193fbfa21fb46964de80adca8e7d70222ad41e67c77a696e2f188c02a0f2" +
				"0000000000000000000000000000000000000000000000000000000000000000",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, hex.EncodeToString(tc.got[:]))
		})
	}
}

// TestConstructAttestationReportDataGolden pins the byte layout of the report data digest of the versioned endpoint.
//
// The same warning as for [TestConstructReportDataGolden] applies.
func TestConstructAttestationReportDataGolden(t *testing.T) {
	nonce := make([]byte, NonceSize)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	transitionDigest := make([]byte, DigestSize)
	for i := range transitionDigest {
		transitionDigest[i] = byte(0xa0 + i)
	}
	capabilitiesDigest := make([]byte, DigestSize)
	for i := range capabilitiesDigest {
		capabilitiesDigest[i] = byte(0xc0 + i)
	}

	for name, tc := range map[string]struct {
		transitionDigest []byte
		resp             *AttestationResponse
		wantPreimage     [][]byte
		want             string
	}{
		"active": {
			transitionDigest: transitionDigest,
			resp: &AttestationResponse{
				Status:                    StatusActive,
				HPKEPubKey:                []byte("hpke-pub-key"),
				CapabilitiesDigest:        capabilitiesDigest,
				LatestTransitionSignature: []byte("transition-signature"),
				CoordinatorState:          CoordinatorState{RootCA: []byte("root-ca"), MeshCA: []byte("mesh-ca")},
			},
			wantPreimage: [][]byte{
				sum("contrast attest v1"), nonce,
				{0x01},
				transitionDigest, sum("transition-signature"),
				sum("root-ca"), sum("mesh-ca"), sum("hpke-pub-key"), capabilitiesDigest,
			},
			want: "a029eee550262d615f1b2c7667ab3ee16e4cbdf325f755780852e4720419c5d2" +
				"0000000000000000000000000000000000000000000000000000000000000000",
		},
		"stale": {
			resp: &AttestationResponse{
				Status:             StatusStale,
				HPKEPubKey:         []byte("hpke-pub-key"),
				CapabilitiesDigest: capabilitiesDigest,
			},
			wantPreimage: [][]byte{
				sum("contrast attest v1"), nonce,
				{0x02},
				make([]byte, 32), sum(""),
				sum(""), sum(""), sum("hpke-pub-key"), capabilitiesDigest,
			},
			want: "dd0ce156f8c7a13a2c6117482ae20b1528867506b5bd6dfcfebaf412edf5089b" +
				"0000000000000000000000000000000000000000000000000000000000000000",
		},
		"uninitialized": {
			resp: &AttestationResponse{
				Status:             StatusUninitialized,
				HPKEPubKey:         []byte("hpke-pub-key"),
				CapabilitiesDigest: capabilitiesDigest,
			},
			wantPreimage: [][]byte{
				sum("contrast attest v1"), nonce,
				{0x00},
				make([]byte, 32), sum(""),
				sum(""), sum(""), sum("hpke-pub-key"), capabilitiesDigest,
			},
			want: "888c6a914cf59659e896581b0c447e73f76688ff51c88a43948c0d660e99566c" +
				"0000000000000000000000000000000000000000000000000000000000000000",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			got, err := ConstructAttestationReportData(nonce, tc.transitionDigest, tc.resp)
			assert.NoError(err)
			assert.Equal(tc.want, hex.EncodeToString(got[:]))

			wantDigest := sha256.Sum256(bytes.Join(tc.wantPreimage, nil))
			assert.Equal(wantDigest[:], got[:sha256.Size])
		})
	}
}

func TestConstructAttestationReportDataRejectsBadInput(t *testing.T) {
	valid := func() *AttestationResponse {
		return &AttestationResponse{Status: StatusActive, CapabilitiesDigest: make([]byte, DigestSize)}
	}

	for name, tc := range map[string]struct {
		nonce            []byte
		transitionDigest []byte
		mutate           func(*AttestationResponse)
	}{
		"short nonce": {
			nonce:            make([]byte, NonceSize-1),
			transitionDigest: make([]byte, DigestSize),
		},
		"long transition digest": {
			nonce:            make([]byte, NonceSize),
			transitionDigest: make([]byte, DigestSize+1),
		},
		"active without transition digest": {
			nonce: make([]byte, NonceSize),
		},
		"unknown status": {
			nonce:            make([]byte, NonceSize),
			transitionDigest: make([]byte, DigestSize),
			mutate:           func(r *AttestationResponse) { r.Status = "bogus" },
		},
		"no status": {
			nonce:            make([]byte, NonceSize),
			transitionDigest: make([]byte, DigestSize),
			mutate:           func(r *AttestationResponse) { r.Status = "" },
		},
		"no capabilities digest": {
			nonce:            make([]byte, NonceSize),
			transitionDigest: make([]byte, DigestSize),
			mutate:           func(r *AttestationResponse) { r.CapabilitiesDigest = nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			resp := valid()
			if tc.mutate != nil {
				tc.mutate(resp)
			}
			_, err := ConstructAttestationReportData(tc.nonce, tc.transitionDigest, resp)
			assert.Error(t, err)
		})
	}
}

func sum(s string) []byte {
	digest := sha256.Sum256([]byte(s))
	return digest[:]
}

// TestConstructSetManifestReportDataGolden pins the byte layout of the report data digest of the manifest endpoint.
//
// The same warning as for [TestConstructReportDataGolden] applies.
func TestConstructSetManifestReportDataGolden(t *testing.T) {
	nonce := make([]byte, NonceSize)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	transitionDigest := make([]byte, DigestSize)
	for i := range transitionDigest {
		transitionDigest[i] = byte(0xa0 + i)
	}
	capabilitiesDigest := make([]byte, DigestSize)
	for i := range capabilitiesDigest {
		capabilitiesDigest[i] = byte(0xc0 + i)
	}
	state := CoordinatorState{RootCA: []byte("root-ca"), MeshCA: []byte("mesh-ca")}

	for name, tc := range map[string]struct {
		resp         *SetManifestResponse
		wantPreimage [][]byte
		want         string
	}{
		"initial": {
			resp: &SetManifestResponse{SeedSharesDoc: []byte("seed-shares"), CapabilitiesDigest: capabilitiesDigest, CoordinatorState: state},
			wantPreimage: [][]byte{
				sum("contrast manifest v1"), nonce, transitionDigest,
				sum("root-ca"), sum("mesh-ca"), sum("seed-shares"), capabilitiesDigest,
			},
			want: "07b5486bcd4af90c948406ba22dfa0609be8a6bd70efc689fdd72d484ddd5ab8" +
				"0000000000000000000000000000000000000000000000000000000000000000",
		},
		"update": {
			resp: &SetManifestResponse{CapabilitiesDigest: capabilitiesDigest, CoordinatorState: state},
			wantPreimage: [][]byte{
				sum("contrast manifest v1"), nonce, transitionDigest,
				sum("root-ca"), sum("mesh-ca"), sum(""), capabilitiesDigest,
			},
			want: "bbab2b50797112acd2b5edd5cb0a4a0fff9c132f79ba77dd8057ebc36ae3e6d8" +
				"0000000000000000000000000000000000000000000000000000000000000000",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			got, err := ConstructSetManifestReportData(nonce, transitionDigest, tc.resp)
			assert.NoError(err)
			assert.Equal(tc.want, hex.EncodeToString(got[:]))

			wantDigest := sha256.Sum256(bytes.Join(tc.wantPreimage, nil))
			assert.Equal(wantDigest[:], got[:sha256.Size])
		})
	}
}

func TestConstructSetManifestReportDataRejectsBadInput(t *testing.T) {
	for name, tc := range map[string]struct {
		nonce              []byte
		transitionDigest   []byte
		capabilitiesDigest []byte
	}{
		"short nonce": {
			nonce:              make([]byte, NonceSize-1),
			transitionDigest:   make([]byte, DigestSize),
			capabilitiesDigest: make([]byte, DigestSize),
		},
		"long transition digest": {
			nonce:              make([]byte, NonceSize),
			transitionDigest:   make([]byte, DigestSize+1),
			capabilitiesDigest: make([]byte, DigestSize),
		},
		"no transition digest": {
			nonce:              make([]byte, NonceSize),
			capabilitiesDigest: make([]byte, DigestSize),
		},
		"short capabilities digest": {
			nonce:              make([]byte, NonceSize),
			transitionDigest:   make([]byte, DigestSize),
			capabilitiesDigest: make([]byte, DigestSize-1),
		},
		"no capabilities digest": {
			nonce:            make([]byte, NonceSize),
			transitionDigest: make([]byte, DigestSize),
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ConstructSetManifestReportData(tc.nonce, tc.transitionDigest, &SetManifestResponse{CapabilitiesDigest: tc.capabilitiesDigest})
			assert.Error(t, err)
		})
	}
}

// TestConstructRecoverReportDataGolden pins the byte layout of the report data digest of the recover endpoint.
//
// The same warning as for [TestConstructReportDataGolden] applies.
func TestConstructRecoverReportDataGolden(t *testing.T) {
	assert := assert.New(t)

	nonce := make([]byte, NonceSize)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	transitionDigest := make([]byte, DigestSize)
	for i := range transitionDigest {
		transitionDigest[i] = byte(0xa0 + i)
	}
	resp := &RecoverResponse{CoordinatorState: CoordinatorState{RootCA: []byte("root-ca"), MeshCA: []byte("mesh-ca")}}

	got, err := ConstructRecoverReportData(nonce, transitionDigest, resp)
	assert.NoError(err)
	assert.Equal("8dea6cd2e4d38738d8d33b9857c942754140f5a36eb9ec750ddc6e62561a1565"+
		"0000000000000000000000000000000000000000000000000000000000000000", hex.EncodeToString(got[:]))

	wantDigest := sha256.Sum256(bytes.Join([][]byte{
		sum("contrast recover response v1"), nonce, transitionDigest, sum("root-ca"), sum("mesh-ca"),
	}, nil))
	assert.Equal(wantDigest[:], got[:sha256.Size])
}

func TestConstructRecoverReportDataRejectsBadInput(t *testing.T) {
	for name, tc := range map[string]struct {
		nonce            []byte
		transitionDigest []byte
	}{
		"short nonce":             {make([]byte, NonceSize-1), make([]byte, DigestSize)},
		"no transition digest":    {make([]byte, NonceSize), nil},
		"long transition digest":  {make([]byte, NonceSize), make([]byte, DigestSize+1)},
		"short transition digest": {make([]byte, NonceSize), make([]byte, DigestSize-1)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ConstructRecoverReportData(tc.nonce, tc.transitionDigest, &RecoverResponse{})
			assert.Error(t, err)
		})
	}
}

// TestConstructRecoverDigestGolden pins the byte layout of the digest seed share owners sign, and of the HPKE info.
//
// The same warning as for [TestConstructReportDataGolden] applies.
func TestConstructRecoverDigestGolden(t *testing.T) {
	nonce := make([]byte, NonceSize)
	for i := range nonce {
		nonce[i] = byte(i)
	}

	for name, tc := range map[string]struct {
		force byte
		want  string
	}{
		"without force": {force: 0x00, want: "6d1315c2c6f2d397c75dce3d2f3778492a97e3bf3af816271225efd7f15b13f7"},
		"with force":    {force: 0x01, want: "7b9c163d33681ef17d4cd210536c21dcee2ce7f9c65a59eb26c83a9b14a7c7a0"},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			got, err := ConstructRecoverDigest(&RecoverRequest{Nonce: nonce, Ciphertext: []byte("ciphertext"), Force: tc.force == 0x01}, []byte("hpke-pub-key"))
			assert.NoError(err)
			assert.Equal(tc.want, hex.EncodeToString(got[:]))

			wantDigest := sha256.Sum256(bytes.Join([][]byte{
				sum("contrast recover v1"), nonce, sum("hpke-pub-key"), {tc.force}, sum("ciphertext"),
			}, nil))
			assert.Equal(wantDigest, got)
		})
	}

	info, err := RecoverSealInfo(nonce)
	assert.NoError(t, err)
	assert.Equal(t, append(sum("contrast recover seal v1"), nonce...), info)

	_, err = RecoverSealInfo(nonce[1:])
	assert.Error(t, err)
	_, err = ConstructRecoverDigest(&RecoverRequest{Nonce: nonce[1:]}, nil)
	assert.Error(t, err)
}
