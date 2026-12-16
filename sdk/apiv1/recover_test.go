// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build contrast_unstable_api

package apiv1

import (
	"crypto/hpke"
	"encoding/asn1"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/atls/validators"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/testkeys"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
	"github.com/edgelesssys/contrast/sdk/internal/httpapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecover(t *testing.T) {
	seedShareOwnerKey := testkeys.RSA(t)
	seed := make([]byte, apitypesv1.RecoverSeedSize)
	salt := make([]byte, apitypesv1.RecoverSaltSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	for i := range salt {
		salt[i] = byte(0x80 + i)
	}
	withMinAPIVersion := func(version string) []byte {
		var m map[string]any
		require.NoError(t, json.Unmarshal(testManifest, &m))
		m["MinimumAPIVersion"] = version
		out, err := json.Marshal(m)
		require.NoError(t, err)
		return out
	}

	for name, tc := range map[string]struct {
		req               *RecoverRequest
		minimumAPIVersion string
		negotiated        *apitypes.CapabilitiesResponse
		// status is what the Coordinator attests, stale by default.
		status apitypesv1.Status
		// recoveredManifest is the manifest the Coordinator recovers to, testManifest by default.
		recoveredManifest []byte
		// tamper modifies the Coordinator's response after it was attested.
		tamper      func(*apitypesv1.RecoverResponse)
		apiErr      *apitypes.APIError
		validateErr error
		// validateErrFrom is the validation that starts failing with validateErr, the first by default.
		validateErrFrom int

		wantErr          string
		wantErrIs        error
		wantErrCode      apitypes.ErrorCode
		wantAttestations int
		wantRecoverSent  bool
		wantValidations  int
	}{
		"success": {
			req:              &RecoverRequest{Manifest: testManifest},
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  2,
		},
		"success with force": {
			req:              &RecoverRequest{Manifest: testManifest, Force: true},
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  2,
		},
		"recovers to a manifest pinning v1": {
			req:               &RecoverRequest{Manifest: testManifest},
			recoveredManifest: withMinAPIVersion(Version),
			wantAttestations:  1,
			wantRecoverSent:   true,
			wantValidations:   2,
		},
		"recovers to a manifest pinning a newer version": {
			req:               &RecoverRequest{Manifest: testManifest},
			recoveredManifest: withMinAPIVersion("v2"),
			wantErrIs:         apiversion.ErrMinimumUnmet,
			wantAttestations:  1,
			wantRecoverSent:   true,
			wantValidations:   2,
		},
		"coordinator is active": {
			req:              &RecoverRequest{Manifest: testManifest},
			status:           apitypesv1.StatusActive,
			wantErrIs:        ErrCoordinatorNotStale,
			wantAttestations: 1,
		},
		"coordinator is uninitialized": {
			req:              &RecoverRequest{Manifest: testManifest},
			status:           apitypesv1.StatusUninitialized,
			wantErrIs:        ErrCoordinatorUninitialized,
			wantAttestations: 1,
		},
		"failed attestation validation": {
			req:              &RecoverRequest{Manifest: testManifest},
			validateErr:      assert.AnError,
			wantErr:          assert.AnError.Error(),
			wantAttestations: 1,
			wantValidations:  1,
		},
		"failed response validation": {
			req:              &RecoverRequest{Manifest: testManifest},
			validateErr:      assert.AnError,
			validateErrFrom:  2,
			wantErr:          assert.AnError.Error(),
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  2,
		},
		"coordinator lost the key": {
			req: &RecoverRequest{Manifest: testManifest},
			apiErr: &apitypes.APIError{
				StatusCode: http.StatusPreconditionFailed,
				Code:       apitypes.ErrorCodeNoPendingKey,
				Err:        "no pending key",
			},
			wantErr:          "no pending key",
			wantErrCode:      apitypes.ErrorCodeNoPendingKey,
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  1,
		},
		"coordinator reports no manifests": {
			req:              &RecoverRequest{Manifest: testManifest},
			tamper:           func(r *apitypesv1.RecoverResponse) { r.Manifests = nil },
			wantErr:          "does not include manifests",
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  1,
		},
		"coordinator reports a policy missing": {
			req:              &RecoverRequest{Manifest: testManifest},
			tamper:           func(r *apitypesv1.RecoverResponse) { r.Policies = nil },
			wantErr:          "missing",
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  2,
		},
		"manifest pins a newer API version": {
			req:       &RecoverRequest{Manifest: withMinAPIVersion("v2")},
			wantErrIs: apiversion.ErrMinimumUnmet,
		},
		"client pins a newer API version": {
			req:               &RecoverRequest{Manifest: testManifest},
			minimumAPIVersion: "v2",
			wantErrIs:         apiversion.ErrMinimumUnmet,
		},
		"negotiated with the attested capabilities": {
			req:              &RecoverRequest{Manifest: testManifest},
			negotiated:       &apitypes.CapabilitiesResponse{APIVersions: []string{Version}},
			wantAttestations: 1,
			wantRecoverSent:  true,
			wantValidations:  2,
		},
		"negotiated with forged capabilities": {
			req:              &RecoverRequest{Manifest: testManifest},
			negotiated:       &apitypes.CapabilitiesResponse{APIVersions: []string{"v0"}},
			wantErrIs:        apiversion.ErrDowngrade,
			wantAttestations: 1,
			wantValidations:  1,
		},
		"invalid manifest": {
			req:     &RecoverRequest{Manifest: []byte("{")},
			wantErr: "unmarshalling manifest",
		},
		"bad seed length": {
			req:     &RecoverRequest{Manifest: testManifest, Seed: []byte{1}},
			wantErr: "bad seed length",
		},
		"bad salt length": {
			req:     &RecoverRequest{Manifest: testManifest, Salt: []byte{1}},
			wantErr: "bad salt length",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			if tc.req.Seed == nil {
				tc.req.Seed = seed
			}
			if tc.req.Salt == nil {
				tc.req.Salt = salt
			}
			tc.req.SeedshareOwnerKey = seedShareOwnerKey
			if tc.status == "" {
				tc.status = apitypesv1.StatusStale
			}
			if tc.recoveredManifest == nil {
				tc.recoveredManifest = testManifest
			}
			hpkeKey, err := hpke.MLKEM768X25519().GenerateKey()
			require.NoError(err)

			coordinator := &fakeRecoverCoordinator{
				status:            tc.status,
				hpkeKey:           hpkeKey,
				recoveredManifest: tc.recoveredManifest,
				tamper:            tc.tamper,
				apiErr:            tc.apiErr,
			}
			srv := httptest.NewServer(coordinator)
			t.Cleanup(srv.Close)

			validator := &stubValidator{err: tc.validateErr, errFrom: tc.validateErrFrom}
			api := New(Config{
				HTTP: &httpapi.Client{HTTPClient: srv.Client(), BaseURL: srv.URL},
				Validator: func(m *manifest.Manifest) (validators.Validator, error) {
					// The reference values must come from the manifest of the request.
					var want manifest.Manifest
					require.NoError(json.Unmarshal(tc.req.Manifest, &want))
					assert.Equal(&want, m)
					return validator, nil
				},
				MinimumAPIVersion:      func() string { return tc.minimumAPIVersion },
				NegotiatedCapabilities: func() *apitypes.CapabilitiesResponse { return tc.negotiated },
			})

			result, err := api.Recover(t.Context(), tc.req)
			assert.Equal(tc.wantAttestations, coordinator.attestations, "attestations")
			assert.Equal(tc.wantRecoverSent, coordinator.gotRequest != nil, "recover request sent")
			assert.Equal(tc.wantValidations, validator.calls, "validations")
			if tc.wantErr != "" || tc.wantErrIs != nil {
				require.Error(err)
				assert.ErrorContains(err, tc.wantErr)
				if tc.wantErrIs != nil {
					assert.ErrorIs(err, tc.wantErrIs)
				}
				if tc.wantErrCode != "" {
					var apiErr *apitypes.APIError
					require.ErrorAs(err, &apiErr)
					assert.Equal(tc.wantErrCode, apiErr.Code)
				}
				assert.Nil(result)
				return
			}
			require.NoError(err)

			// The request must be bound to the exchange, and carry what the Coordinator needs to authorize and open it.
			got := coordinator.gotRequest
			assert.Equal(coordinator.attestedNonce, got.Nonce)
			assert.Equal(tc.req.Force, got.Force)
			digest, err := apitypesv1.ConstructRecoverDigest(got, hpkeKey.PublicKey().Bytes())
			require.NoError(err)
			assert.NoError(manifest.VerifySeedshareOwnerSignature(&seedShareOwnerKey.PublicKey, digest[:], got.Signature))
			assert.Equal(append(append([]byte{}, seed...), salt...), coordinator.gotPlaintext)

			transitionDigest := history.BuildTransitionChain([][]byte{tc.recoveredManifest})[0].Digest()
			assert.Equal([][]byte{tc.recoveredManifest}, result.Manifests)
			assert.Equal(transitionDigest[:], result.LatestTransitionHash)
			assert.Equal([]byte("root-ca"), result.RootCA)
			assert.Equal([]byte("mesh-ca"), result.MeshCA)

			// Both reports must be bound to the same nonce.
			attestationReportData, err := apitypesv1.ConstructAttestationReportData(coordinator.attestedNonce, nil, coordinator.sentAttestation)
			require.NoError(err)
			assert.Equal(attestationReportData[:], validator.allReportData[0])
			wantReportData, err := apitypesv1.ConstructRecoverReportData(coordinator.attestedNonce, transitionDigest[:], coordinator.sentResponse)
			require.NoError(err)
			assert.Equal(wantReportData[:], validator.allReportData[1])
		})
	}
}

// fakeRecoverCoordinator serves the attestation and recover endpoints of a Coordinator awaiting recovery.
type fakeRecoverCoordinator struct {
	status            apitypesv1.Status
	hpkeKey           hpke.PrivateKey
	recoveredManifest []byte
	tamper            func(*apitypesv1.RecoverResponse)
	apiErr            *apitypes.APIError

	attestations    int
	attestedNonce   []byte
	sentAttestation *apitypesv1.AttestationResponse
	gotRequest      *apitypesv1.RecoverRequest
	gotPlaintext    []byte
	sentResponse    *apitypesv1.RecoverResponse
}

func (f *fakeRecoverCoordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == apitypesv1.AttestPath && r.Method == apitypesv1.AttestMethod:
		var req apitypesv1.AttestationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.attestations++
		f.attestedNonce = req.Nonce
		f.sentAttestation = &apitypesv1.AttestationResponse{
			Status:             f.status,
			AttestationType:    asn1.ObjectIdentifier{1, 2, 3},
			RawAttestationDoc:  []byte("attestation"),
			CapabilitiesDigest: fakeCapabilitiesDigest[:],
			HPKEPubKey:         f.hpkeKey.PublicKey().Bytes(),
		}
		if err := json.NewEncoder(w).Encode(f.sentAttestation); err != nil {
			panic(err)
		}
	case r.URL.Path == apitypesv1.RecoverPath && r.Method == apitypesv1.RecoverMethod:
		var req apitypesv1.RecoverRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.gotRequest = &req

		if f.apiErr != nil {
			w.WriteHeader(f.apiErr.StatusCode)
			if err := json.NewEncoder(w).Encode(f.apiErr); err != nil {
				panic(err)
			}
			return
		}

		info, err := apitypesv1.RecoverSealInfo(req.Nonce)
		if err != nil {
			panic(err)
		}
		f.gotPlaintext, err = hpke.Open(f.hpkeKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, req.Ciphertext)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		f.sentResponse = &apitypesv1.RecoverResponse{
			AttestationType:   asn1.ObjectIdentifier{1, 2, 3},
			RawAttestationDoc: []byte("attestation"),
			CoordinatorState: apitypesv1.CoordinatorState{
				Manifests: [][]byte{f.recoveredManifest},
				Policies:  [][]byte{testPolicy},
				RootCA:    []byte("root-ca"),
				MeshCA:    []byte("mesh-ca"),
			},
		}
		if f.tamper != nil {
			f.tamper(f.sentResponse)
		}
		if err := json.NewEncoder(w).Encode(f.sentResponse); err != nil {
			panic(err)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
