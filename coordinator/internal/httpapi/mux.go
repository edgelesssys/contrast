// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"net/http"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/atls"
)

// UserAPI is the part of the Coordinator's UserAPI that the HTTP API serves.
type UserAPI interface {
	ManifestSetter
	Recoverer
}

// NewMux returns the handler serving all endpoints of the Coordinator's HTTP API.
func NewMux(issuer atls.Issuer, guard StateGuard, userAPI UserAPI) *http.ServeMux {
	capabilities := NewCapabilitiesHandler()
	pendingKeys := NewPendingKeys()

	mux := http.NewServeMux()
	mux.Handle(apitypes.CapabilitiesPath, capabilities)
	// Legacy endpoint, from before the API was versioned. Kept so that older clients keep working.
	mux.Handle(apitypesv1.LegacyAttestPath, &APIVersionGate{Version: 0, StateGuard: guard, Next: &AttestationHandler{
		Issuer:     issuer,
		StateGuard: guard,
	}})
	mux.Handle(apitypesv1.AttestPath, &APIVersionGate{Version: 1, StateGuard: guard, Next: &VersionedAttestationHandler{
		Issuer:             issuer,
		StateGuard:         guard,
		CapabilitiesDigest: capabilities.Digest(),
		PendingKeys:        pendingKeys,
	}})
	mux.Handle(apitypesv1.ManifestPath, &APIVersionGate{Version: 1, StateGuard: guard, Next: &SetManifestHandler{
		APIVersion:         1,
		Issuer:             issuer,
		StateGuard:         guard,
		UserAPI:            userAPI,
		CapabilitiesDigest: capabilities.Digest(),
	}})
	mux.Handle(apitypesv1.RecoverPath, &APIVersionGate{Version: 1, StateGuard: guard, Next: &RecoverHandler{
		APIVersion:  1,
		Issuer:      issuer,
		StateGuard:  guard,
		UserAPI:     userAPI,
		PendingKeys: pendingKeys,
	}})
	return mux
}
