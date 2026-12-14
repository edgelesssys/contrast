// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"net/http"

	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/coordinator/internal/meshapi"
	"github.com/edgelesssys/contrast/coordinator/internal/stateguard"
	"github.com/edgelesssys/contrast/coordinator/internal/userapi"
	"github.com/edgelesssys/contrast/internal/attestation"
	"github.com/edgelesssys/contrast/internal/constants"
)

// maxMeshCertBodySize limits the accepted request body size, which is dominated by the attestation report and its certificate chain.
const maxMeshCertBodySize = 1 << 20

var (
	errNoCredentials    = errors.New("no valid " + apitypesv1.MeshCertAuthScheme + " credentials")
	errNonceNotIssued   = errors.New("the nonce isn't pending, it may have expired or been issued by another Coordinator")
	errParsingCSR       = errors.New("parsing CSR")
	errCSRKeyType       = errors.New("the CSR's public key isn't an ECDSA key")
	errCSRSignature     = errors.New("the CSR's signature doesn't verify")
	errGeneratingNonce  = errors.New("generating nonce")
	errRememberingNonce = errors.New("remembering nonce")
)

// EvidenceValidator validates attestation evidence against the manifest of the Coordinator's latest state.
type EvidenceValidator interface {
	ValidateEvidence(ctx context.Context, oid asn1.ObjectIdentifier, attDoc, reportData []byte) (*stateguard.State, attestation.Report, error)
}

// MeshCertHandler handles POST requests to the mesh certificate endpoint of API version v1.
//
// A request without credentials is answered with a nonce the client has to bind its attestation evidence to.
// The evidence is validated like the one of a workload connecting to the gRPC Mesh API, but the certificate
// only carries the SANs declared in the manifest. Clients may be located outside of the cluster, where the source
// address of the request needn't be an address of the client, unlike in the flat network of Kubernetes.
type MeshCertHandler struct {
	Validator EvidenceValidator
	// Nonces receives the nonce of each challenge issued, until the request that answers it arrives.
	Nonces *Nonces
}

// ServeHTTP implements [http.Handler].
func (h *MeshCertHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !checkMethod(w, r, apitypesv1.MeshCertMethod) {
		return
	}

	authorization := r.Header.Get("Authorization")
	if authorization == "" {
		h.challenge(w, errNoCredentials)
		return
	}
	nonce, err := apitypesv1.ParseMeshCertChallenge(authorization)
	if err != nil {
		h.challenge(w, fmt.Errorf("%w: %w", errNoCredentials, err))
		return
	}

	var req apitypesv1.MeshCertRequest
	if !decodeJSONRequest(w, r, apitypesv1.MeshCertMethod, maxMeshCertBodySize, &req) {
		return
	}

	// Taking the nonce makes the request single-use, also if it fails further down.
	if _, ok := h.Nonces.Take([apitypesv1.NonceSize]byte(nonce)); !ok {
		h.challenge(w, errNonceNotIssued)
		return
	}

	resp, status, err := h.newMeshCert(r.Context(), nonce, &req)
	if err != nil {
		writeJSONError(w, status, err)
		return
	}
	writeJSONResponse(w, resp)
}

// challenge answers a request that lacks valid credentials with a fresh nonce.
func (h *MeshCertHandler) challenge(w http.ResponseWriter, cause error) {
	var nonce [apitypesv1.NonceSize]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Errorf("%w: %w", errGeneratingNonce, err))
		return
	}
	if !h.Nonces.Put(nonce, struct{}{}) {
		writeJSONError(w, http.StatusInternalServerError, errRememberingNonce)
		return
	}
	w.Header().Set("WWW-Authenticate", apitypesv1.MeshCertChallenge(nonce[:]))
	writeJSONError(w, http.StatusUnauthorized, cause)
}

func (h *MeshCertHandler) newMeshCert(ctx context.Context, nonce []byte, req *apitypesv1.MeshCertRequest) (*apitypesv1.MeshCertResponse, int, error) {
	csr, err := x509.ParseCertificateRequest(req.CSR)
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("%w: %w", errParsingCSR, err)
	}
	if _, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok {
		return nil, http.StatusBadRequest, fmt.Errorf("%w: %T", errCSRKeyType, csr.PublicKey)
	}
	// The signature is the proof that the requester holds the private key.
	if err := csr.CheckSignature(); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("%w: %w", errCSRSignature, err)
	}

	reportData, err := apitypesv1.ConstructMeshCertReportData(nonce, req.CSR)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("constructing report data: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, constants.ATLSServerHandshakeTimeout)
	defer cancel()
	state, report, err := h.Validator.ValidateEvidence(ctx, req.AttestationType, req.RawAttestationDoc, reportData[:])
	switch {
	case errors.Is(err, stateguard.ErrNoState):
		return nil, http.StatusPreconditionFailed, userapi.ErrNoManifest
	case errors.Is(err, stateguard.ErrStaleState):
		return nil, http.StatusPreconditionFailed, userapi.ErrNeedsRecovery
	case errors.Is(err, stateguard.ErrInvalidEvidence):
		return nil, http.StatusForbidden, err
	case err != nil:
		return nil, http.StatusInternalServerError, err
	}

	certChain, _, err := meshapi.IssueMeshCert(state, report, csr.PublicKey)
	if err != nil {
		return nil, httpStatusFromGRPC(err), err
	}

	return &apitypesv1.MeshCertResponse{
		MeshCACert: state.CA().GetMeshCACert(),
		CertChain:  certChain,
	}, http.StatusOK, nil
}
