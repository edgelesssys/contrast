// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build contrast_unstable_api

package apiv1

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/ca"
	"github.com/edgelesssys/contrast/internal/testkeys"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
	"github.com/edgelesssys/contrast/sdk/internal/httpapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubIssuer struct {
	gotReportData [apitypesv1.ReportDataSize]byte
	err           error
}

func (*stubIssuer) OID() asn1.ObjectIdentifier { return asn1.ObjectIdentifier{1, 2, 3} }

func (s *stubIssuer) Issue(_ context.Context, reportData [apitypesv1.ReportDataSize]byte) ([]byte, error) {
	s.gotReportData = reportData
	return []byte("evidence"), s.err
}

func newMeshCA(t *testing.T, meshKeyIndex int) *ca.CA {
	t.Helper()
	meshKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[meshKeyIndex])
	rootKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[2])
	meshCA, err := ca.New(rootKey, meshKey)
	require.NoError(t, err)
	return meshCA
}

func TestNewMeshCert(t *testing.T) {
	for name, tc := range map[string]struct {
		// lostNonces is the number of second requests that fail with 401.
		lostNonces int
		// issueFor returns the key to issue the certificate for instead of the requested one.
		issueFor func() *ecdsa.PublicKey
		// signingCA signs the certificate and reportedCA is returned as mesh CA. reportedCA defaults to signingCA.
		signingCA, reportedCA *ca.CA
		// intermCA provides the intermediate CA certificate of the chain. It defaults to signingCA.
		intermCA          *ca.CA
		minimumAPIVersion string
		issuerErr         error

		wantErr   string
		wantErrIs error
		wantReqs  int
	}{
		"success": {wantReqs: 2},
		"lost nonce continues with the new challenge": {
			lostNonces: 1,
			wantReqs:   3,
		},
		"lost nonces are given up on": {
			lostNonces: maxMeshCertAttempts,
			wantErr:    "401",
			wantReqs:   1 + maxMeshCertAttempts,
		},
		"leaf carries another key": {
			issueFor: func() *ecdsa.PublicKey {
				return &testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[0]).PublicKey
			},
			wantErr:  "requested public key",
			wantReqs: 2,
		},
		"leaf signed by another CA": {
			signingCA:  newMeshCA(t, 0),
			reportedCA: newMeshCA(t, 1),
			wantErr:    "isn't signed by the mesh CA key",
			wantReqs:   2,
		},
		"leaf signed by the reported CA's key": {
			signingCA:  newMeshCA(t, 1),
			reportedCA: newMeshCA(t, 1),
			wantReqs:   2,
		},
		"chain link is broken": {
			intermCA: newMeshCA(t, 0),
			wantErr:  "isn't signed by certificate 1",
			wantReqs: 2,
		},
		"issuer fails": {
			issuerErr: assert.AnError,
			wantErr:   "issuing evidence",
			wantReqs:  1,
		},
		"client pins a newer API version": {
			minimumAPIVersion: "v2",
			wantErrIs:         apiversion.ErrMinimumUnmet,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			signingCA := tc.signingCA
			if signingCA == nil {
				signingCA = newMeshCA(t, 1)
			}
			reportedCA := tc.reportedCA
			if reportedCA == nil {
				reportedCA = signingCA
			}
			intermCA := tc.intermCA
			if intermCA == nil {
				intermCA = signingCA
			}

			nonce := make([]byte, apitypesv1.NonceSize)
			var requests, lost int
			var gotCSR []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path != apitypesv1.MeshCertPath || r.Method != apitypesv1.MeshCertMethod {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				challenge := func() {
					_, _ = rand.Read(nonce)
					w.Header().Set("WWW-Authenticate", apitypesv1.MeshCertChallenge(nonce))
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":"unauthenticated"}`))
				}
				if r.Header.Get("Authorization") == "" {
					challenge()
					return
				}
				gotNonce, err := apitypesv1.ParseMeshCertChallenge(r.Header.Get("Authorization"))
				if err != nil || string(gotNonce) != string(nonce) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if lost < tc.lostNonces {
					lost++
					challenge()
					return
				}
				var req apitypesv1.MeshCertRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				gotCSR = req.CSR
				csr, err := x509.ParseCertificateRequest(req.CSR)
				if err != nil || csr.CheckSignature() != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				pub := csr.PublicKey
				if tc.issueFor != nil {
					pub = tc.issueFor()
				}
				cert, err := signingCA.NewAttestedMeshCert([]string{"test"}, nil, pub)
				if err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(&apitypesv1.MeshCertResponse{
					MeshCACert: reportedCA.GetMeshCACert(),
					CertChain:  append(cert, intermCA.GetIntermCACert()...),
				})
			}))
			t.Cleanup(srv.Close)

			api := New(Config{
				HTTP:              &httpapi.Client{HTTPClient: srv.Client(), BaseURL: srv.URL},
				MinimumAPIVersion: func() string { return tc.minimumAPIVersion },
			})
			issuer := &stubIssuer{err: tc.issuerErr}
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(err)

			result, err := api.NewMeshCert(t.Context(), issuer, key)
			require.Equal(tc.wantReqs, requests)
			if tc.wantErr != "" || tc.wantErrIs != nil {
				require.Error(err)
				assert.ErrorContains(t, err, tc.wantErr)
				if tc.wantErrIs != nil {
					assert.ErrorIs(t, err, tc.wantErrIs)
				}
				return
			}
			require.NoError(err)
			require.Equal(reportedCA.GetMeshCACert(), result.MeshCACert)
			require.NotEmpty(result.CertChain)

			// The evidence of the last exchange binds its nonce and CSR.
			wantReportData, err := apitypesv1.ConstructMeshCertReportData(nonce, gotCSR)
			require.NoError(err)
			require.Equal(wantReportData, issuer.gotReportData)
		})
	}
}
