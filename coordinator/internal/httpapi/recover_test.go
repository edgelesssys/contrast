// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/rsa"
	"encoding/asn1"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/coordinator/internal/stateguard"
	userapiserver "github.com/edgelesssys/contrast/coordinator/internal/userapi"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/history/aferostore"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/testkeys"
	"github.com/edgelesssys/contrast/internal/userapi"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecoverHandler recovers a restarted Coordinator through the handler backed by the actual UserAPI and state
// guard, following the exchange clients make, and checks that clients can reproduce the report data from the response.
func TestRecoverHandler(t *testing.T) {
	ownerKey := testkeys.RSA(t)
	otherKey := testkeys.New[rsa.PrivateKey](t, testkeys.RSA2048Keys[1])

	for name, tc := range map[string]struct {
		// signer defaults to the seed share owner.
		signer *rsa.PrivateKey
		// force is the Force flag of the request, signedForce the one that was signed.
		force, signedForce bool
		// sealNonce defaults to the nonce of the exchange. It's what the ciphertext is bound to.
		sealNonce []byte
		// plaintextSize defaults to the size of a seed and salt.
		plaintextSize int
		// skipAttest sends the request without a preceding attestation.
		skipAttest bool
		// recovered recovers the Coordinator in a first exchange, so that it doesn't await recovery anymore.
		recovered bool

		wantHTTPStatus int
		wantCode       apitypes.ErrorCode
	}{
		"success": {
			wantHTTPStatus: http.StatusOK,
		},
		"success with force": {
			force:          true,
			signedForce:    true,
			wantHTTPStatus: http.StatusOK,
		},
		"force added after signing": {
			force:          true,
			wantHTTPStatus: http.StatusForbidden,
			wantCode:       apitypes.ErrorCodeInvalidSignature,
		},
		"signed by another key": {
			signer:         otherKey,
			wantHTTPStatus: http.StatusForbidden,
			wantCode:       apitypes.ErrorCodeInvalidSignature,
		},
		"ciphertext bound to another exchange": {
			sealNonce:      bytes.Repeat([]byte{9}, apitypesv1.NonceSize),
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       apitypes.ErrorCodeInvalidArgument,
		},
		"plaintext of the wrong size": {
			plaintextSize:  apitypesv1.RecoverSeedSize + apitypesv1.RecoverSaltSize + 1,
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       apitypes.ErrorCodeInvalidArgument,
		},
		"without attestation": {
			skipAttest:     true,
			wantHTTPStatus: http.StatusPreconditionFailed,
			wantCode:       apitypes.ErrorCodeNoPendingKey,
		},
		"already recovered": {
			recovered:      true,
			wantHTTPStatus: http.StatusPreconditionFailed,
			wantCode:       apitypes.ErrorCodeAlreadyRecovered,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			// The manifest pins v1, which recovery must admit while the Coordinator awaits recovery.
			m, err := json.Marshal(&manifest.Manifest{
				MinimumAPIVersion:     apitypesv1.Version,
				SeedshareOwnerPubKeys: []manifest.HexString{manifest.MarshalSeedShareOwnerKey(&ownerKey.PublicKey)},
			})
			require.NoError(err)

			hist := history.NewWithStore(slog.Default(), aferostore.New(&afero.Afero{Fs: afero.NewMemMapFs()}))
			newCoordinator := func() (*httptest.Server, *stubIssuer, *stateguard.Guard) {
				guard := stateguard.New(hist, prometheus.NewRegistry(), slog.Default())
				issuer := &stubIssuer{oid: asn1.ObjectIdentifier{1, 2, 3}}
				srv := httptest.NewServer(NewMux(issuer, guard, userapiserver.New(slog.Default(), guard, stubDiscovery{})))
				t.Cleanup(srv.Close)
				return srv, issuer, guard
			}

			srv, _, _ := newCoordinator()
			res := postSetManifest(t, srv, &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: m, PreviousTransitionHash: make([]byte, history.HashSize)})
			require.Equal(http.StatusOK, res.StatusCode)
			var setResp apitypesv1.SetManifestResponse
			require.NoError(json.NewDecoder(res.Body).Decode(&setResp))
			res.Body.Close()
			var doc userapi.SeedShareDocument
			require.NoError(json.Unmarshal(setResp.SeedSharesDoc, &doc))
			seed, err := manifest.DecryptSeedShare(ownerKey, doc.SeedShares[0])
			require.NoError(err)

			// Simulate a restarted Coordinator.
			srv, issuer, guard := newCoordinator()
			_, err = guard.GetState(t.Context())
			require.ErrorIs(err, stateguard.ErrStaleState)
			// Attestation must work although the manifest pins v1, so that clients can obtain the HPKE key.
			require.Equal(apitypesv1.StatusStale, attest(t, srv, bytes.Repeat([]byte{3}, apitypesv1.NonceSize)).Status)

			exchange := func(nonce []byte) *http.Response {
				var hpkePubKey []byte
				if !tc.skipAttest {
					hpkePubKey = attest(t, srv, nonce).HPKEPubKey
				}
				plaintext := append(append([]byte{}, seed...), doc.Salt...)
				if tc.plaintextSize != 0 {
					plaintext = append(plaintext, make([]byte, tc.plaintextSize-len(plaintext))...)
				}
				sealNonce := nonce
				if tc.sealNonce != nil {
					sealNonce = tc.sealNonce
				}
				info, err := apitypesv1.RecoverSealInfo(sealNonce)
				require.NoError(err)
				req := &apitypesv1.RecoverRequest{Nonce: nonce, Force: tc.force}
				if tc.skipAttest {
					req.Ciphertext = []byte("ciphertext")
				} else {
					pub, err := hpke.MLKEM768X25519().NewPublicKey(hpkePubKey)
					require.NoError(err)
					req.Ciphertext, err = hpke.Seal(pub, hpke.HKDFSHA256(), hpke.AES256GCM(), info, plaintext)
					require.NoError(err)
				}
				signer := ownerKey
				if tc.signer != nil {
					signer = tc.signer
				}
				digest, err := apitypesv1.ConstructRecoverDigest(&apitypesv1.RecoverRequest{Nonce: nonce, Ciphertext: req.Ciphertext, Force: tc.signedForce}, hpkePubKey)
				require.NoError(err)
				req.Signature, err = manifest.SignSeedshareOwnerDigest(signer, digest[:])
				require.NoError(err)
				return postRecover(t, srv, req)
			}

			if tc.recovered {
				res := exchange(bytes.Repeat([]byte{2}, apitypesv1.NonceSize))
				require.Equal(http.StatusOK, res.StatusCode)
				res.Body.Close()
			}
			res = exchange(nonce)
			defer res.Body.Close()
			require.Equal(tc.wantHTTPStatus, res.StatusCode)

			if tc.wantHTTPStatus != http.StatusOK {
				var apiErr apitypes.APIError
				require.NoError(json.NewDecoder(res.Body).Decode(&apiErr))
				require.Equal(tc.wantCode, apiErr.Code)
				if !tc.recovered {
					_, err = guard.GetState(t.Context())
					require.ErrorIs(err, stateguard.ErrStaleState)
				}
				return
			}

			var resp apitypesv1.RecoverResponse
			require.NoError(json.NewDecoder(res.Body).Decode(&resp))
			require.Equal(issuer.oid, resp.AttestationType)
			require.NotEmpty(resp.RawAttestationDoc)
			require.Equal([][]byte{m}, resp.Manifests)
			require.NotEmpty(resp.RootCA)
			require.NotEmpty(resp.MeshCA)

			// The transition clients compute from the manifest history is the one the report data covers.
			transitions := history.BuildTransitionChain(resp.Manifests)
			transitionDigest := transitions[len(transitions)-1].Digest()
			wantReportData, err := apitypesv1.ConstructRecoverReportData(nonce, transitionDigest[:], &resp)
			require.NoError(err)
			require.Equal(wantReportData, issuer.gotReportData)

			state, err := guard.GetState(t.Context())
			require.NoError(err)
			require.Equal(transitionDigest, state.LatestTransition().TransitionHash)
		})
	}
}

// TestRecoverHandlerErrors checks the handling of failures that the actual UserAPI can't be made to produce easily.
func TestRecoverHandlerErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		recoverer   *stubRecoverer
		issuer      *stubIssuer
		guard       *stubGuard
		method      string
		contentType string
		nonce       []byte

		wantHTTPStatus int
		wantCode       apitypes.ErrorCode
	}{
		"wrong HTTP method": {
			method:         http.MethodGet,
			wantHTTPStatus: http.StatusMethodNotAllowed,
			wantCode:       apitypes.ErrorCodeInvalidArgument,
		},
		"wrong Content-Type": {
			contentType:    "text/plain",
			wantHTTPStatus: http.StatusUnsupportedMediaType,
			wantCode:       apitypes.ErrorCodeInvalidArgument,
		},
		"invalid nonce length": {
			nonce:          []byte{1, 2, 3},
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       apitypes.ErrorCodeInvalidArgument,
		},
		"API version too old": {
			recoverer:      &stubRecoverer{err: fmt.Errorf("%w: the manifest requires at least API version v2", userapiserver.ErrAPIVersionTooOld)},
			wantHTTPStatus: http.StatusNotAcceptable,
			wantCode:       apitypes.ErrorCodeAPIVersionTooOld,
		},
		"history unavailable": {
			guard:          &stubGuard{getHistoryErr: assert.AnError},
			wantHTTPStatus: http.StatusInternalServerError,
			wantCode:       apitypes.ErrorCodeInternal,
		},
		"unable to get attestation": {
			issuer:         &stubIssuer{issueErr: assert.AnError},
			wantHTTPStatus: http.StatusInternalServerError,
			wantCode:       apitypes.ErrorCodeInternal,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			if tc.guard == nil {
				tc.guard = &stubGuard{}
			}
			tc.guard.ca = newTestCA(t)
			if tc.recoverer == nil {
				state, err := tc.guard.GetState(t.Context())
				require.NoError(err)
				tc.recoverer = &stubRecoverer{state: state}
			}
			if tc.issuer == nil {
				tc.issuer = &stubIssuer{oid: asn1.ObjectIdentifier{1, 2, 3}}
			}
			pendingKeys := NewPendingKeys()
			hpkeKey, err := hpke.MLKEM768X25519().GenerateKey()
			require.NoError(err)
			require.True(pendingKeys.Put([apitypesv1.NonceSize]byte(nonce), hpkeKey))
			handler := &RecoverHandler{Issuer: tc.issuer, StateGuard: tc.guard, UserAPI: tc.recoverer, PendingKeys: pendingKeys}

			reqNonce := nonce
			if tc.nonce != nil {
				reqNonce = tc.nonce
			}
			info, err := apitypesv1.RecoverSealInfo(nonce)
			require.NoError(err)
			ciphertext, err := hpke.Seal(hpkeKey.PublicKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), info, make([]byte, apitypesv1.RecoverSeedSize+apitypesv1.RecoverSaltSize))
			require.NoError(err)
			body, err := json.Marshal(&apitypesv1.RecoverRequest{Nonce: reqNonce, Ciphertext: ciphertext, Signature: []byte("signature")})
			require.NoError(err)
			method := apitypesv1.RecoverMethod
			if tc.method != "" {
				method = tc.method
			}
			req := httptest.NewRequestWithContext(t.Context(), method, apitypesv1.RecoverPath, bytes.NewReader(body))
			contentType := "application/json"
			if tc.contentType != "" {
				contentType = tc.contentType
			}
			req.Header.Set("Content-Type", contentType)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			res := rec.Result()
			defer res.Body.Close()

			require.Equal(tc.wantHTTPStatus, res.StatusCode)
			var apiErr apitypes.APIError
			require.NoError(json.NewDecoder(res.Body).Decode(&apiErr))
			if tc.wantCode != "" {
				require.Equal(tc.wantCode, apiErr.Code)
			}
		})
	}
}

// attest attests the Coordinator under the nonce.
func attest(t *testing.T, srv *httptest.Server, nonce []byte) *apitypesv1.AttestationResponse {
	t.Helper()
	body, err := json.Marshal(&apitypesv1.AttestationRequest{Nonce: nonce})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), apitypesv1.AttestMethod, srv.URL+apitypesv1.AttestPath, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	var resp apitypesv1.AttestationResponse
	require.NoError(t, json.NewDecoder(res.Body).Decode(&resp))
	return &resp
}

func postRecover(t *testing.T, srv *httptest.Server, req *apitypesv1.RecoverRequest) *http.Response {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	httpReq, err := http.NewRequestWithContext(t.Context(), apitypesv1.RecoverMethod, srv.URL+apitypesv1.RecoverPath, bytes.NewReader(body))
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := srv.Client().Do(httpReq)
	require.NoError(t, err)
	return res
}

type stubDiscovery struct{}

func (stubDiscovery) GetPeers(context.Context) ([]string, error) { return nil, nil }

type stubRecoverer struct {
	state *stateguard.State
	err   error
}

func (s *stubRecoverer) RecoverSigned(context.Context, int, *userapi.RecoverRequest, []byte, []byte) (*stateguard.State, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.state, nil
}
