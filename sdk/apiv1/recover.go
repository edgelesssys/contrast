// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build contrast_unstable_api

package apiv1

import (
	"context"
	"crypto/hpke"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"

	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/cryptohelpers"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
	"github.com/edgelesssys/contrast/sdk/internal/policies"
)

// ErrCoordinatorNotStale is returned if the Coordinator attests that it doesn't await recovery.
var ErrCoordinatorNotStale = errors.New("the Coordinator doesn't await recovery")

// RecoverRequest is the input of [API.Recover].
type RecoverRequest struct {
	// Manifest is the JSON-encoded manifest, whose reference values the Coordinator is expected to match.
	Manifest []byte
	// Seed is the secret seed of the Coordinator, as decrypted from a seed share.
	Seed []byte
	// Salt is the salt of the seed, as listed in the seed share document.
	Salt []byte
	// SeedshareOwnerKey is the key of a seed share owner. It authorizes the recovery by signing the request.
	SeedshareOwnerKey *rsa.PrivateKey
	// Force skips the sanity checks the Coordinator makes before recovering, like whether it has recovered peers.
	Force bool
}

// RecoverResult is the validated outcome of [API.Recover].
type RecoverResult struct {
	// CoordinatorState is the state the Coordinator recovered to.
	// Its LatestTransitionSignature is empty, as the Coordinator doesn't report it when recovering.
	CoordinatorState
}

// Recover recovers a Coordinator that awaits recovery.
//
// It first attests the Coordinator under a fresh nonce, to obtain a key to seal the seed to. The attestation is
// validated against the reference values of the manifest in the request, and must report that the Coordinator awaits
// recovery. If it reports another status, Recover fails with the SDK's [ErrCoordinatorUninitialized] or
// [ErrCoordinatorNotStale], without validating the attestation. The recovery request then follows, sealed to
// that key and signed by the seed share owner. Its response is attested under the same nonce and validated again.
// If it returns nil, the caller can rely on the returned MeshCA issuing certificates according to the last entry of the
// returned Manifests.
//
// Both requests must reach the same Coordinator replica, so the SDK client's HTTP client should send them over the
// same connection, which it does by default as long as the connection is kept alive.
// If the Coordinator lost the key in the meantime, it fails the second request with an [apitypes.APIError] of code
// [apitypes.ErrorCodeNoPendingKey]. Repeating Recover then starts a new exchange.
//
// The attestation carries the digest of the Coordinator's capabilities, which is bound into the report data.
// If the SDK client negotiated the API version, validation compares that digest against the capabilities used
// for the negotiation, and fails with the SDK's ErrAPIVersionDowngrade if they differ.
//
// If the manifest, the SDK client or the manifest the Coordinator recovers to pin a minimum API version newer than
// v1, the SDK's ErrMinimumAPIVersionUnmet is returned. For the first two, no request is sent.
func (a *API) Recover(ctx context.Context, req *RecoverRequest) (*RecoverResult, error) {
	if req == nil {
		return nil, errors.New("request must not be nil")
	}
	if len(req.Seed) != apitypesv1.RecoverSeedSize {
		return nil, fmt.Errorf("bad seed length: got %d, want %d", len(req.Seed), apitypesv1.RecoverSeedSize)
	}
	if len(req.Salt) != apitypesv1.RecoverSaltSize {
		return nil, fmt.Errorf("bad salt length: got %d, want %d", len(req.Salt), apitypesv1.RecoverSaltSize)
	}
	if req.SeedshareOwnerKey == nil {
		return nil, errors.New("seed share owner key must not be nil")
	}
	var m manifest.Manifest
	if err := json.Unmarshal(req.Manifest, &m); err != nil {
		return nil, fmt.Errorf("unmarshalling manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("validating manifest: %w", err)
	}
	// The pin from [manifest.Manifest.MinimumAPIVersion] must be met, as the Coordinator is expected to run this manifest.
	if err := apiversion.EnforceMinimum(Version, m.MinimumAPIVersion); err != nil {
		return nil, fmt.Errorf("refusing to recover: %w", err)
	}

	nonce, err := cryptohelpers.GenerateRandomBytes(apitypesv1.NonceSize)
	if err != nil {
		return nil, fmt.Errorf("generating nonce: %w", err)
	}
	// This also enforces the pin from [Config.MinimumAPIVersion].
	attestation, err := a.GetAttestation(ctx, nonce)
	if err != nil {
		return nil, fmt.Errorf("attesting the Coordinator: %w", err)
	}
	hpkePubKey, err := a.validateRecoveryAttestation(ctx, nonce, attestation, &m)
	if err != nil {
		return nil, err
	}

	recoverReq, err := newRecoverRequest(req, nonce, hpkePubKey)
	if err != nil {
		return nil, err
	}
	body, err := a.cfg.HTTP.DoJSON(ctx, apitypesv1.RecoverMethod, apitypesv1.RecoverPath, recoverReq)
	if err != nil {
		return nil, fmt.Errorf("recovering: %w", err)
	}
	var resp apitypesv1.RecoverResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("unmarshalling response: %w", err)
	}
	return a.validateRecoverResponse(ctx, nonce, &m, &resp)
}

// validateRecoveryAttestation validates that attestation proves a genuine Coordinator, running the manifest m,
// awaits recovery, and returns the HPKE public key it attests to.
func (a *API) validateRecoveryAttestation(ctx context.Context, nonce, attestation []byte, m *manifest.Manifest) ([]byte, error) {
	var resp apitypesv1.AttestationResponse
	if err := json.Unmarshal(attestation, &resp); err != nil {
		return nil, fmt.Errorf("unmarshalling attestation document: %w", err)
	}
	switch resp.Status {
	case apitypesv1.StatusStale:
	case apitypesv1.StatusUninitialized:
		return nil, fmt.Errorf("%w (not validated: there is no manifest to take reference values from)", ErrCoordinatorUninitialized)
	case apitypesv1.StatusActive:
		return nil, fmt.Errorf("%w (not validated)", ErrCoordinatorNotStale)
	default:
		return nil, fmt.Errorf("attestation reports unknown Coordinator status %q", string(resp.Status))
	}
	if len(resp.CapabilitiesDigest) == 0 {
		return nil, errors.New("attestation doesn't include a capabilities digest")
	}
	if len(resp.Manifests) != 0 || len(resp.Policies) != 0 || len(resp.RootCA) != 0 || len(resp.MeshCA) != 0 || len(resp.LatestTransitionSignature) != 0 {
		return nil, fmt.Errorf("attestation reports Coordinator state although its status is %q", string(resp.Status))
	}
	if len(resp.HPKEPubKey) == 0 {
		return nil, errors.New("attestation doesn't include an HPKE public key")
	}

	validator, err := a.cfg.Validator(m)
	if err != nil {
		return nil, fmt.Errorf("getting validators: %w", err)
	}
	reportData, err := apitypesv1.ConstructAttestationReportData(nonce, nil, &resp)
	if err != nil {
		return nil, fmt.Errorf("constructing report data: %w", err)
	}
	if err := validator.Validate(ctx, resp.AttestationType, resp.RawAttestationDoc, reportData[:]); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}

	// The capabilities digest is authenticated now, so it tells whether the negotiation can be trusted.
	if err := a.checkNegotiatedCapabilities(resp.CapabilitiesDigest); err != nil {
		return nil, err
	}
	return resp.HPKEPubKey, nil
}

// newRecoverRequest seals the seed and salt of req to the Coordinator's HPKE public key and signs the request.
func newRecoverRequest(req *RecoverRequest, nonce, hpkePubKey []byte) (*apitypesv1.RecoverRequest, error) {
	pub, err := hpke.MLKEM768X25519().NewPublicKey(hpkePubKey)
	if err != nil {
		return nil, fmt.Errorf("parsing the Coordinator's HPKE public key: %w", err)
	}
	info, err := apitypesv1.RecoverSealInfo(nonce)
	if err != nil {
		return nil, fmt.Errorf("constructing HPKE info: %w", err)
	}
	ciphertext, err := hpke.Seal(pub, hpke.HKDFSHA256(), hpke.AES256GCM(), info, append(append([]byte{}, req.Seed...), req.Salt...))
	if err != nil {
		return nil, fmt.Errorf("sealing the seed: %w", err)
	}

	recoverReq := &apitypesv1.RecoverRequest{Nonce: nonce, Ciphertext: ciphertext, Force: req.Force}
	digest, err := apitypesv1.ConstructRecoverDigest(recoverReq, hpkePubKey)
	if err != nil {
		return nil, fmt.Errorf("constructing signature digest: %w", err)
	}
	recoverReq.Signature, err = manifest.SignSeedshareOwnerDigest(req.SeedshareOwnerKey, digest[:])
	if err != nil {
		return nil, fmt.Errorf("signing the request: %w", err)
	}
	return recoverReq, nil
}

// validateRecoverResponse validates that resp attests the Coordinator running the manifest m having recovered.
func (a *API) validateRecoverResponse(ctx context.Context, nonce []byte, m *manifest.Manifest, resp *apitypesv1.RecoverResponse) (*RecoverResult, error) {
	if len(resp.Manifests) == 0 {
		return nil, errors.New("coordinator state does not include manifests")
	}
	var latestManifest manifest.Manifest
	if err := json.Unmarshal(resp.Manifests[len(resp.Manifests)-1], &latestManifest); err != nil {
		return nil, fmt.Errorf("unmarshalling latest manifest: %w", err)
	}
	if err := latestManifest.Validate(); err != nil {
		return nil, fmt.Errorf("validating latest manifest: %w", err)
	}
	transitions := history.BuildTransitionChain(resp.Manifests)
	transitionDigest := transitions[len(transitions)-1].Digest()

	validator, err := a.cfg.Validator(m)
	if err != nil {
		return nil, fmt.Errorf("getting validators: %w", err)
	}
	reportData, err := apitypesv1.ConstructRecoverReportData(nonce, transitionDigest[:], resp)
	if err != nil {
		return nil, fmt.Errorf("constructing report data: %w", err)
	}
	if err := validator.Validate(ctx, resp.AttestationType, resp.RawAttestationDoc, reportData[:]); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	if err := policies.CheckReferenced(resp.Manifests, resp.Policies); err != nil {
		return nil, fmt.Errorf("checking policies against manifest history: %w", err)
	}
	if err := apiversion.EnforceMinimum(Version, latestManifest.MinimumAPIVersion); err != nil {
		return nil, err
	}

	return &RecoverResult{
		CoordinatorState: CoordinatorState{
			Manifests:            resp.Manifests,
			Policies:             resp.Policies,
			RootCA:               resp.RootCA,
			MeshCA:               resp.MeshCA,
			LatestTransitionHash: transitionDigest[:],
		},
	}, nil
}
