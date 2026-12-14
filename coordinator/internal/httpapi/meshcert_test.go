// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/coordinator/internal/stateguard"
	"github.com/edgelesssys/contrast/internal/attestation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubEvidenceValidator accepts evidence if its report data is the expected one, and reports the policy of stubGuard.
type stubEvidenceValidator struct {
	guard          *stubGuard
	wantReportData []byte
	err            error
}

func (s *stubEvidenceValidator) ValidateEvidence(ctx context.Context, _ asn1.ObjectIdentifier, _, reportData []byte) (*stateguard.State, attestation.Report, error) {
	if s.err != nil {
		return nil, nil, s.err
	}
	if !bytes.Equal(reportData, s.wantReportData) {
		return nil, nil, stateguard.ErrInvalidEvidence
	}
	state, err := s.guard.GetState(ctx)
	if err != nil {
		return nil, nil, err
	}
	policyHash := sha256.Sum256(nil)
	return state, stubReport{hostData: policyHash[:]}, nil
}

type stubReport struct{ hostData []byte }

func (r stubReport) HostData() []byte { return r.hostData }

func (stubReport) ClaimsToCertExtension() ([]pkix.Extension, error) { return nil, nil }

func TestMeshCertHandler(t *testing.T) {
	newCSR := func(t *testing.T, key any) []byte {
		t.Helper()
		csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
		require.NoError(t, err)
		return csr
	}

	testCases := map[string]struct {
		// csr returns the CSR to send, given the key to request a certificate for.
		csr         func(t *testing.T, key *ecdsa.PrivateKey) []byte
		reportData  func(nonce, csr []byte) []byte
		validateErr error
		// nonce overrides the nonce echoed in the Authorization header.
		nonce []byte

		wantStatus int
		wantCode   apitypes.ErrorCode
	}{
		"success": {wantStatus: http.StatusOK},
		"nonce not pending": {
			nonce:      bytes.Repeat([]byte{1}, apitypesv1.NonceSize),
			wantStatus: http.StatusUnauthorized,
			wantCode:   apitypes.ErrorCodeUnauthenticated,
		},
		"report data of another CSR": {
			reportData: func(nonce, _ []byte) []byte {
				rd, _ := apitypesv1.ConstructMeshCertReportData(nonce, []byte("other"))
				return rd[:]
			},
			wantStatus: http.StatusForbidden,
			wantCode:   apitypes.ErrorCodePermissionDenied,
		},
		"evidence invalid": {
			validateErr: stateguard.ErrInvalidEvidence,
			wantStatus:  http.StatusForbidden,
			wantCode:    apitypes.ErrorCodePermissionDenied,
		},
		"no manifest": {
			validateErr: stateguard.ErrNoState,
			wantStatus:  http.StatusPreconditionFailed,
			wantCode:    apitypes.ErrorCodeNoManifest,
		},
		"CSR signature doesn't verify": {
			csr: func(t *testing.T, key *ecdsa.PrivateKey) []byte {
				csr := newCSR(t, key)
				csr[len(csr)-1] ^= 0xff
				return csr
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   apitypes.ErrorCodeInvalidArgument,
		},
		"CSR key isn't ECDSA": {
			csr: func(t *testing.T, _ *ecdsa.PrivateKey) []byte {
				key, err := rsa.GenerateKey(rand.Reader, 2048)
				require.NoError(t, err)
				return newCSR(t, key)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   apitypes.ErrorCodeInvalidArgument,
		},
		"malformed CSR": {
			csr:        func(*testing.T, *ecdsa.PrivateKey) []byte { return []byte("csr") },
			wantStatus: http.StatusBadRequest,
			wantCode:   apitypes.ErrorCodeInvalidArgument,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			guard := &stubGuard{ca: newTestCA(t)}
			validator := &stubEvidenceValidator{guard: guard, err: tc.validateErr}
			srv := httptest.NewServer(NewMux(&stubIssuer{}, guard, &stubManifestSetter{}, validator))
			t.Cleanup(srv.Close)

			do := func(authorization string, body []byte) (status int, header http.Header, respBody []byte) {
				req, err := http.NewRequestWithContext(t.Context(), apitypesv1.MeshCertMethod, srv.URL+apitypesv1.MeshCertPath, bytes.NewReader(body))
				require.NoError(err)
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				if body != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				res, err := srv.Client().Do(req)
				require.NoError(err)
				defer res.Body.Close()
				respBody, err = io.ReadAll(res.Body)
				require.NoError(err)
				return res.StatusCode, res.Header, respBody
			}

			// The first request obtains the nonce.
			status, header, respBody := do("", nil)
			require.Equal(http.StatusUnauthorized, status)
			var challengeErr apitypes.APIError
			require.NoError(json.Unmarshal(respBody, &challengeErr))
			require.Equal(apitypes.ErrorCodeUnauthenticated, challengeErr.Code)
			nonce, err := apitypesv1.ParseMeshCertChallenge(header.Get("WWW-Authenticate"))
			require.NoError(err)

			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(err)
			csr := newCSR(t, key)
			if tc.csr != nil {
				csr = tc.csr(t, key)
			}
			reportData, err := apitypesv1.ConstructMeshCertReportData(nonce, csr)
			require.NoError(err)
			validator.wantReportData = reportData[:]
			if tc.reportData != nil {
				validator.wantReportData = tc.reportData(nonce, csr)
			}
			body, err := json.Marshal(&apitypesv1.MeshCertRequest{CSR: csr, RawAttestationDoc: []byte("doc"), AttestationType: asn1.ObjectIdentifier{1, 2, 3}})
			require.NoError(err)

			echoed := nonce
			if tc.nonce != nil {
				echoed = tc.nonce
			}
			status, header, respBody = do(apitypesv1.MeshCertChallenge(echoed), body)
			require.Equal(tc.wantStatus, status)

			if tc.wantStatus != http.StatusOK {
				var apiErr apitypes.APIError
				require.NoError(json.Unmarshal(respBody, &apiErr))
				require.Equal(tc.wantCode, apiErr.Code)
				if tc.wantStatus == http.StatusUnauthorized {
					_, err := apitypesv1.ParseMeshCertChallenge(header.Get("WWW-Authenticate"))
					require.NoError(err, "a rejected nonce must come with a new challenge")
				}
				return
			}

			var resp apitypesv1.MeshCertResponse
			require.NoError(json.Unmarshal(respBody, &resp))
			certs := parseCertChain(t, resp.CertChain)
			require.Len(certs, 2)
			require.Equal(&key.PublicKey, certs[0].PublicKey)
			require.Equal([]string{"test"}, certs[0].DNSNames, "only SANs of the manifest may be set")
			meshCA, _ := pem.Decode(resp.MeshCACert)
			require.NotNil(meshCA)
			meshCACert, err := x509.ParseCertificate(meshCA.Bytes)
			require.NoError(err)
			require.NoError(certs[0].CheckSignatureFrom(meshCACert))

			// The nonce is single-use.
			status, _, _ = do(apitypesv1.MeshCertChallenge(nonce), body)
			require.Equal(http.StatusUnauthorized, status)
		})
	}
}

func TestMeshCertHandlerRejectsMalformedRequests(t *testing.T) {
	guard := &stubGuard{ca: newTestCA(t)}
	srv := httptest.NewServer(NewMux(&stubIssuer{}, guard, &stubManifestSetter{}, &stubEvidenceValidator{guard: guard}))
	t.Cleanup(srv.Close)

	for name, tc := range map[string]struct {
		method     string
		header     string
		wantStatus int
	}{
		"wrong method":      {method: http.MethodGet, wantStatus: http.StatusMethodNotAllowed},
		"other auth scheme": {method: http.MethodPost, header: "Bearer abc", wantStatus: http.StatusUnauthorized},
		"malformed nonce":   {method: http.MethodPost, header: `contrast-attestation-v1 nonce="abc"`, wantStatus: http.StatusUnauthorized},
		"no Content-Type":   {method: http.MethodPost, header: apitypesv1.MeshCertChallenge(make([]byte, apitypesv1.NonceSize)), wantStatus: http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, srv.URL+apitypesv1.MeshCertPath, nil)
			require.NoError(t, err)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			res.Body.Close()
			assert.Equal(t, tc.wantStatus, res.StatusCode)
		})
	}
}

func parseCertChain(t *testing.T, chain []byte) []*x509.Certificate {
	t.Helper()
	var certs []*x509.Certificate
	for block, rest := pem.Decode(chain); block != nil; block, rest = pem.Decode(rest) {
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err)
		certs = append(certs, cert)
	}
	return certs
}
