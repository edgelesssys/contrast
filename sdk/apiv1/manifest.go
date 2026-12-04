// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build contrast_unstable_api

package apiv1

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
	"github.com/edgelesssys/contrast/sdk/internal/policies"
)

// SetManifestResult is the validated outcome of [API.SetManifest].
type SetManifestResult struct {
	// CoordinatorState is the state the Coordinator is in after setting the manifest.
	// Its LatestTransitionSignature is empty, as the Coordinator doesn't report it when setting a manifest.
	CoordinatorState
	// SeedSharesDoc is the JSON-encoded seed share document, in the format `contrast recover` reads.
	// It's only set if the request set the initial manifest, and is required to recover the Coordinator.
	SeedSharesDoc []byte
}

// SetManifest sets a manifest at the Coordinator.
//
// The nonce of the request must be 32 random bytes, which should come from a CSPRNG.
// The Coordinator attests its response under that nonce, and SetManifest validates it against the reference values
// of the manifest being set. Before sending the request, it also validates the Coordinator's attestation against these
// reference values, so that a Coordinator that doesn't match the manifest is rejected before a manifest is set.
// If it returns nil, the caller can rely on the returned MeshCA issuing certificates according to the manifest.
// Errors that occur after the Coordinator accepted the request don't undo the update.
//
// The response carries the digest of the Coordinator's capabilities, which is bound into the report data.
// If the SDK client negotiated the API version, validation compares that digest against the capabilities used
// for the negotiation, and fails with the SDK's ErrAPIVersionDowngrade if they differ.
//
// If the manifest or the SDK client pin a minimum API version newer than v1, no request is sent and the
// SDK's ErrMinimumAPIVersionUnmet is returned. This keeps the caller from setting a manifest that it can't
// talk to the Coordinator about afterward.
func (a *API) SetManifest(ctx context.Context, req *apitypesv1.SetManifestRequest) (*SetManifestResult, error) {
	if req == nil {
		return nil, errors.New("request must not be nil")
	}
	if len(req.Nonce) != apitypesv1.NonceSize {
		return nil, fmt.Errorf("bad nonce length: got %d, want %d", len(req.Nonce), apitypesv1.NonceSize)
	}
	if len(req.PreviousTransitionHash) != apitypesv1.DigestSize {
		return nil, fmt.Errorf("bad previous transition hash length: got %d, want %d", len(req.PreviousTransitionHash), apitypesv1.DigestSize)
	}
	var m manifest.Manifest
	if err := json.Unmarshal(req.Manifest, &m); err != nil {
		return nil, fmt.Errorf("unmarshalling manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("validating manifest: %w", err)
	}
	if err := apiversion.EnforceMinimum(Version, a.minimumAPIVersion()); err != nil {
		return nil, err
	}
	if err := apiversion.EnforceMinimum(Version, m.MinimumAPIVersion); err != nil {
		return nil, fmt.Errorf("refusing to set manifest: %w", err)
	}
	// The response is validated, too, but only after the Coordinator committed the manifest, which can't be undone.
	// Checking up front prevents operational errors, like setting a manifest whose reference values don't match the
	// Coordinator, before anything is committed, like the aTLS handshake of the gRPC API does.
	// This check can't be relied on for security: nothing guarantees that it and the request reach the same Coordinator,
	// so an active attacker can direct the check to one Coordinator and the request to another.
	// Only the validation of the response can be relied on.
	if err := a.checkCoordinator(ctx, &m); err != nil {
		return nil, fmt.Errorf("checking the Coordinator before setting the manifest: %w", err)
	}

	body, err := a.cfg.HTTP.DoJSON(ctx, apitypesv1.SetManifestMethod, apitypesv1.ManifestPath, req)
	if err != nil {
		return nil, fmt.Errorf("setting manifest: %w", err)
	}
	var resp apitypesv1.SetManifestResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("unmarshalling response: %w", err)
	}
	return a.validateSetManifestResponse(ctx, req, &m, &resp)
}

// checkCoordinator validates the attestation of the Coordinator against the reference values of m, the manifest
// about to be set.
func (a *API) checkCoordinator(ctx context.Context, m *manifest.Manifest) error {
	nonce := make([]byte, apitypesv1.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("generating nonce: %w", err)
	}
	attestation, err := a.GetAttestation(ctx, nonce)
	if err != nil {
		return fmt.Errorf("getting attestation: %w", err)
	}
	var resp apitypesv1.AttestationResponse
	if err := json.Unmarshal(attestation, &resp); err != nil {
		return fmt.Errorf("unmarshalling attestation document: %w", err)
	}
	if len(resp.CapabilitiesDigest) == 0 {
		return errors.New("attestation doesn't include a capabilities digest")
	}
	var transitionDigest []byte
	if resp.Status == apitypesv1.StatusActive {
		if len(resp.Manifests) == 0 {
			return errors.New("coordinator state does not include manifests")
		}
		transitions := history.BuildTransitionChain(resp.Manifests)
		latest := transitions[len(transitions)-1].Digest()
		transitionDigest = latest[:]
	}

	validator, err := a.cfg.Validator(m)
	if err != nil {
		return fmt.Errorf("getting validators: %w", err)
	}
	reportData, err := apitypesv1.ConstructAttestationReportData(nonce, transitionDigest, &resp)
	if err != nil {
		return fmt.Errorf("constructing report data: %w", err)
	}
	if err := validator.Validate(ctx, resp.AttestationType, resp.RawAttestationDoc, reportData[:]); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}
	return a.checkNegotiatedCapabilities(resp.CapabilitiesDigest)
}

// validateSetManifestResponse validates that resp attests the manifest m of req being set at a genuine Coordinator.
func (a *API) validateSetManifestResponse(ctx context.Context, req *apitypesv1.SetManifestRequest, m *manifest.Manifest, resp *apitypesv1.SetManifestResponse) (*SetManifestResult, error) {
	if len(resp.CapabilitiesDigest) == 0 {
		return nil, errors.New("response doesn't include a capabilities digest")
	}
	if len(resp.Manifests) == 0 {
		return nil, errors.New("coordinator state does not include manifests")
	}
	if !bytes.Equal(req.Manifest, resp.Manifests[len(resp.Manifests)-1]) {
		return nil, errors.New("latest manifest reported by the Coordinator isn't the one that was set")
	}
	transitions := history.BuildTransitionChain(resp.Manifests)
	latest := transitions[len(transitions)-1]
	if !bytes.Equal(req.PreviousTransitionHash, latest.PreviousTransitionHash[:]) {
		return nil, fmt.Errorf("manifest was set after transition %x, not after the requested %x", latest.PreviousTransitionHash, req.PreviousTransitionHash)
	}
	transitionDigest := latest.Digest()

	// The manifest being set is the expected one, so its reference values are the ones to validate against.
	validator, err := a.cfg.Validator(m)
	if err != nil {
		return nil, fmt.Errorf("getting validators: %w", err)
	}
	reportData, err := apitypesv1.ConstructSetManifestReportData(req.Nonce, transitionDigest[:], resp)
	if err != nil {
		return nil, fmt.Errorf("constructing report data: %w", err)
	}
	if err := validator.Validate(ctx, resp.AttestationType, resp.RawAttestationDoc, reportData[:]); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	if err := policies.CheckReferenced(resp.Manifests, resp.Policies); err != nil {
		return nil, fmt.Errorf("checking policies against manifest history: %w", err)
	}

	// The capabilities digest is authenticated now, so it tells whether the negotiation can be trusted.
	if err := a.checkNegotiatedCapabilities(resp.CapabilitiesDigest); err != nil {
		return nil, err
	}

	return &SetManifestResult{
		CoordinatorState: CoordinatorState{
			Manifests:            resp.Manifests,
			Policies:             resp.Policies,
			RootCA:               resp.RootCA,
			MeshCA:               resp.MeshCA,
			LatestTransitionHash: transitionDigest[:],
		},
		SeedSharesDoc: resp.SeedSharesDoc,
	}, nil
}
