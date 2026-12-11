// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

// Package userapi implements the userapi.UserAPI gRPC service.
//
// It is responsible for
//   - translating between RPCs and library calls
//   - authorizing users
//   - creating secrets (seed and mesh CA key)
//
// The package has access to an authority.Authority, which is the source of truth for the current
// state of the system.
package userapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/edgelesssys/contrast/apitypes"
	"github.com/edgelesssys/contrast/coordinator/internal/stateguard"
	"github.com/edgelesssys/contrast/internal/constants"
	"github.com/edgelesssys/contrast/internal/cryptohelpers"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/seedengine"
	"github.com/edgelesssys/contrast/internal/userapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// guard is the public API of stateguard.Guard.
type guard interface {
	// GetState returns the current state. If the error is nil, the state must be set.
	GetState(context.Context) (*stateguard.State, error)
	// GetHistory returns a slice of manifests and a map of policies referenced in the manifests.
	GetHistory(context.Context, *stateguard.State) (manifests [][]byte, policies map[manifest.HexString][]byte, err error)
	// UpdateState advances the state to the given manifest and policies.
	UpdateState(ctx context.Context, oldState *stateguard.State, se *seedengine.SeedEngine, manifest []byte, policies [][]byte) (newState *stateguard.State, err error)
	// ResetState recovers to the latest persisted state, authorizing the recovery seed with the passed func.
	ResetState(ctx context.Context, oldState *stateguard.State, a stateguard.SecretSourceAuthorizer) (newState *stateguard.State, err error)
}

type discovery interface {
	GetPeers(ctx context.Context) ([]string, error)
}

// Server serves the userapi.UserAPI. Servers need to be constructed with New.
type Server struct {
	logger    *slog.Logger
	guard     guard
	discovery discovery

	// allowInsecure selects the manifest security level accepted by the Coordinator. It defaults to
	// secure manifests and can be switched to insecure manifests via MakeInsecure.
	allowInsecure bool

	userapi.UnimplementedUserAPIServer
}

// New constructs a new Server instance.
func New(logger *slog.Logger, guard guard, discovery discovery) *Server {
	return &Server{
		logger:    logger,
		guard:     guard,
		discovery: discovery,
	}
}

// MakeInsecure configures the Server to accept only manifests that contain insecure platforms.
//
// This voids the security guarantees of the deployment and must only be used for testing or
// benchmarking. It should be called before the Server starts serving requests.
func (s *Server) MakeInsecure() {
	s.allowInsecure = true
}

// SetManifest registers a new manifest at the Coordinator.
func (s *Server) SetManifest(ctx context.Context, req *userapi.SetManifestRequest) (*userapi.SetManifestResponse, error) {
	s.logger.Info("SetManifest called")
	// A pin set via gRPC would lock out the caller, so the requested manifest must not pin a version either.
	resp, _, err := s.setManifest(ctx, req, s.authorizeSignatureOrPeer, checkAPIVersion(grpcAPIVersion), checkAPIVersion(grpcAPIVersion))
	return resp, err
}

// SetManifestSigned registers a new manifest at the Coordinator, like [Server.SetManifest], for callers
// that can't present a client certificate, like those of the HTTP API.
//
// The request must therefore carry a workload owner signature, verified against the WorkloadOwnerPubKeys
// of the manifest in force for updates, and against those of the requested manifest for the initial manifest.
//
// apiVersion is the version of the API the request was made with. The request is rejected if the manifest in force
// pins a newer minimum API version. The requested manifest may pin any valid version, as the versioned API is where pins are managed.
func (s *Server) SetManifestSigned(ctx context.Context, apiVersion int, req *userapi.SetManifestRequest) (*userapi.SetManifestResponse, *stateguard.State, error) {
	s.logger.Info("SetManifestSigned called")
	return s.setManifest(ctx, req, s.authorizeSignature, checkAPIVersion(apiVersion), checkAPIVersionPin)
}

// authorizer checks that a SetManifest request is authorized by one of the given workload owner keys,
// for a transition from latestTransitionHash.
type authorizer func(ctx context.Context, keys []manifest.HexString, latestTransitionHash [history.HashSize]byte, req *userapi.SetManifestRequest) error

// authorizeSignatureOrPeer authorizes requests of the gRPC API, by their signature or, if they carry none,
// by the client certificate of the caller.
func (s *Server) authorizeSignatureOrPeer(ctx context.Context, keys []manifest.HexString, latestTransitionHash [history.HashSize]byte, req *userapi.SetManifestRequest) error {
	err := validateSignature(keys, latestTransitionHash, req)
	switch {
	case errors.Is(err, errNoSignature):
		if err := validatePeer(ctx, keys); err != nil {
			s.logger.Warn("SetManifest peer validation failed", "err", err)
			return status.Errorf(codes.PermissionDenied, "validating peer: %v", err)
		}
		return nil
	case err != nil:
		s.logger.Warn("SetManifest signature validation failed", "err", err)
		return statusErrf(codes.PermissionDenied, ErrInvalidSignature, "validating manifest signature: %v", err)
	}
	return nil
}

// authorizeSignature authorizes requests by their signature only.
func (s *Server) authorizeSignature(_ context.Context, keys []manifest.HexString, latestTransitionHash [history.HashSize]byte, req *userapi.SetManifestRequest) error {
	if err := validateSignature(keys, latestTransitionHash, req); err != nil {
		s.logger.Warn("SetManifestSigned signature validation failed", "err", err)
		return statusErrf(codes.PermissionDenied, ErrInvalidSignature, "validating manifest signature: %v", err)
	}
	return nil
}

// setManifest implements both SetManifest variants. checkCurrent and checkRequested enforce the minimum API
// version pinned by the manifest in force and by the requested manifest, respectively.
//
// The manifest in force is checked here, against the state the update replaces, rather than only before the
// request reaches the UserAPI: a concurrent update could pin a version in between.
func (s *Server) setManifest(ctx context.Context, req *userapi.SetManifestRequest, authorize authorizer, checkCurrent, checkRequested func(*manifest.Manifest) error) (*userapi.SetManifestResponse, *stateguard.State, error) {
	oldState, err := s.guard.GetState(ctx)
	switch {
	case errors.Is(err, stateguard.ErrStaleState):
		return nil, nil, statusErr(codes.FailedPrecondition, ErrNeedsRecovery)
	case errors.Is(err, stateguard.ErrNoState):
		// This is fine, we are going to set the initial manifest.
	case err != nil:
		return nil, nil, status.Errorf(codes.Internal, "getting state: %v", err)
	default:
		if err := checkCurrent(oldState.Manifest()); err != nil {
			return nil, nil, err
		}
	}

	var m *manifest.Manifest
	if err := json.Unmarshal(req.Manifest, &m); err != nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "unmarshaling manifest: %v", err)
	}
	if m == nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "manifest is null")
	}
	if err := checkRequested(m); err != nil {
		return nil, nil, err
	}

	if oldState != nil {
		base, retried, err := s.findRetriedTransition(ctx, oldState, req)
		if err != nil {
			return nil, nil, err
		}
		if retried {
			return s.repeatSetManifest(ctx, oldState, base, m, req, authorize)
		}
	}

	var resp userapi.SetManifestResponse

	var se *seedengine.SeedEngine
	if oldState != nil {
		// Subsequent SetManifest call, check permissions of caller.
		if err := s.authorizeTransition(ctx, authorize, &transitionBase{manifest: oldState.Manifest(), hash: oldState.LatestTransition().TransitionHash}, m, req); err != nil {
			return nil, nil, err
		}
		se = oldState.SeedEngine()
		if req.GetPreviousTransitionHash() != nil && !bytes.Equal(oldState.LatestTransition().TransitionHash[:], req.GetPreviousTransitionHash()) {
			return nil, nil, statusErrf(codes.FailedPrecondition, ErrTransitionMismatch, "previous transition hash '%x' does not match latest state '%x'", req.GetPreviousTransitionHash(), oldState.LatestTransition().TransitionHash)
		}
	} else {
		// First SetManifest call, initialize seed engine.
		if err := s.authorizeTransition(ctx, authorize, nil, m, req); err != nil {
			return nil, nil, err
		}
		if req.GetPreviousTransitionHash() != nil && !bytes.Equal(req.GetPreviousTransitionHash(), make([]byte, history.HashSize)) {
			return nil, nil, statusErrf(codes.FailedPrecondition, ErrTransitionMismatch, "previous transition hash '%x' requested but manifest history is empty", req.GetPreviousTransitionHash())
		}
		seed, err := cryptohelpers.GenerateRandomBytes(constants.SecretSeedSize)
		if err != nil {
			return nil, nil, status.Errorf(codes.Internal, "generating random bytes for seed: %v", err)
		}
		salt, err := cryptohelpers.GenerateRandomBytes(constants.SecretSeedSaltSize)
		if err != nil {
			return nil, nil, status.Errorf(codes.Internal, "generating random bytes for seed salt: %v", err)
		}

		seedShares, err := manifest.EncryptSeedShares(seed, m.SeedshareOwnerPubKeys)
		if err != nil {
			return nil, nil, status.Errorf(codes.InvalidArgument, "initializing seed engine: %v", err)
		}
		se, err = seedengine.New(seed, salt)
		if err != nil {
			return nil, nil, status.Errorf(codes.Internal, "setting seed: %v", err)
		}
		resp.SeedSharesDoc = &userapi.SeedShareDocument{
			Salt:       salt,
			SeedShares: seedShares,
		}
	}

	if err := s.checkManifestSecurity(m); err != nil {
		s.logger.Warn("SetManifest rejected the manifest", "err", err)
		return nil, nil, statusErr(codes.InvalidArgument, err)
	}

	state, err := s.guard.UpdateState(ctx, oldState, se, req.GetManifest(), req.GetPolicies())
	if err != nil {
		code := codes.Internal
		if errors.Is(err, stateguard.ErrConcurrentUpdate) {
			code = codes.FailedPrecondition
		}
		return nil, nil, statusErrf(code, err, "updating Coordinator state: %v", err)
	}
	resp.MeshCA = state.CA().GetMeshCACert()
	resp.RootCA = state.CA().GetRootCACert()

	s.logger.Info("SetManifest succeeded")
	return &resp, state, nil
}

// transitionBase is the state a manifest transition starts from: the manifest in force and the hash of the
// transition that set it. A nil *transitionBase stands for the empty history the initial manifest is set on.
type transitionBase struct {
	manifest *manifest.Manifest
	hash     [history.HashSize]byte
}

// authorizeTransition checks that req may set the manifest m on top of base.
func (s *Server) authorizeTransition(ctx context.Context, authorize authorizer, base *transitionBase, m *manifest.Manifest, req *userapi.SetManifestRequest) error {
	if base == nil {
		if len(m.WorkloadOwnerPubKeys) == 0 && len(req.Signature) == 0 {
			return nil
		}
		return authorize(ctx, m.WorkloadOwnerPubKeys, [history.HashSize]byte{}, req)
	}

	if err := authorize(ctx, base.manifest.WorkloadOwnerPubKeys, base.hash, req); err != nil {
		return err
	}
	if slices.Compare(base.manifest.SeedshareOwnerPubKeys, m.SeedshareOwnerPubKeys) != 0 {
		s.logger.Warn("SetManifest detected attempted seedshare owners change", "from", base.manifest.SeedshareOwnerPubKeys, "to", m.SeedshareOwnerPubKeys)
		return status.Errorf(codes.PermissionDenied, "changes to seedshare owners are not allowed")
	}
	return nil
}

// findRetriedTransition reports whether req repeats the request that made the latest transition of state.
// If so, it also returns the base that transition started from, which is nil if it set the initial manifest.
//
// Only a request that names the transition it applies to can be recognized as a repetition.
// Without a previous transition hash, a request to set the manifest in force again asks for a new transition.
func (s *Server) findRetriedTransition(ctx context.Context, state *stateguard.State, req *userapi.SetManifestRequest) (*transitionBase, bool, error) {
	latestHash := state.LatestTransition().TransitionHash
	if req.GetPreviousTransitionHash() == nil ||
		bytes.Equal(req.GetPreviousTransitionHash(), latestHash[:]) ||
		!bytes.Equal(req.GetManifest(), state.ManifestBytes()) {
		return nil, false, nil
	}

	manifests, _, err := s.guard.GetHistory(ctx, state)
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "getting history: %v", err)
	}
	transitions := history.BuildTransitionChain(manifests)
	if len(transitions) == 0 || transitions[len(transitions)-1].Digest() != latestHash {
		return nil, false, status.Errorf(codes.Internal, "manifest history doesn't lead to the latest transition %x", latestHash)
	}
	latest := transitions[len(transitions)-1]
	if !bytes.Equal(req.GetPreviousTransitionHash(), latest.PreviousTransitionHash[:]) {
		return nil, false, nil
	}

	if len(manifests) == 1 {
		return nil, true, nil
	}
	var previous manifest.Manifest
	if err := json.Unmarshal(manifests[len(manifests)-2], &previous); err != nil {
		return nil, false, status.Errorf(codes.Internal, "unmarshaling previous manifest: %v", err)
	}
	return &transitionBase{manifest: &previous, hash: latest.PreviousTransitionHash}, true, nil
}

// repeatSetManifest answers a request that repeats the latest transition of state, without setting the manifest again.
//
// The request must be authorized, as for the original request.
func (s *Server) repeatSetManifest(ctx context.Context, state *stateguard.State, base *transitionBase, m *manifest.Manifest, req *userapi.SetManifestRequest, authorize authorizer) (*userapi.SetManifestResponse, *stateguard.State, error) {
	if err := s.authorizeTransition(ctx, authorize, base, m, req); err != nil {
		return nil, nil, err
	}

	resp := &userapi.SetManifestResponse{
		MeshCA: state.CA().GetMeshCACert(),
		RootCA: state.CA().GetRootCACert(),
	}
	if base == nil {
		seedEngine := state.SeedEngine()
		seedShares, err := manifest.EncryptSeedShares(seedEngine.Seed(), m.SeedshareOwnerPubKeys)
		if err != nil {
			return nil, nil, status.Errorf(codes.Internal, "encrypting seed shares: %v", err)
		}
		resp.SeedSharesDoc = &userapi.SeedShareDocument{
			Salt:       seedEngine.Salt(),
			SeedShares: seedShares,
		}
	}

	s.logger.Info("SetManifest repeated the latest transition")
	return resp, state, nil
}

// GetManifests retrieves the current CA certificates, the manifest history and all policies.
func (s *Server) GetManifests(ctx context.Context, _ *userapi.GetManifestsRequest) (*userapi.GetManifestsResponse, error) {
	s.logger.Info("GetManifest called")
	state, err := s.guard.GetState(ctx)
	switch {
	case errors.Is(err, stateguard.ErrNoState):
		return nil, statusErr(codes.FailedPrecondition, ErrNoManifest)
	case errors.Is(err, stateguard.ErrStaleState):
		return nil, statusErr(codes.FailedPrecondition, ErrNeedsRecovery)
	case err != nil:
		return nil, status.Errorf(codes.Internal, "getting state: %v", err)
	}
	if err := checkAPIVersion(grpcAPIVersion)(state.Manifest()); err != nil {
		return nil, err
	}

	manifests, policies, err := s.guard.GetHistory(ctx, state)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting history: %v", err)
	}

	ca := state.CA()
	resp := &userapi.GetManifestsResponse{
		Manifests: manifests,
		RootCA:    ca.GetRootCACert(),
		MeshCA:    ca.GetMeshCACert(),
		LatestTransition: &userapi.LatestTransition{
			TransitionHash: state.LatestTransition().TransitionHash[:],
			Signature:      state.LatestTransition().Signature,
		},
	}
	for _, policy := range policies {
		resp.Policies = append(resp.Policies, policy)
	}

	s.logger.Info("GetManifest succeeded")
	return resp, nil
}

// Recover recovers the Coordinator from a seed and salt.
func (s *Server) Recover(ctx context.Context, req *userapi.RecoverRequest) (*userapi.RecoverResponse, error) {
	s.logger.Info("Recover called")
	if _, err := s.recover(ctx, req, authorizeSeedshareOwnerPeer, checkAPIVersion(grpcAPIVersion)); err != nil {
		return nil, err
	}
	return &userapi.RecoverResponse{}, nil
}

// RecoverSigned recovers the Coordinator from a seed and salt, like [Server.Recover], for callers that can't
// present a client certificate, like those of the HTTP API.
//
// The recovery must therefore be authorized by a seed share owner's signature of digest, which is verified
// against the SeedshareOwnerPubKeys of the manifest being recovered.
//
// apiVersion is the version of the API the request was made with. The request is rejected if the manifest being
// recovered pins a newer minimum API version.
func (s *Server) RecoverSigned(ctx context.Context, apiVersion int, req *userapi.RecoverRequest, digest, signature []byte) (*stateguard.State, error) {
	s.logger.Info("RecoverSigned called")
	authorize := func(_ context.Context, keys []manifest.HexString) error {
		return s.authorizeSeedshareOwnerSignature(keys, digest, signature)
	}
	return s.recover(ctx, req, authorize, checkAPIVersion(apiVersion))
}

// authorizeSeedshareOwnerPeer authorizes requests of the gRPC API by the client certificate of the peer.
func authorizeSeedshareOwnerPeer(ctx context.Context, keys []manifest.HexString) error {
	if err := validatePeer(ctx, keys); err != nil {
		return status.Errorf(codes.PermissionDenied, "peer not authorized to recover existing state: %v", err)
	}
	return nil
}

// authorizeSeedshareOwnerSignature authorizes requests by a signature of digest only.
func (s *Server) authorizeSeedshareOwnerSignature(keys []manifest.HexString, digest, signature []byte) error {
	if err := validateSeedshareOwnerSignature(keys, digest, signature); err != nil {
		s.logger.Warn("RecoverSigned signature validation failed", "err", err)
		return statusErrf(codes.PermissionDenied, ErrInvalidSignature, "validating recovery signature: %v", err)
	}
	return nil
}

// recover implements both Recover variants. authorize checks that the caller may recover the Coordinator to a manifest
// with the given seed share owner keys. checkPin rejects the manifest being recovered if it pins a newer
// minimum API version than the request was made with.
func (s *Server) recover(ctx context.Context, req *userapi.RecoverRequest, authorize func(context.Context, []manifest.HexString) error, checkPin func(*manifest.Manifest) error) (*stateguard.State, error) {
	// Check whether recovery is needed.
	oldState, err := s.guard.GetState(ctx)
	switch {
	case errors.Is(err, stateguard.ErrStaleState):
		// This is fine, we want to recover anyway.
	case errors.Is(err, stateguard.ErrNoState):
		return nil, statusErr(codes.FailedPrecondition, ErrNoStateToRecover)
	case err != nil:
		return nil, status.Errorf(codes.Internal, "getting state: %v", err)
	default:
		return nil, statusErr(codes.FailedPrecondition, ErrAlreadyRecovered)
	}

	// The pin of the manifest being recovered is only known once the state is loaded, so it is enforced by the authorizer,
	// which also runs the sanity check once the caller is authorized.
	state, err := s.guard.ResetState(ctx, oldState, &seedAuthorizer{
		req:                   req,
		checkManifestSecurity: s.checkManifestSecurity,
		checkAPIVersion:       checkPin,
		authorize:             authorize,
		checkPeers:            s.checkPeers,
	})
	if errors.Is(err, stateguard.ErrConcurrentUpdate) {
		return nil, statusErrf(codes.FailedPrecondition, err, "resetting state: %v", err)
	}
	if err != nil {
		return nil, fmt.Errorf("resetting state: %w", err)
	}
	return state, nil
}

// checkPeers rejects recovery, unless forced, if recovered peers are available.
func (s *Server) checkPeers(ctx context.Context, force bool) error {
	if force {
		s.logger.Info("Skipping sanity checks because user recovery was forced")
		return nil
	}
	peers, err := s.discovery.GetPeers(ctx)
	if err != nil {
		return status.Errorf(codes.Internal, "listing peers: %v", err)
	}
	if len(peers) > 0 {
		return status.Errorf(codes.FailedPrecondition, "rejecting user recovery because %d recovered peers are available", len(peers))
	}
	return nil
}

// checkManifestSecurity verifies that the manifest doesn't mix secure and insecure platforms and
// that its security level matches the Coordinator's configuration.
func (s *Server) checkManifestSecurity(mnfst *manifest.Manifest) error {
	hasInsecure := mnfst.HasInsecurePlatforms()
	hasSecure := mnfst.HasSecurePlatforms()

	if hasInsecure && hasSecure {
		return ErrMixedManifestNotAllowed
	}
	if hasInsecure && !s.allowInsecure {
		return ErrInsecureNotAllowed
	}
	if !hasInsecure && s.allowInsecure {
		return ErrSecureNotAllowed
	}
	return nil
}

// grpcAPIVersion is the version of the gRPC API. It predates API versioning and counts as version zero,
// which no pin admits.
const grpcAPIVersion = 0

// checkAPIVersionPin rejects a manifest whose minimum API version pin isn't a valid API version.
//
// Once the manifest is in force, every request is checked against its pin. An invalid pin would lock out all of them.
func checkAPIVersionPin(mnfst *manifest.Manifest) error {
	if mnfst.MinimumAPIVersion == "" {
		return nil
	}
	if _, err := apitypes.ParseAPIVersion(mnfst.MinimumAPIVersion); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid MinimumAPIVersion: %v", err)
	}
	return nil
}

// checkAPIVersion returns a check that rejects requests made with the given API version if the manifest pins a
// newer minimum API version.
func checkAPIVersion(apiVersion int) func(*manifest.Manifest) error {
	return func(mnfst *manifest.Manifest) error {
		if mnfst.MinimumAPIVersion == "" {
			return nil
		}
		minVersion, err := apitypes.ParseAPIVersion(mnfst.MinimumAPIVersion)
		if err != nil {
			return status.Errorf(codes.Internal, "parsing the manifest's MinimumAPIVersion: %v", err)
		}
		if apiVersion >= minVersion {
			return nil
		}
		requested := fmt.Sprintf("version v%d", apiVersion)
		if apiVersion == grpcAPIVersion {
			requested = "the gRPC API"
		}
		return statusErrf(codes.FailedPrecondition, ErrAPIVersionTooOld,
			"%v: the manifest requires at least API version %s, but the request used %s", ErrAPIVersionTooOld, mnfst.MinimumAPIVersion, requested)
	}
}

type seedAuthorizer struct {
	req                   *userapi.RecoverRequest
	checkManifestSecurity func(*manifest.Manifest) error
	checkAPIVersion       func(*manifest.Manifest) error
	authorize             func(context.Context, []manifest.HexString) error
	checkPeers            func(context.Context, bool) error
}

func (a *seedAuthorizer) AuthorizeByManifest(ctx context.Context, mnfst *manifest.Manifest, _ [history.HashSize]byte) (*seedengine.SeedEngine, *ecdsa.PrivateKey, error) {
	if err := a.checkManifestSecurity(mnfst); err != nil {
		return nil, nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err := a.checkAPIVersion(mnfst); err != nil {
		return nil, nil, err
	}
	if err := a.authorize(ctx, mnfst.SeedshareOwnerPubKeys); err != nil {
		return nil, nil, err
	}
	if err := a.checkPeers(ctx, a.req.Force); err != nil {
		return nil, nil, err
	}

	se, err := seedengine.New(a.req.Seed, a.req.Salt)
	if err != nil {
		// Pretty sure this failed because the seed was bad.
		return nil, nil, status.Errorf(codes.InvalidArgument, "initializing seed engine: %v", err)
	}

	meshKey, err := se.GenerateMeshCAKey()
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "deriving mesh CA key: %v", err)
	}
	return se, meshKey, nil
}

func validateSignature(keys []manifest.HexString, latestTransitionHash [history.HashSize]byte, req *userapi.SetManifestRequest) error {
	if len(keys) == 0 {
		return errors.New("setting manifest is disabled (no workload owner keys in manifest)")
	}
	if len(req.Signature) == 0 {
		return errNoSignature
	}

	tr := &history.Transition{
		ManifestHash:           history.Digest(req.Manifest),
		PreviousTransitionHash: latestTransitionHash,
	}
	hash := history.Digest(tr.OwnerSigningMessage())

	for _, key := range keys {
		trustedWorkloadOwnerKey, err := manifest.ParseWorkloadOwnerPublicKey(key)
		if err != nil {
			return fmt.Errorf("parsing key: %w", err)
		}
		if ecdsa.VerifyASN1(trustedWorkloadOwnerKey, hash[:], req.Signature) {
			return nil
		}
	}
	return errors.New("invalid manifest signature")
}

// validateSeedshareOwnerSignature checks that signature is a signature of digest by one of the seed share owner keys.
func validateSeedshareOwnerSignature(keys []manifest.HexString, digest, signature []byte) error {
	if len(signature) == 0 {
		return errors.New("recovery signature is empty")
	}
	for _, key := range keys {
		trustedSeedshareOwnerKey, err := manifest.ParseSeedShareOwnerKey(key)
		if err != nil {
			return fmt.Errorf("parsing key: %w", err)
		}
		if manifest.VerifySeedshareOwnerSignature(trustedSeedshareOwnerKey, digest, signature) == nil {
			return nil
		}
	}
	return errors.New("invalid recovery signature")
}

func validatePeer(ctx context.Context, keys []manifest.HexString) error {
	if len(keys) == 0 {
		return errors.New("setting manifest is disabled")
	}

	peerPubKey, err := getPeerPublicKey(ctx)
	if err != nil {
		return err
	}
	for _, key := range keys {
		trustedWorkloadOwnerKey, err := key.Bytes()
		if err != nil {
			return fmt.Errorf("parsing key: %w", err)
		}
		if bytes.Equal(peerPubKey, trustedWorkloadOwnerKey) {
			return nil
		}
	}
	return errors.New("peer not authorized")
}

func getPeerPublicKey(ctx context.Context) ([]byte, error) {
	peer, ok := peer.FromContext(ctx)
	if !ok {
		return nil, errors.New("no peer found in context")
	}
	tlsInfo, ok := peer.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return nil, fmt.Errorf("peer auth info is not of type TLSInfo: got %T", peer.AuthInfo)
	}
	if len(tlsInfo.State.PeerCertificates) == 0 || tlsInfo.State.PeerCertificates[0] == nil {
		return nil, errors.New("no peer certificates found")
	}

	switch pubKey := tlsInfo.State.PeerCertificates[0].PublicKey.(type) {
	case *rsa.PublicKey:
		return x509.MarshalPKCS1PublicKey(pubKey), nil
	case *ecdsa.PublicKey:
		return x509.MarshalPKIXPublicKey(pubKey)
	default:
		return nil, fmt.Errorf("unsupported peer public key type %T", pubKey)
	}
}

var (
	// ErrNoManifest is returned when a manifest is needed but not present.
	ErrNoManifest = errors.New("no manifest configured")
	// ErrAlreadyRecovered is returned if seedEngine initialization was requested but a seed is already set.
	ErrAlreadyRecovered = errors.New("coordinator is already recovered")
	// ErrNeedsRecovery is returned if state exists, but no secrets are available, e.g. after restart.
	ErrNeedsRecovery = errors.New("coordinator is in recovery mode")

	// ErrInsecureNotAllowed is returned when a manifest contains insecure platforms but the
	// Coordinator is not configured to allow them.
	ErrInsecureNotAllowed = errors.New("manifest contains insecure platforms, but the coordinator is not configured to allow them")

	// ErrMixedManifestNotAllowed is returned when a manifest mixes secure and insecure platforms.
	// Manifests must be either all-secure or all-insecure.
	ErrMixedManifestNotAllowed = errors.New("manifest must not mix secure and insecure platforms")

	// ErrSecureNotAllowed is returned when a secure manifest is submitted to a Coordinator that is
	// configured to accept only insecure manifests.
	ErrSecureNotAllowed = errors.New("secure manifest is not allowed when the coordinator is configured for insecure manifests")

	// ErrInvalidSignature is returned when the caller is not authorized to change the manifest.
	ErrInvalidSignature = errors.New("manifest signature is invalid")

	// ErrTransitionMismatch is returned when the requested previous transition hash does not match
	// the Coordinator's latest transition, i.e. the compare-and-swap guarding the update failed.
	ErrTransitionMismatch = errors.New("previous transition hash does not match the latest state")

	// ErrNoStateToRecover is returned when recovery is requested but the Coordinator has no state.
	ErrNoStateToRecover = errors.New("no state to recover from")

	// ErrAPIVersionTooOld is returned when a request uses an API version below the minimum API
	// version pinned in the manifest.
	ErrAPIVersionTooOld = errors.New("API version rejected by the manifest")

	errNoSignature = errors.New("manifest signature is empty")
)

func statusErr(code codes.Code, err error) error {
	return &statusError{status: status.New(code, err.Error()), err: err}
}

func statusErrf(code codes.Code, err error, format string, args ...any) error {
	return &statusError{status: status.New(code, fmt.Sprintf(format, args...)), err: err}
}

type statusError struct {
	status *status.Status
	err    error
}

func (e *statusError) Error() string { return e.status.Err().Error() }

func (e *statusError) GRPCStatus() *status.Status { return e.status }

func (e *statusError) Unwrap() error { return e.err }
