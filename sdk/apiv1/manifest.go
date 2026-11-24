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
	"net/http"
	"net/url"
	"time"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/sdk/internal/apiversion"
	"github.com/edgelesssys/contrast/sdk/internal/httpapi"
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
// of the manifest being set.
// If it returns nil, the caller can rely on the returned MeshCA issuing certificates according to the manifest.
// Errors that occur after the Coordinator accepted the request don't undo the update.
//
// If the response is lost or the Coordinator fails with an internal error, SetManifest repeats the request with a
// fresh nonce until ctx is done, so callers should set a deadline.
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

	sent := *req
	var body []byte
	var err error
	for {
		body, err = a.cfg.HTTP.DoJSON(ctx, apitypesv1.SetManifestMethod, apitypesv1.ManifestPath, &sent)
		if err == nil {
			break
		}
		if !isRetriableSetError(err) {
			return nil, fmt.Errorf("setting manifest: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("setting manifest: %w (retrying after: %w)", ctx.Err(), err)
		case <-time.After(setManifestRetryInterval):
		}
		// Each attempt gets a fresh nonce.
		sent.Nonce = make([]byte, apitypesv1.NonceSize)
		if _, err := rand.Read(sent.Nonce); err != nil {
			return nil, fmt.Errorf("generating nonce: %w", err)
		}
	}
	var resp apitypesv1.SetManifestResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("unmarshalling response: %w", err)
	}
	return a.validateSetManifestResponse(ctx, &sent, &m, &resp)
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

	// Setting a manifest doesn't require a preceding attestation, so this is where a downgraded negotiation surfaces.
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

// setManifestRetryInterval is the time [API.SetManifest] waits before repeating a request.
const setManifestRetryInterval = time.Second

// isRetriableSetError reports whether repeating an identical set request may succeed where err failed.
func isRetriableSetError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// The Coordinator processed the request, but its response was lost while it was read.
	if errors.Is(err, httpapi.ErrResponseInterrupted) {
		return true
	}
	if apiErr, ok := errors.AsType[*apitypes.APIError](err); ok {
		return apiErr.StatusCode >= http.StatusInternalServerError
	}
	_, ok := errors.AsType[*url.Error](err)
	return ok
}
