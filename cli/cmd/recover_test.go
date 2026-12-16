// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package cmd

import (
	"crypto"
	"crypto/hpke"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"syscall"
	"testing"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/oid"
	"github.com/edgelesssys/contrast/internal/testkeys"
	"github.com/edgelesssys/contrast/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecoverHTTP(t *testing.T) {
	key := testkeys.RSA(t)
	seed := make([]byte, apitypesv1.RecoverSeedSize)
	salt := make([]byte, apitypesv1.RecoverSaltSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	for i := range salt {
		salt[i] = byte(0x80 + i)
	}
	policy := []byte("policy")
	policyHash := history.Digest(policy)
	manifestBytes := []byte(fmt.Sprintf(`{"Policies":{"%x":{"SANs":["coordinator"],"WorkloadSecretID":"coordinator","Role":"coordinator"}},"ReferenceValues":{"snp":[{"Platform":"Metal-QEMU-Insecure"}]}}`, policyHash))

	for name, tc := range map[string]struct {
		// loseKeys is the number of requests the Coordinator answers as if it had lost the key of the exchange.
		loseKeys int

		wantRecoverRequests int
	}{
		"recovers": {
			wantRecoverRequests: 1,
		},
		"repeats the exchange after the Coordinator lost the key": {
			loseKeys:            1,
			wantRecoverRequests: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			coordinator := &fakeRecoverCoordinator{t: t, policy: policy, loseKeys: tc.loseKeys, ownerKey: &key.PublicKey}
			srv := httptest.NewServer(coordinator)
			t.Cleanup(srv.Close)

			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			err := recoverHTTP(t.Context(), io.Discard, &httpRecoverRequest{
				baseURL:           srv.URL,
				minimumAPIVersion: apitypesv1.Version,
				manifest:          manifestBytes,
				seed:              seed,
				salt:              salt,
				seedShareOwnerKey: key,
			}, slog.New(slog.DiscardHandler))
			require.NoError(err)

			require.Len(coordinator.recoverRequests, tc.wantRecoverRequests)
			// Repeating the exchange must start over with a new nonce, as the Coordinator bound its key to the old one.
			nonces := map[string]bool{}
			for _, req := range coordinator.recoverRequests {
				nonces[string(req.Nonce)] = true
			}
			assert.Len(nonces, tc.wantRecoverRequests)
			assert.Equal(append(append([]byte{}, seed...), salt...), coordinator.gotPlaintext)
		})
	}
}

func TestIsRetriableRecoverError(t *testing.T) {
	assert.True(t, isRetriableRecoverError(fmt.Errorf("recovering: %w", &url.Error{Op: "Post", URL: "https://coordinator", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}})))
	assert.True(t, isRetriableRecoverError(fmt.Errorf("recovering: %w", &apitypes.APIError{StatusCode: http.StatusPreconditionFailed, Code: apitypes.ErrorCodeNoPendingKey})))
	assert.True(t, isRetriableRecoverError(&apitypes.APIError{StatusCode: http.StatusServiceUnavailable}))
	// The Coordinator may have processed the request, so repeating it could find the Coordinator recovered already.
	assert.False(t, isRetriableRecoverError(&apitypes.APIError{StatusCode: http.StatusGatewayTimeout}))
	assert.False(t, isRetriableRecoverError(&apitypes.APIError{StatusCode: http.StatusBadGateway}))
	assert.False(t, isRetriableRecoverError(&url.Error{Op: "Post", URL: "https://coordinator", Err: io.EOF}))
	assert.False(t, isRetriableRecoverError(fmt.Errorf("recovering: %w", sdk.ErrResponseInterrupted)))
	assert.False(t, isRetriableRecoverError(&apitypes.APIError{StatusCode: http.StatusInternalServerError, Code: apitypes.ErrorCodeInternal}))
	assert.False(t, isRetriableRecoverError(&apitypes.APIError{StatusCode: http.StatusForbidden, Code: apitypes.ErrorCodeInvalidSignature}))
	assert.False(t, isRetriableRecoverError(&apitypes.APIError{StatusCode: http.StatusPreconditionFailed, Code: apitypes.ErrorCodeAlreadyRecovered}))
}

// fakeRecoverCoordinator is a Coordinator of an insecure platform that awaits recovery, and recovers to the manifest of the policy it's given.
type fakeRecoverCoordinator struct {
	t      *testing.T
	policy []byte
	// loseKeys is the number of requests to recover the Coordinator answers as if it had lost the key of the exchange.
	loseKeys int
	ownerKey *rsa.PublicKey

	hpkeKeys        map[string]hpke.PrivateKey
	recoverRequests []*apitypesv1.RecoverRequest
	gotPlaintext    []byte
}

func (f *fakeRecoverCoordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	capabilities := apitypes.CapabilitiesResponse{APIVersions: []string{apitypesv1.Version}}
	capabilitiesDigest := capabilities.Digest()
	policyHash := history.Digest(f.policy)
	switch r.URL.Path {
	case apitypes.CapabilitiesPath:
		assert.NoError(f.t, json.NewEncoder(w).Encode(capabilities))
	case apitypesv1.AttestPath:
		var req apitypesv1.AttestationRequest
		if !assert.NoError(f.t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		hpkeKey, err := hpke.MLKEM768X25519().GenerateKey()
		if !assert.NoError(f.t, err) {
			return
		}
		if f.hpkeKeys == nil {
			f.hpkeKeys = map[string]hpke.PrivateKey{}
		}
		f.hpkeKeys[string(req.Nonce)] = hpkeKey
		resp := apitypesv1.AttestationResponse{
			Status:             apitypesv1.StatusStale,
			AttestationType:    oid.RawInsecureReport,
			CapabilitiesDigest: capabilitiesDigest[:],
			HPKEPubKey:         hpkeKey.PublicKey().Bytes(),
		}
		reportData, err := apitypesv1.ConstructAttestationReportData(req.Nonce, nil, &resp)
		if !assert.NoError(f.t, err) {
			return
		}
		resp.RawAttestationDoc, err = insecureReport(reportData[:], policyHash[:])
		if !assert.NoError(f.t, err) {
			return
		}
		assert.NoError(f.t, json.NewEncoder(w).Encode(resp))
	case apitypesv1.RecoverPath:
		var req apitypesv1.RecoverRequest
		if !assert.NoError(f.t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		f.recoverRequests = append(f.recoverRequests, &req)
		hpkeKey, ok := f.hpkeKeys[string(req.Nonce)]
		if !ok || f.loseKeys > 0 {
			f.loseKeys--
			apiErr := apitypes.APIError{StatusCode: http.StatusPreconditionFailed, Code: apitypes.ErrorCodeNoPendingKey}
			w.WriteHeader(apiErr.StatusCode)
			assert.NoError(f.t, json.NewEncoder(w).Encode(apiErr))
			return
		}
		delete(f.hpkeKeys, string(req.Nonce))

		digest, err := apitypesv1.ConstructRecoverDigest(&req, hpkeKey.PublicKey().Bytes())
		if !assert.NoError(f.t, err) {
			return
		}
		if !assert.NoError(f.t, rsa.VerifyPSS(f.ownerKey, crypto.SHA256, digest[:], req.Signature, &rsa.PSSOptions{SaltLength: 32})) {
			return
		}
		info, err := apitypesv1.RecoverSealInfo(req.Nonce)
		if !assert.NoError(f.t, err) {
			return
		}
		f.gotPlaintext, err = hpke.Open(hpkeKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, req.Ciphertext)
		if !assert.NoError(f.t, err) {
			return
		}

		resp := apitypesv1.RecoverResponse{
			AttestationType: oid.RawInsecureReport,
			CoordinatorState: apitypesv1.CoordinatorState{
				Manifests: [][]byte{[]byte(fmt.Sprintf(`{"Policies":{"%x":{"SANs":["coordinator"],"WorkloadSecretID":"coordinator","Role":"coordinator"}},"ReferenceValues":{"snp":[{"Platform":"Metal-QEMU-Insecure"}]}}`, policyHash))},
				Policies:  [][]byte{f.policy},
				RootCA:    []byte("root-ca"),
				MeshCA:    []byte("mesh-ca"),
			},
		}
		transition := history.BuildTransitionChain(resp.Manifests)[0].Digest()
		reportData, err := apitypesv1.ConstructRecoverReportData(req.Nonce, transition[:], &resp)
		if !assert.NoError(f.t, err) {
			return
		}
		resp.RawAttestationDoc, err = insecureReport(reportData[:], policyHash[:])
		if !assert.NoError(f.t, err) {
			return
		}
		assert.NoError(f.t, json.NewEncoder(w).Encode(resp))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// insecureReport returns an insecure attestation document of the Coordinator policy with the given hash, binding reportData.
func insecureReport(reportData, policyHash []byte) ([]byte, error) {
	return json.Marshal(struct {
		ReportData []byte `json:"reportData"`
		HostData   []byte `json:"hostData"`
	}{ReportData: reportData, HostData: policyHash})
}
