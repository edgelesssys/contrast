// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"context"
	"crypto/hpke"
	"errors"
	"fmt"
	"net/http"

	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
	"github.com/edgelesssys/contrast/coordinator/internal/stateguard"
	"github.com/edgelesssys/contrast/internal/atls"
	"github.com/edgelesssys/contrast/internal/userapi"
)

// maxRecoverBodySize limits the accepted request body size. A request is a few KiB at most.
const maxRecoverBodySize = 64 << 10

var (
	errNoPendingKey      = errors.New("no pending HPKE key for the nonce, repeat the exchange starting with a new attestation")
	errOpeningCiphertext = errors.New("opening the ciphertext")
	errPlaintextLength   = errors.New("invalid plaintext length")
)

// Recoverer recovers the Coordinator, authorized by a seed share owner signature.
type Recoverer interface {
	RecoverSigned(ctx context.Context, apiVersion int, req *userapi.RecoverRequest, digest, signature []byte) (*stateguard.State, error)
}

// RecoverHandler handles POST requests to the recover endpoint of API version v1.
//
// The request is sealed to the HPKE key of a preceding attestation, which it identifies by its nonce.
// The response reports the state the Coordinator recovered to, attested under that nonce.
type RecoverHandler struct {
	// APIVersion is the API version the handler serves. The manifest being recovered must admit it.
	APIVersion int
	Issuer     atls.Issuer
	StateGuard StateGuard
	UserAPI    Recoverer
	// PendingKeys holds the HPKE keys of the preceding attestations.
	PendingKeys *PendingKeys
}

// ServeHTTP implements [http.Handler].
func (h *RecoverHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req apitypesv1.RecoverRequest
	if !decodeJSONRequest(w, r, apitypesv1.RecoverMethod, maxRecoverBodySize, &req) {
		return
	}
	if len(req.Nonce) != apitypesv1.NonceSize {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("%w: got %d, expected %d", errNonceLength, len(req.Nonce), apitypesv1.NonceSize))
		return
	}

	resp, status, err := h.recover(r.Context(), &req)
	if err != nil {
		writeJSONError(w, status, err)
		return
	}
	writeJSONResponse(w, resp)
}

func (h *RecoverHandler) recover(ctx context.Context, req *apitypesv1.RecoverRequest) (*apitypesv1.RecoverResponse, int, error) {
	hpkeKey, ok := h.PendingKeys.Take([apitypesv1.NonceSize]byte(req.Nonce))
	if !ok {
		return nil, http.StatusPreconditionFailed, errNoPendingKey
	}

	digest, err := apitypesv1.ConstructRecoverDigest(req, hpkeKey.PublicKey().Bytes())
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	info, err := apitypesv1.RecoverSealInfo(req.Nonce)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	plaintext, err := hpke.Open(hpkeKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, req.Ciphertext)
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("%w: %w", errOpeningCiphertext, err)
	}
	if len(plaintext) != apitypesv1.RecoverSeedSize+apitypesv1.RecoverSaltSize {
		return nil, http.StatusBadRequest, fmt.Errorf("%w: got %d, expected %d", errPlaintextLength, len(plaintext), apitypesv1.RecoverSeedSize+apitypesv1.RecoverSaltSize)
	}

	state, err := h.UserAPI.RecoverSigned(ctx, h.APIVersion, &userapi.RecoverRequest{
		Seed:  plaintext[:apitypesv1.RecoverSeedSize],
		Salt:  plaintext[apitypesv1.RecoverSeedSize:],
		Force: req.Force,
	}, digest[:], req.Signature)
	if err != nil {
		return nil, httpStatusFromGRPC(err), err
	}

	// From here on, the Coordinator is recovered. Errors don't undo that, but the client can find out about the
	// state by attesting the Coordinator.
	coordinatorState, err := getCoordinatorState(ctx, h.StateGuard, state)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	resp := &apitypesv1.RecoverResponse{
		AttestationType:  h.Issuer.OID(),
		CoordinatorState: *coordinatorState,
	}

	transitionHash := state.LatestTransition().TransitionHash
	reportData, err := apitypesv1.ConstructRecoverReportData(req.Nonce, transitionHash[:], resp)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("constructing report data: %w", err)
	}
	resp.RawAttestationDoc, err = h.Issuer.Issue(ctx, reportData)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("%w: %w", errGettingAttestation, err)
	}
	return resp, http.StatusOK, nil
}
