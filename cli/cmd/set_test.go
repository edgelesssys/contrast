// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package cmd

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/oid"
	"github.com/edgelesssys/contrast/internal/testkeys"
	"github.com/edgelesssys/contrast/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetManifestHTTP(t *testing.T) {
	key := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[0])
	ownerPubKeys := []manifest.HexString{manifest.MarshalWorkloadOwnerPubKey(&key.PublicKey)}
	previous := history.Digest([]byte("previous"))
	initial := make([]byte, history.HashSize)

	for name, tc := range map[string]struct {
		req               *httpSetRequest
		minimumAPIVersion string

		wantSignature    []byte
		wantNoSignature  bool
		wantNoSetRequest bool
		wantErrIs        error
	}{
		"initial manifest signed with listed key": {
			req: &httpSetRequest{workloadOwnerKey: key, workloadOwnerPubKeys: ownerPubKeys, previousTransitionHash: initial},
		},
		"initial manifest not signed with unlisted key": {
			req:             &httpSetRequest{workloadOwnerKey: key, previousTransitionHash: initial},
			wantNoSignature: true,
		},
		"update signed with key": {
			req: &httpSetRequest{workloadOwnerKey: key, previousTransitionHash: previous[:]},
		},
		"detached signature": {
			req:           &httpSetRequest{workloadOwnerKey: key, previousTransitionHash: initial, signature: []byte("detached")},
			wantSignature: []byte("detached"),
		},
		"unsigned": {
			req:             &httpSetRequest{previousTransitionHash: initial},
			wantNoSignature: true,
		},
		"minimum API version unmet": {
			req:               &httpSetRequest{workloadOwnerKey: key, previousTransitionHash: previous[:]},
			minimumAPIVersion: "v2",
			wantNoSetRequest:  true,
			wantErrIs:         sdk.ErrMinimumAPIVersionUnmet,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			manifestBytes := testSetManifest
			coordinator := &fakeSetCoordinator{t: t, versions: []string{apitypesv1.Version}}
			srv := httptest.NewServer(coordinator)
			t.Cleanup(srv.Close)

			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			tc.req.baseURL = srv.URL
			tc.req.manifest = manifestBytes
			tc.req.minimumAPIVersion = cmp.Or(tc.minimumAPIVersion, apitypesv1.Version)
			_, err := setManifestHTTP(t.Context(), io.Discard, tc.req, slog.New(slog.DiscardHandler))
			require.Error(err)
			if tc.wantNoSetRequest {
				if tc.wantErrIs != nil {
					require.ErrorIs(err, tc.wantErrIs)
				}
				assert.Empty(coordinator.setRequests)
				return
			}
			var apiErr *apitypes.APIError
			require.ErrorAs(err, &apiErr)
			assert.Equal(apitypes.ErrorCodeInvalidSignature, apiErr.Code)

			require.Len(coordinator.setRequests, 1)
			gotSetRequest := coordinator.setRequests[0]
			assert.Equal(manifestBytes, gotSetRequest.Manifest)
			assert.Len(gotSetRequest.Nonce, apitypesv1.NonceSize)
			assert.Equal(tc.req.previousTransitionHash, gotSetRequest.PreviousTransitionHash)
			switch {
			case tc.wantNoSignature:
				assert.Empty(gotSetRequest.Signature)
			case tc.wantSignature != nil:
				assert.Equal(tc.wantSignature, gotSetRequest.Signature)
			default:
				tr := &history.Transition{ManifestHash: history.Digest(manifestBytes), PreviousTransitionHash: [history.HashSize]byte(tc.req.previousTransitionHash)}
				digest := history.Digest(tr.OwnerSigningMessage())
				assert.True(ecdsa.VerifyASN1(&key.PublicKey, digest[:], gotSetRequest.Signature), "signature must be valid for the expected transition")
			}
		})
	}
}

func TestSetManifestHTTPSuccess(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	// The manifest must reference the policies that the Coordinator reports back.
	policy := []byte("policy")
	policyHash := history.Digest(policy)
	manifestBytes := []byte(fmt.Sprintf(`{"Policies":{"%x":{"SANs":["coordinator"],"WorkloadSecretID":"coordinator","Role":"coordinator"}},"ReferenceValues":{"snp":[{"Platform":"Metal-QEMU-Insecure"}]}}`, policyHash))

	coordinator := &fakeSetCoordinator{t: t, versions: []string{apitypesv1.Version}, attestSet: true, coordinatorPolicy: hex.EncodeToString(policyHash[:])}
	srv := httptest.NewServer(coordinator)
	t.Cleanup(srv.Close)

	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	result, err := setManifestHTTP(t.Context(), io.Discard, &httpSetRequest{
		baseURL:                srv.URL,
		minimumAPIVersion:      apitypesv1.Version,
		manifest:               manifestBytes,
		policies:               [][]byte{policy},
		previousTransitionHash: make([]byte, history.HashSize),
	}, slog.New(slog.DiscardHandler))
	require.NoError(err)

	assert.Len(coordinator.setRequests, 1)
	assert.Equal([]byte("root-ca"), result.RootCA)
	assert.Equal([]byte("mesh-ca"), result.MeshCA)
}

func TestSetManifestHTTPRetry(t *testing.T) {
	policy := []byte("policy")
	policyHash := history.Digest(policy)
	manifestBytes := []byte(fmt.Sprintf(`{"Policies":{"%x":{"SANs":["coordinator"],"WorkloadSecretID":"coordinator","Role":"coordinator"}},"ReferenceValues":{"snp":[{"Platform":"Metal-QEMU-Insecure"}]}}`, policyHash))

	coordinator := &fakeSetCoordinator{t: t, versions: []string{apitypesv1.Version}, attestSet: true, failFirstSet: true, coordinatorPolicy: hex.EncodeToString(policyHash[:])}
	srv := httptest.NewServer(coordinator)
	t.Cleanup(srv.Close)

	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := setManifestHTTP(t.Context(), io.Discard, &httpSetRequest{
		baseURL:                srv.URL,
		minimumAPIVersion:      apitypesv1.Version,
		manifest:               manifestBytes,
		policies:               [][]byte{policy},
		previousTransitionHash: make([]byte, history.HashSize),
	}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	require.Len(t, coordinator.setRequests, 2)
	assert.NotEqual(t, coordinator.setRequests[0].Nonce, coordinator.setRequests[1].Nonce)
}

func TestIsRetriableSetError(t *testing.T) {
	assert.True(t, isRetriableSetError(&url.Error{Op: "Post", URL: "https://coordinator", Err: io.EOF}))
	assert.True(t, isRetriableSetError(fmt.Errorf("http request failed: %w", &url.Error{Op: "Post", Err: io.EOF})))
	assert.False(t, isRetriableSetError(&url.Error{Op: "parse", Err: errors.New("invalid URL")}))
	assert.False(t, isRetriableSetError(&url.Error{Op: "Post", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}))
	assert.True(t, isRetriableSetError(fmt.Errorf("setting manifest: %w", sdk.ErrResponseInterrupted)))
	assert.True(t, isRetriableSetError(&apitypes.APIError{StatusCode: http.StatusServiceUnavailable}))
	assert.False(t, isRetriableSetError(&apitypes.APIError{StatusCode: http.StatusForbidden}))
	assert.False(t, isRetriableSetError(errors.New("some error")))
}

func TestPrintPermissionDeniedHelp(t *testing.T) {
	key := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[0])
	for name, tc := range map[string]struct {
		signature []byte
		key       *ecdsa.PrivateKey
		want      string
	}{
		"detached signature":  {signature: []byte("sig"), key: key, want: "Ensure the signature is valid"},
		"no key":              {want: "Specify a workload owner key"},
		"untrusted owner key": {key: key, want: "Ensure you are using a trusted workload owner key"},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			printPermissionDeniedHelp(&out, tc.signature, tc.key)
			assert.Contains(t, out.String(), "Permission denied.")
			assert.Contains(t, out.String(), tc.want)
		})
	}
}

// testSetManifest is a minimal valid manifest for setting it at a fake Coordinator.
var testSetManifest = []byte(`{"Policies":{"ef27c1c91a0ce044c67f0ec10d7c66ea9f178453dc96a233e97f0675578042f2":{"SANs":["coordinator"],"WorkloadSecretID":"coordinator","Role":"coordinator"}},"ReferenceValues":{"snp":[{"Platform":"Metal-QEMU-Insecure"}]}}`)

// testSetManifestCoordinatorPolicy is the hash of the Coordinator policy in testSetManifest.
const testSetManifestCoordinatorPolicy = "ef27c1c91a0ce044c67f0ec10d7c66ea9f178453dc96a233e97f0675578042f2"

// fakeSetCoordinator is an uninitialized Coordinator of testSetManifest's insecure platform that rejects all requests to set a manifest.
type fakeSetCoordinator struct {
	t        *testing.T
	versions []string
	// attestSet makes the Coordinator accept requests to set a manifest and attest the response.
	attestSet bool
	// failFirstSet makes the Coordinator answer the first request to set a manifest with a 503.
	failFirstSet bool
	// coordinatorPolicy is the hash of the Coordinator policy the attestations are bound to, testSetManifestCoordinatorPolicy if empty.
	coordinatorPolicy string

	setRequests []*apitypesv1.SetManifestRequest
}

func (f *fakeSetCoordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	capabilitiesDigest := apitypes.CapabilitiesResponse{APIVersions: f.versions}.Digest()
	switch r.URL.Path {
	case apitypes.CapabilitiesPath:
		assert.NoError(f.t, json.NewEncoder(w).Encode(apitypes.CapabilitiesResponse{APIVersions: f.versions}))
	case apitypesv1.AttestPath:
		var req apitypesv1.AttestationRequest
		if !assert.NoError(f.t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		resp := apitypesv1.AttestationResponse{
			Status:             apitypesv1.StatusUninitialized,
			AttestationType:    oid.RawInsecureReport,
			CapabilitiesDigest: capabilitiesDigest[:],
		}
		reportData, err := apitypesv1.ConstructAttestationReportData(req.Nonce, nil, &resp)
		if !assert.NoError(f.t, err) {
			return
		}
		resp.RawAttestationDoc, err = f.insecureReport(reportData[:])
		if !assert.NoError(f.t, err) {
			return
		}
		assert.NoError(f.t, json.NewEncoder(w).Encode(resp))
	case apitypesv1.ManifestPath:
		var req apitypesv1.SetManifestRequest
		assert.NoError(f.t, json.NewDecoder(r.Body).Decode(&req))
		f.setRequests = append(f.setRequests, &req)
		if f.failFirstSet && len(f.setRequests) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			assert.NoError(f.t, json.NewEncoder(w).Encode(apitypes.APIError{StatusCode: http.StatusServiceUnavailable}))
			return
		}
		if f.attestSet {
			f.attestSetResponse(w, &req, capabilitiesDigest[:])
			return
		}
		apiErr := apitypes.APIError{StatusCode: http.StatusForbidden, Code: apitypes.ErrorCodeInvalidSignature}
		w.WriteHeader(apiErr.StatusCode)
		assert.NoError(f.t, json.NewEncoder(w).Encode(apiErr))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// attestSetResponse answers req with the state after setting its manifest as the only one, attested like a Coordinator does.
func (f *fakeSetCoordinator) attestSetResponse(w http.ResponseWriter, req *apitypesv1.SetManifestRequest, capabilitiesDigest []byte) {
	resp := apitypesv1.SetManifestResponse{
		AttestationType:    oid.RawInsecureReport,
		CapabilitiesDigest: capabilitiesDigest,
		CoordinatorState: apitypesv1.CoordinatorState{
			Manifests: [][]byte{req.Manifest},
			Policies:  req.Policies,
			RootCA:    []byte("root-ca"),
			MeshCA:    []byte("mesh-ca"),
		},
	}
	transition := history.BuildTransitionChain(resp.Manifests)[0].Digest()
	reportData, err := apitypesv1.ConstructSetManifestReportData(req.Nonce, transition[:], &resp)
	if !assert.NoError(f.t, err) {
		return
	}
	resp.RawAttestationDoc, err = f.insecureReport(reportData[:])
	if !assert.NoError(f.t, err) {
		return
	}
	assert.NoError(f.t, json.NewEncoder(w).Encode(resp))
}

// insecureReport returns an insecure attestation document of the Coordinator policy, binding reportData.
func (f *fakeSetCoordinator) insecureReport(reportData []byte) ([]byte, error) {
	hostData, err := hex.DecodeString(cmp.Or(f.coordinatorPolicy, testSetManifestCoordinatorPolicy))
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		ReportData []byte `json:"reportData"`
		HostData   []byte `json:"hostData"`
	}{ReportData: reportData, HostData: hostData})
}
