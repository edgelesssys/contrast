// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package apiv1

import (
	"encoding/asn1"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	// MeshCertPath is the path of the mesh certificate endpoint.
	MeshCertPath = "/" + Version + "/mesh/cert"
	// MeshCertMethod is the HTTP method that requests a mesh certificate.
	MeshCertMethod = http.MethodPost

	// MeshCertAuthScheme is the HTTP authentication scheme of [MeshCertPath].
	MeshCertAuthScheme = "contrast-attestation-v1"
)

// MeshCertRequest is the request body of [MeshCertMethod] [MeshCertPath].
//
// The request is only accepted with an Authorization header that echoes a nonce the Coordinator
// issued, see [MeshCertChallenge]. The report in the request is bound to that nonce, see [ConstructMeshCertReportData].
type MeshCertRequest struct {
	// CSR is a DER-encoded PKCS #10 certificate signing request for an ECDSA key,
	// signed with that key as proof of possession. Only its public key is used for now.
	CSR []byte `json:"csr"`
	// RawAttestationDoc is a raw attestation report.
	RawAttestationDoc []byte `json:"raw_attestation_doc"`
	// AttestationType is the OID used to identify the type of attestation document.
	AttestationType asn1.ObjectIdentifier `json:"attestation_type"`
}

// MeshCertResponse is the response body of [MeshCertMethod] [MeshCertPath].
//
// The response isn't attested. Unlike its gRPC counterpart it carries neither a workload secret nor the root CA
// certificate. Clients must accept it only if the leaf of CertChain carries the public key of their CSR and is
// signed by the key of MeshCACert.
type MeshCertResponse struct {
	// MeshCACert is the PEM-encoded, self-signed mesh CA certificate that signed the leaf of CertChain.
	// Its key is also the key of the intermediate CA certificate at the end of CertChain, which chains back to the root CA.
	MeshCACert []byte `json:"mesh_ca_cert"`
	// CertChain is the concatenation of the PEM-encoded certificates of the workload certificate chain.
	CertChain []byte `json:"cert_chain"`
}

var errMalformedHeader = errors.New("malformed " + MeshCertAuthScheme + " header")

// MeshCertChallenge returns the value of the WWW-Authenticate and Authorization headers of [MeshCertPath] for a nonce:
//
//	contrast-attestation-v1 nonce="<base64>"
func MeshCertChallenge(nonce []byte) string {
	return fmt.Sprintf("%s nonce=%q", MeshCertAuthScheme, base64.StdEncoding.EncodeToString(nonce))
}

// ParseMeshCertChallenge returns the nonce in the value of a WWW-Authenticate or Authorization header of [MeshCertPath].
func ParseMeshCertChallenge(header string) ([]byte, error) {
	scheme, params, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, MeshCertAuthScheme) {
		return nil, errMalformedHeader
	}
	encoded, ok := strings.CutPrefix(strings.TrimSpace(params), "nonce=\"")
	if !ok {
		return nil, errMalformedHeader
	}
	encoded, ok = strings.CutSuffix(encoded, "\"")
	if !ok {
		return nil, errMalformedHeader
	}
	nonce, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMalformedHeader, err)
	}
	if err := fixed("nonce", nonce, NonceSize); err != nil {
		return nil, fmt.Errorf("%w: %w", errMalformedHeader, err)
	}
	return nonce, nil
}

// meshCertLabel names the report data construction of [MeshCertPath].
const meshCertLabel = "contrast mesh cert v1"

// ConstructMeshCertReportData constructs the report data of a [MeshCertRequest].
//
//	reportData = sha256(sha256("contrast mesh cert v1") || nonce || sha256(csr))
//
// The digest fills the first 32 bytes of the 64-byte report data, the remaining bytes are zero.
//
// The nonce is the one the Coordinator issued for the exchange, and the CSR is hashed as transmitted.
func ConstructMeshCertReportData(nonce []byte, csr []byte) ([ReportDataSize]byte, error) {
	if err := fixed("nonce", nonce, NonceSize); err != nil {
		return [ReportDataSize]byte{}, err
	}
	return asReportData(constructDigest(meshCertLabel, nonce, hashed(csr))), nil
}
