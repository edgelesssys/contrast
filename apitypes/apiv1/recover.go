// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package apiv1

import (
	"encoding/asn1"
	"net/http"
)

const (
	// RecoverPath is the path of the recover endpoint.
	RecoverPath = "/" + Version + "/recover"
	// RecoverMethod is the HTTP method that recovers the Coordinator.
	RecoverMethod = http.MethodPost
)

const (
	// RecoverSeedSize is the size of the seed in the plaintext of [RecoverRequest.Ciphertext].
	RecoverSeedSize = 64
	// RecoverSaltSize is the size of the salt in the plaintext of [RecoverRequest.Ciphertext].
	RecoverSaltSize = 32
)

// RecoverRequest is the request body of [RecoverMethod] [RecoverPath].
//
// Before sending it, clients must attest the Coordinator at [AttestPath] under a fresh nonce, which they
// validate against the reference values of the manifest they expect the Coordinator to run. The Coordinator
// must report [StatusStale]. The request then identifies the exchange by that nonce.
type RecoverRequest struct {
	// Nonce is the nonce of the preceding attestation, which identifies the HPKE key the Coordinator holds for this exchange.
	Nonce []byte `json:"nonce"`
	// Ciphertext is the seed followed by the salt, [RecoverSeedSize] and [RecoverSaltSize] bytes long, sealed to
	// the HPKE public key of the attestation with the info from [RecoverSealInfo], as returned by hpke.Seal.
	Ciphertext []byte `json:"ciphertext"`
	// Signature is a seed share owner's signature over the digest of [ConstructRecoverDigest].
	//
	// The Coordinator determines the algorithm from the type of the key listed in the manifest. For RSA keys, which
	// are the only ones in use, it is RSASSA-PSS with SHA-256, MGF1 with SHA-256 and a salt length of 32 bytes,
	// with the digest passed as the message hash without hashing it again.
	Signature []byte `json:"signature"`
	// Force skips the sanity checks the Coordinator makes before recovering, like whether it has recovered peers.
	// It's covered by the signature.
	Force bool `json:"force"`
}

// RecoverResponse is the response body of [RecoverMethod] [RecoverPath].
//
// It reports the state the Coordinator recovered to, attested under the request's nonce,
// see [ConstructRecoverReportData].
type RecoverResponse struct {
	// RawAttestationDoc is a raw attestation report.
	RawAttestationDoc []byte `json:"raw_attestation_doc"`
	// AttestationType is the OID used to identify the type of attestation document.
	AttestationType asn1.ObjectIdentifier `json:"attestation_type"`

	CoordinatorState
}

const (
	recoverLabel         = "contrast recover v1"
	recoverSealLabel     = "contrast recover seal v1"
	recoverResponseLabel = "contrast recover response v1"
)

// RecoverSealInfo returns the HPKE info a [RecoverRequest]'s ciphertext is sealed with.
//
//	info = sha256("contrast recover seal v1") || nonce
//
// It binds the ciphertext to the exchange, so that a ciphertext moved to another exchange fails to open.
func RecoverSealInfo(nonce []byte) ([]byte, error) {
	if err := fixed("nonce", nonce, NonceSize); err != nil {
		return nil, err
	}
	return append(hashed([]byte(recoverSealLabel)), nonce...), nil
}

// ConstructRecoverDigest constructs the digest a seed share owner signs to authorize a [RecoverRequest].
//
//	digest = sha256(sha256("contrast recover v1") || nonce || sha256(hpkePubKey) || force || sha256(ciphertext))
//
// force is 0x01 if the request sets Force, and 0x00 otherwise. The ciphertext is hashed as transmitted.
// hpkePubKey is the Coordinator's public key from the attestation the request follows.
func ConstructRecoverDigest(req *RecoverRequest, hpkePubKey []byte) ([DigestSize]byte, error) {
	if err := fixed("nonce", req.Nonce, NonceSize); err != nil {
		return [DigestSize]byte{}, err
	}
	var force byte
	if req.Force {
		force = 0x01
	}
	return constructDigest(
		recoverLabel,
		req.Nonce,
		hashed(hpkePubKey),
		[]byte{force},
		hashed(req.Ciphertext),
	), nil
}

// ConstructRecoverReportData constructs the report data of a [RecoverResponse].
//
//	reportData = sha256(sha256("contrast recover response v1") || nonce || transitionDigest ||
//	                    sha256(rootCA) || sha256(meshCA))
//
// The digest fills the first 32 bytes of the 64-byte report data, the remaining bytes are zero.
//
// The CA certificates are taken from resp. transitionDigest is the digest of the latest transition the Coordinator
// recovered to.
//
// Unlike the manifest response, it doesn't repeat the capabilities digest, as the attestation preceding the request binds it.
func ConstructRecoverReportData(nonce []byte, transitionDigest []byte, resp *RecoverResponse) ([ReportDataSize]byte, error) {
	if err := fixed("nonce", nonce, NonceSize); err != nil {
		return [ReportDataSize]byte{}, err
	}
	if err := fixed("transition digest", transitionDigest, DigestSize); err != nil {
		return [ReportDataSize]byte{}, err
	}
	return asReportData(constructDigest(
		recoverResponseLabel,
		nonce,
		transitionDigest,
		hashed(resp.RootCA),
		hashed(resp.MeshCA),
	)), nil
}
