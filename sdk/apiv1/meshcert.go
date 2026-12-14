// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build contrast_unstable_api

package apiv1

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
)

// maxMeshCertAttempts bounds how often [API.NewMeshCert] sends the request with evidence, which the Coordinator rejects when it lost the nonce.
const maxMeshCertAttempts = 3

// EvidenceIssuer produces attestation evidence for the environment the SDK is running in.
type EvidenceIssuer interface {
	// OID returns the OID identifying the type of the evidence, as allocated in https://github.com/edgelesssys/contrast/blob/main/internal/oid/oid.go.
	OID() asn1.ObjectIdentifier
	// Issue returns evidence that contains reportData.
	Issue(ctx context.Context, reportData [apitypesv1.ReportDataSize]byte) ([]byte, error)
}

// MeshCertResult is the validated outcome of [API.NewMeshCert].
//
// Unlike the response of the Coordinator's gRPC mesh API, it carries neither a workload secret nor the root CA certificate.
type MeshCertResult struct {
	// MeshCACert is the PEM-encoded certificate used by the workload as CA.
	MeshCACert []byte
	// CertChain is the concatenation of the PEM-encoded certificates of the workload certificate chain.
	// Its leaf certifies the public key of the key passed to [API.NewMeshCert].
	CertChain []byte
}

// NewMeshCert requests a mesh certificate for key from the Coordinator.
//
// The Coordinator is told to issue the certificate to the workload that issuer produces evidence for. It doesn't
// attest its response, so the result is only accepted if the leaf of its certificate chain carries the public key
// of key and is signed by the key of the mesh CA certificate, and each certificate of the chain but the last is signed
// by the next one.
//
// The exchange takes two requests, the first of which obtains a nonce from the Coordinator. If the Coordinator
// doesn't know the nonce of the second request anymore, for example because the request reached another
// Coordinator, the exchange continues with the nonce of the Coordinator's new challenge, a limited number of times.
//
// If the SDK client pins a minimum API version newer than v1, no request is sent and the SDK's
// ErrMinimumAPIVersionUnmet is returned.
func (a *API) NewMeshCert(ctx context.Context, issuer EvidenceIssuer, key *ecdsa.PrivateKey) (*MeshCertResult, error) {
	if err := apiversion.EnforceMinimum(Version, a.minimumAPIVersion()); err != nil {
		return nil, err
	}

	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return nil, fmt.Errorf("creating CSR: %w", err)
	}

	var nonce []byte
	var resp *apitypesv1.MeshCertResponse
	for attempt := 1; ; attempt++ {
		if nonce == nil {
			if nonce, err = a.requestMeshCertNonce(ctx); err != nil {
				return nil, err
			}
		}
		resp, nonce, err = a.requestMeshCert(ctx, issuer, csr, nonce)
		if err == nil {
			break
		}
		if apiErr, ok := errors.AsType[*apitypes.APIError](err); !ok || apiErr.StatusCode != http.StatusUnauthorized || attempt >= maxMeshCertAttempts {
			return nil, err
		}
	}

	if err := checkMeshCertResponse(resp, &key.PublicKey); err != nil {
		return nil, fmt.Errorf("checking response: %w", err)
	}
	return &MeshCertResult{MeshCACert: resp.MeshCACert, CertChain: resp.CertChain}, nil
}

// requestMeshCertNonce obtains a nonce by sending a request without credentials.
func (a *API) requestMeshCertNonce(ctx context.Context) ([]byte, error) {
	_, header, err := a.cfg.HTTP.Do(ctx, apitypesv1.MeshCertMethod, apitypesv1.MeshCertPath, nil, nil)
	if apiErr, ok := errors.AsType[*apitypes.APIError](err); !ok || apiErr.StatusCode != http.StatusUnauthorized {
		if err == nil {
			err = errors.New("the Coordinator accepted a request without credentials")
		}
		return nil, fmt.Errorf("requesting a nonce: %w", err)
	}
	nonce, err := apitypesv1.ParseMeshCertChallenge(header.Get("WWW-Authenticate"))
	if err != nil {
		return nil, fmt.Errorf("parsing the Coordinator's challenge: %w", err)
	}
	return nonce, nil
}

// requestMeshCert requests the certificate with evidence bound to nonce.
//
// If the Coordinator answers with a new challenge, its nonce is returned along with the error.
func (a *API) requestMeshCert(ctx context.Context, issuer EvidenceIssuer, csr, nonce []byte) (*apitypesv1.MeshCertResponse, []byte, error) {
	reportData, err := apitypesv1.ConstructMeshCertReportData(nonce, csr)
	if err != nil {
		return nil, nil, fmt.Errorf("constructing report data: %w", err)
	}
	evidence, err := issuer.Issue(ctx, reportData)
	if err != nil {
		return nil, nil, fmt.Errorf("issuing evidence: %w", err)
	}

	body, header, err := a.cfg.HTTP.Do(ctx, apitypesv1.MeshCertMethod, apitypesv1.MeshCertPath,
		http.Header{"Authorization": {apitypesv1.MeshCertChallenge(nonce)}},
		&apitypesv1.MeshCertRequest{CSR: csr, RawAttestationDoc: evidence, AttestationType: issuer.OID()},
	)
	if err != nil {
		// A challenge that can't be parsed leaves the next attempt to request a fresh nonce.
		nextNonce, _ := apitypesv1.ParseMeshCertChallenge(header.Get("WWW-Authenticate"))
		return nil, nextNonce, fmt.Errorf("requesting mesh certificate: %w", err)
	}
	var resp apitypesv1.MeshCertResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("unmarshalling response: %w", err)
	}
	return &resp, nil, nil
}

// checkMeshCertResponse checks that the leaf of the certificate chain carries csrKey and is signed by the key of the mesh CA certificate,
// and that each certificate of the chain but the last is signed by the next one. The root CA certificate isn't part of the response.
func checkMeshCertResponse(resp *apitypesv1.MeshCertResponse, csrKey *ecdsa.PublicKey) error {
	meshCA, err := parsePEMCertificates(resp.MeshCACert)
	if err != nil {
		return fmt.Errorf("parsing mesh CA certificate: %w", err)
	}
	if len(meshCA) != 1 {
		return fmt.Errorf("expected one mesh CA certificate, got %d", len(meshCA))
	}
	chain, err := parsePEMCertificates(resp.CertChain)
	if err != nil {
		return fmt.Errorf("parsing certificate chain: %w", err)
	}
	if len(chain) == 0 {
		return errors.New("certificate chain is empty")
	}
	leaf := chain[0]

	leafKey, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !csrKey.Equal(leafKey) {
		return errors.New("the leaf certificate doesn't carry the requested public key")
	}
	if err := meshCA[0].CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
		return fmt.Errorf("the leaf certificate isn't signed by the mesh CA key: %w", err)
	}
	for i := range len(chain) - 1 {
		if err := chain[i+1].CheckSignature(chain[i].SignatureAlgorithm, chain[i].RawTBSCertificate, chain[i].Signature); err != nil {
			return fmt.Errorf("certificate %d of the chain isn't signed by certificate %d: %w", i, i+1, err)
		}
	}
	return nil
}

// parsePEMCertificates parses a concatenation of PEM-encoded certificates.
func parsePEMCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("unexpected PEM block type %q", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	if len(bytes.TrimSpace(data)) > 0 {
		return nil, errors.New("trailing data that isn't PEM-encoded")
	}
	return certs, nil
}
