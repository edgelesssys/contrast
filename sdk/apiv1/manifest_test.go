// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build contrast_unstable_api

package apiv1

import (
	"bytes"
	"encoding/asn1"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/atls/validators"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
	"github.com/edgelesssys/contrast/sdk/internal/httpapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetManifest(t *testing.T) {
	withMinAPIVersion := func(version string) []byte {
		var m map[string]any
		require.NoError(t, json.Unmarshal(testManifest, &m))
		m["MinimumAPIVersion"] = version
		out, err := json.Marshal(m)
		require.NoError(t, err)
		return out
	}
	previousManifest := withMinAPIVersion("")
	previousTransition := history.BuildTransitionChain([][]byte{previousManifest})[0].Digest()
	nonce := make([]byte, apitypesv1.NonceSize)
	// initialTransition is the previous transition hash of the initial manifest.
	initialTransition := make([]byte, history.HashSize)

	for name, tc := range map[string]struct {
		req               *apitypesv1.SetManifestRequest
		minimumAPIVersion string
		// negotiated are the capabilities the SDK client negotiated with, nil if it didn't negotiate.
		negotiated *apitypes.CapabilitiesResponse
		// history is the manifest history the Coordinator reports before the manifest of the request.
		history       [][]byte
		seedSharesDoc []byte
		// tamper modifies the Coordinator's response after it was attested.
		tamper      func(*apitypesv1.SetManifestResponse)
		apiErr      *apitypes.APIError
		validateErr error

		wantErr         string
		wantErrIs       error
		wantErrCode     apitypes.ErrorCode
		wantNoRequest   bool
		wantUnvalidated bool
	}{
		"initial manifest": {
			req:           &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition, Signature: []byte("signature")},
			seedSharesDoc: []byte(`{"salt":"c2FsdA=="}`),
		},
		"atomic update": {
			req:     &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: previousTransition[:]},
			history: [][]byte{previousManifest},
		},
		"update applied after another transition": {
			req:             &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			history:         [][]byte{previousManifest},
			wantErr:         "not after the requested",
			wantUnvalidated: true,
		},
		"coordinator reports another manifest": {
			req:             &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			tamper:          func(r *apitypesv1.SetManifestResponse) { r.Manifests = [][]byte{previousManifest} },
			wantErr:         "isn't the one that was set",
			wantUnvalidated: true,
		},
		"coordinator reports no manifests": {
			req:             &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			tamper:          func(r *apitypesv1.SetManifestResponse) { r.Manifests = nil },
			wantErr:         "does not include manifests",
			wantUnvalidated: true,
		},
		"failed validation": {
			req:         &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: previousTransition[:]},
			history:     [][]byte{previousManifest},
			validateErr: assert.AnError,
			wantErr:     assert.AnError.Error(),
		},
		"coordinator rejects the request": {
			req: &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			apiErr: &apitypes.APIError{
				StatusCode: http.StatusForbidden,
				Code:       apitypes.ErrorCodeInvalidSignature,
				Err:        "manifest signature is invalid",
			},
			wantErr:         "manifest signature is invalid",
			wantErrCode:     apitypes.ErrorCodeInvalidSignature,
			wantUnvalidated: true,
		},
		"manifest pins a newer API version": {
			req:           &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: withMinAPIVersion("v2"), PreviousTransitionHash: initialTransition},
			wantErrIs:     apiversion.ErrMinimumUnmet,
			wantNoRequest: true,
		},
		"manifest pins v1": {
			req: &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: withMinAPIVersion(Version), PreviousTransitionHash: initialTransition},
		},
		"client pins a newer API version": {
			req:               &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			minimumAPIVersion: "v2",
			wantErrIs:         apiversion.ErrMinimumUnmet,
			wantNoRequest:     true,
		},
		"client pins v1": {
			req:               &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			minimumAPIVersion: Version,
		},
		"invalid manifest": {
			req:           &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: []byte("{"), PreviousTransitionHash: initialTransition},
			wantErr:       "unmarshalling manifest",
			wantNoRequest: true,
		},
		"negotiated with the attested capabilities": {
			req:        &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			negotiated: &apitypes.CapabilitiesResponse{APIVersions: []string{Version}},
		},
		"negotiated with forged capabilities": {
			req:        &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			negotiated: &apitypes.CapabilitiesResponse{APIVersions: []string{"v0"}},
			wantErrIs:  apiversion.ErrDowngrade,
		},
		"response without capabilities digest": {
			req:             &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			tamper:          func(r *apitypesv1.SetManifestResponse) { r.CapabilitiesDigest = nil },
			wantErr:         "doesn't include a capabilities digest",
			wantUnvalidated: true,
		},
		"coordinator reports a policy missing": {
			req:     &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			tamper:  func(r *apitypesv1.SetManifestResponse) { r.Policies = nil },
			wantErr: "missing",
		},
		"coordinator reports a policy not referenced by any manifest": {
			req:     &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			tamper:  func(r *apitypesv1.SetManifestResponse) { r.Policies = append(r.Policies, otherPolicy) },
			wantErr: "isn't referenced by any manifest",
		},
		"bad nonce": {
			req:           &apitypesv1.SetManifestRequest{Nonce: []byte{1, 2, 3}, Manifest: testManifest, PreviousTransitionHash: initialTransition},
			wantErr:       "bad nonce length",
			wantNoRequest: true,
		},
		"missing previous transition hash": {
			req:           &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest},
			wantErr:       "bad previous transition hash length",
			wantNoRequest: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			coordinator := &fakeManifestCoordinator{
				t:             t,
				history:       tc.history,
				seedSharesDoc: tc.seedSharesDoc,
				tamper:        tc.tamper,
				apiErr:        tc.apiErr,
			}
			srv := httptest.NewServer(coordinator)
			t.Cleanup(srv.Close)

			validator := &stubValidator{err: tc.validateErr}
			api := New(Config{
				HTTP: &httpapi.Client{HTTPClient: srv.Client(), BaseURL: srv.URL},
				Validator: func(m *manifest.Manifest) (validators.Validator, error) {
					// The reference values must come from the manifest being set.
					var want manifest.Manifest
					require.NoError(json.Unmarshal(tc.req.Manifest, &want))
					assert.Equal(&want, m)
					return validator, nil
				},
				MinimumAPIVersion:      func() string { return tc.minimumAPIVersion },
				NegotiatedCapabilities: func() *apitypes.CapabilitiesResponse { return tc.negotiated },
			})

			result, err := api.SetManifest(t.Context(), tc.req)
			assert.Equal(tc.wantNoRequest, coordinator.gotRequest == nil, "request sent")
			// Setting a manifest is a single request, so the Coordinator mustn't be attested separately.
			assert.Zero(coordinator.attestations, "attestations")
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
				if !tc.wantNoRequest {
					wantValidations := 1
					if tc.wantUnvalidated {
						wantValidations = 0
					}
					assert.Equal(wantValidations, validator.calls, "validations")
				}
				return
			}
			require.NoError(err)

			assert.Equal(tc.req, coordinator.gotRequest)

			wantManifests := append(append([][]byte{}, tc.history...), tc.req.Manifest)
			transitions := history.BuildTransitionChain(wantManifests)
			wantTransition := transitions[len(transitions)-1].Digest()
			assert.Equal(wantManifests, result.Manifests)
			assert.Equal(wantTransition[:], result.LatestTransitionHash)
			assert.Equal([]byte("root-ca"), result.RootCA)
			assert.Equal([]byte("mesh-ca"), result.MeshCA)
			assert.Equal(tc.seedSharesDoc, result.SeedSharesDoc)

			wantReportData, err := apitypesv1.ConstructSetManifestReportData(tc.req.Nonce, wantTransition[:], coordinator.sentResponse)
			require.NoError(err)
			assert.Equal(wantReportData[:], validator.gotReportData)
			assert.Equal(1, validator.calls, "validations")
		})
	}
}

// fakeManifestCoordinator serves the manifest endpoint by appending the requested manifest to its history.
//
// Its attestation endpoint reports it as uninitialized if the history is empty, and as active with that history otherwise.
// It counts the attestations it serves, which a client setting a manifest doesn't need.
type fakeManifestCoordinator struct {
	t *testing.T

	history       [][]byte
	seedSharesDoc []byte
	tamper        func(*apitypesv1.SetManifestResponse)
	apiErr        *apitypes.APIError

	attestations int
	gotRequest   *apitypesv1.SetManifestRequest
	sentResponse *apitypesv1.SetManifestResponse
}

func (f *fakeManifestCoordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == apitypesv1.AttestPath && r.Method == apitypesv1.AttestMethod {
		var req apitypesv1.AttestationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.attestations++
		resp := &apitypesv1.AttestationResponse{
			Status:             apitypesv1.StatusUninitialized,
			AttestationType:    asn1.ObjectIdentifier{1, 2, 3},
			RawAttestationDoc:  []byte("attestation"),
			CapabilitiesDigest: fakeCapabilitiesDigest[:],
		}
		if len(f.history) != 0 {
			resp.Status = apitypesv1.StatusActive
			resp.CoordinatorState = apitypesv1.CoordinatorState{
				Manifests: f.history,
				Policies:  [][]byte{testPolicy},
				RootCA:    []byte("root-ca"),
				MeshCA:    []byte("mesh-ca"),
			}
			resp.LatestTransitionSignature = []byte("signature")
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			panic(err)
		}
		return
	}
	if r.URL.Path != apitypesv1.ManifestPath || r.Method != apitypesv1.SetManifestMethod {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var req apitypesv1.SetManifestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.gotRequest = &req

	if f.apiErr != nil {
		w.WriteHeader(f.apiErr.StatusCode)
		assert.NoError(f.t, json.NewEncoder(w).Encode(f.apiErr))
		return
	}

	resp := &apitypesv1.SetManifestResponse{
		AttestationType:    asn1.ObjectIdentifier{1, 2, 3},
		RawAttestationDoc:  []byte("attestation"),
		SeedSharesDoc:      f.seedSharesDoc,
		CapabilitiesDigest: fakeCapabilitiesDigest[:],
		CoordinatorState: apitypesv1.CoordinatorState{
			Manifests: append(append([][]byte{}, f.history...), req.Manifest),
			Policies:  [][]byte{testPolicy},
			RootCA:    []byte("root-ca"),
			MeshCA:    []byte("mesh-ca"),
		},
	}
	if f.tamper != nil {
		f.tamper(resp)
	}
	f.sentResponse = resp
	assert.NoError(f.t, json.NewEncoder(w).Encode(resp))
}

// fakeCapabilitiesDigest is the digest of the capabilities the fake Coordinator attests to.
var fakeCapabilitiesDigest = (&apitypes.CapabilitiesResponse{APIVersions: []string{Version}}).Digest()

// lostResponse is the failure status that makes the fake Coordinator close the connection without answering.
const lostResponse = 0

func TestSetManifestRetry(t *testing.T) {
	signature := []byte("signature")
	initialTransition := make([]byte, history.HashSize)

	for name, tc := range map[string]struct {
		// failures are the statuses the Coordinator answers the first requests with, before it behaves.
		// lostResponse closes the connection instead.
		failures []int

		wantRequests int
		wantErrCode  apitypes.ErrorCode
	}{
		"internal error is retried": {
			failures:     []int{http.StatusInternalServerError},
			wantRequests: 2,
		},
		"lost response is retried": {
			failures:     []int{lostResponse},
			wantRequests: 2,
		},
		"client error isn't retried": {
			failures:     []int{http.StatusForbidden, http.StatusInternalServerError},
			wantRequests: 1,
			wantErrCode:  apitypes.ErrorCodeInvalidSignature,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			fake := &fakeManifestCoordinator{t: t}
			var requests []*apitypesv1.SetManifestRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != apitypesv1.ManifestPath {
					fake.ServeHTTP(w, r)
					return
				}
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(err) {
					return
				}
				var req apitypesv1.SetManifestRequest
				if !assert.NoError(json.Unmarshal(body, &req)) {
					return
				}
				requests = append(requests, &req)
				if len(requests) <= len(tc.failures) && tc.failures[len(requests)-1] == lostResponse {
					if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
						conn.Close()
					}
					return
				}
				if len(requests) <= len(tc.failures) {
					apiErr := apitypes.APIError{StatusCode: tc.failures[len(requests)-1]}
					switch apiErr.StatusCode {
					case http.StatusForbidden:
						apiErr.Code = apitypes.ErrorCodeInvalidSignature
					case http.StatusInternalServerError:
						apiErr.Code = apitypes.ErrorCodeInternal
					}
					w.WriteHeader(apiErr.StatusCode)
					assert.NoError(json.NewEncoder(w).Encode(apiErr))
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				fake.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			validator := &stubValidator{}
			api := New(Config{
				HTTP:                   &httpapi.Client{HTTPClient: srv.Client(), BaseURL: srv.URL},
				Validator:              func(*manifest.Manifest) (validators.Validator, error) { return validator, nil },
				MinimumAPIVersion:      func() string { return "" },
				NegotiatedCapabilities: func() *apitypes.CapabilitiesResponse { return nil },
			})

			nonce := bytes.Repeat([]byte{1}, apitypesv1.NonceSize)
			req := &apitypesv1.SetManifestRequest{Nonce: nonce, Manifest: testManifest, PreviousTransitionHash: initialTransition, Signature: signature}
			result, err := api.SetManifest(t.Context(), req)

			assert.Len(requests, tc.wantRequests)
			assert.Equal(nonce, req.Nonce, "request modified")
			for _, got := range requests[1:] {
				assert.Equal(requests[0].Manifest, got.Manifest)
				assert.Equal(requests[0].PreviousTransitionHash, got.PreviousTransitionHash)
				assert.Equal(requests[0].Signature, got.Signature)
				assert.NotEqual(requests[0].Nonce, got.Nonce, "repetitions need a fresh nonce")
			}
			if tc.wantErrCode == "" {
				require.NoError(err)
				assert.NotNil(result)
				// The response is validated under the nonce of the attempt that got it, which is the last one.
				wantReportData, err := apitypesv1.ConstructSetManifestReportData(requests[len(requests)-1].Nonce, result.LatestTransitionHash, fake.sentResponse)
				require.NoError(err)
				assert.Equal(wantReportData[:], validator.gotReportData)
				return
			}
			require.Error(err)
			assert.Nil(result)
			var apiErr *apitypes.APIError
			require.ErrorAs(err, &apiErr)
			assert.Equal(tc.wantErrCode, apiErr.Code)
		})
	}
}
