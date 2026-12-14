// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"net/http"

	"github.com/edgelesssys/contrast/apitypes"
	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/internal/atls"
)

// NewMux returns the handler serving all endpoints of the Coordinator's HTTP API.
func NewMux(issuer atls.Issuer, guard StateGuard, userAPI ManifestSetter, meshAPI EvidenceValidator) *http.ServeMux {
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
	mux.Handle(apitypesv1.MeshCertPath, &APIVersionGate{Version: 1, StateGuard: guard, Next: &MeshCertHandler{
		Validator: meshAPI,
		Nonces:    NewNonces(),
	}})
	return mux
}
