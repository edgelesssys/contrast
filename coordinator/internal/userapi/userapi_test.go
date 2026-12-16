// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package userapi

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/edgelesssys/contrast/coordinator/internal/stateguard"
	"github.com/edgelesssys/contrast/internal/history"
	"github.com/edgelesssys/contrast/internal/history/aferostore"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/testkeys"
	"github.com/edgelesssys/contrast/internal/userapi"
	"github.com/edgelesssys/go-sev-guest/abi"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestSetManifest(t *testing.T) {
	newBaseManifest := func() *manifest.Manifest {
		return &manifest.Manifest{}
	}
	newManifestBytes := func(f func(*manifest.Manifest)) []byte {
		m := newBaseManifest()
		if f != nil {
			f(m)
		}
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return b
	}
	trustedKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[0])
	untrustedKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[1])
	manifestWithTrustedKey := manifestWithWorkloadOwnerKey(trustedKey)
	manifestWithoutTrustedKey := manifestWithWorkloadOwnerKey(nil)

	testCases := map[string]struct {
		req              *userapi.SetManifestRequest
		workloadOwnerKey *ecdsa.PrivateKey
		wantErr          bool
	}{
		"empty request": {
			req:     &userapi.SetManifestRequest{},
			wantErr: true,
		},
		"manifest without policies": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = nil
				}),
			},
			wantErr: false,
		},
		"request without policies": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = map[manifest.HexString]manifest.PolicyEntry{
						manifest.HexString("a"): {SANs: []string{"a1", "a2"}, WorkloadSecretID: "a3"},
						manifest.HexString("b"): {SANs: []string{"b1", "b2"}, WorkloadSecretID: "b3"},
					}
				}),
			},
			wantErr: true,
		},
		"policy not in manifest": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = map[manifest.HexString]manifest.PolicyEntry{
						manifest.HexString("ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"): {SANs: []string{"a1", "a2"}, WorkloadSecretID: "a3"},
						manifest.HexString("3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d"): {SANs: []string{"b1", "b2"}, WorkloadSecretID: "b3"},
					}
				}),
				Policies: [][]byte{
					[]byte("a"),
					[]byte("c"),
				},
			},
			wantErr: true,
		},
		// TODO(burgerdev): add test for dysfunctional history backend
		"valid manifest": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = map[manifest.HexString]manifest.PolicyEntry{
						manifest.HexString("ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"): {SANs: []string{"a1", "a2"}, WorkloadSecretID: "a3"},
						manifest.HexString("3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d"): {SANs: []string{"b1", "b2"}, WorkloadSecretID: "b3"},
					}
				}),
				Policies: [][]byte{
					[]byte("a"),
					[]byte("b"),
				},
			},
		},
		"nil transition hash": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = nil
				}),
			},
		},
		"empty transition hash": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = nil
				}),
				PreviousTransitionHash: bytes.Repeat([]byte{0x0}, history.HashSize),
			},
		},
		"invalid transition hash": {
			req: &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = nil
				}),
				PreviousTransitionHash: bytes.Repeat([]byte{0xf}, history.HashSize),
			},
			wantErr: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			reg := prometheus.NewRegistry()
			coordinator := newCoordinatorWithRegistry(reg)
			ctx := rpcContext(t.Context(), tc.workloadOwnerKey)
			resp, err := coordinator.SetManifest(ctx, tc.req)

			if tc.wantErr {
				assert.Error(err)
				return
			}
			require.NoError(err)
			assert.Equal("system:coordinator:root", parsePEMCertificate(t, resp.RootCA).Subject.CommonName)
			assert.Equal("system:coordinator:intermediate", parsePEMCertificate(t, resp.MeshCA).Subject.CommonName)
		})
	}

	keyTestCases := map[string]struct {
		workloadOwnerKey *ecdsa.PrivateKey
		wantCode         codes.Code
	}{
		"workload owner key match": {
			workloadOwnerKey: trustedKey,
		},
		"workload owner key mismatch": {
			workloadOwnerKey: untrustedKey,
			wantCode:         codes.PermissionDenied,
		},
		"workload owner key missing": {
			wantCode: codes.PermissionDenied,
		},
	}
	for name, tc := range keyTestCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			reg := prometheus.NewRegistry()
			coordinator := newCoordinatorWithRegistry(reg)
			ctx := rpcContext(t.Context(), tc.workloadOwnerKey)
			m, err := json.Marshal(manifestWithTrustedKey)
			require.NoError(err)
			_, err = coordinator.SetManifest(rpcContext(t.Context(), trustedKey), &userapi.SetManifestRequest{Manifest: m})
			require.NoError(err)

			req := &userapi.SetManifestRequest{
				Manifest: newManifestBytes(func(m *manifest.Manifest) {
					m.Policies = map[manifest.HexString]manifest.PolicyEntry{
						manifest.HexString("ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"): {SANs: []string{"a1", "a2"}, WorkloadSecretID: "a3"},
						manifest.HexString("3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d"): {SANs: []string{"b1", "b2"}, WorkloadSecretID: "b3"},
					}
				}),
				Policies: [][]byte{
					[]byte("a"),
					[]byte("b"),
				},
			}
			_, err = coordinator.SetManifest(ctx, req)
			require.Equal(tc.wantCode, status.Code(err))
		})
	}

	t.Run("no workload owner key in manifest", func(t *testing.T) {
		require := require.New(t)

		coordinator := newCoordinator()
		ctx := rpcContext(t.Context(), trustedKey)
		m, err := json.Marshal(manifestWithoutTrustedKey)
		require.NoError(err)
		req := &userapi.SetManifestRequest{Manifest: m}
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)
		_, err = coordinator.SetManifest(ctx, req)
		require.Error(err)
		require.Equal(codes.PermissionDenied, status.Code(err))
	})

	t.Run("broken manifest", func(t *testing.T) {
		require := require.New(t)

		coordinator := newCoordinator()
		req := &userapi.SetManifestRequest{Manifest: []byte(`{ "policies": 1 }`)}
		_, err := coordinator.SetManifest(t.Context(), req)
		require.Error(err)
		require.Equal(codes.InvalidArgument, status.Code(err))
	})

	t.Run("null manifest", func(t *testing.T) {
		require := require.New(t)

		coordinator := newCoordinator()
		req := &userapi.SetManifestRequest{Manifest: []byte(`null`)}
		_, err := coordinator.SetManifest(t.Context(), req)
		require.Error(err)
		require.Equal(codes.InvalidArgument, status.Code(err))
	})

	t.Run("manifest security matches coordinator", func(t *testing.T) {
		testCases := []struct {
			name          string
			allowInsecure bool
			manifest      func(*testing.T) *manifest.Manifest
			wantErr       error
		}{
			{
				name:     "secure coordinator accepts secure manifest",
				manifest: func(*testing.T) *manifest.Manifest { return manifestWithTrustedKey },
			},
			{
				name:     "secure coordinator rejects insecure manifest",
				manifest: newInsecureManifest,
				wantErr:  ErrInsecureNotAllowed,
			},
			{
				name:     "secure coordinator rejects mixed manifest",
				manifest: newMixedManifest,
				wantErr:  ErrMixedManifestNotAllowed,
			},
			{
				name:          "insecure coordinator rejects secure manifest",
				allowInsecure: true,
				manifest:      func(*testing.T) *manifest.Manifest { return manifestWithTrustedKey },
				wantErr:       ErrSecureNotAllowed,
			},
			{
				name:          "insecure coordinator accepts insecure manifest",
				allowInsecure: true,
				manifest:      newInsecureManifest,
			},
			{
				name:          "insecure coordinator rejects mixed manifest",
				allowInsecure: true,
				manifest:      newMixedManifest,
				wantErr:       ErrMixedManifestNotAllowed,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				require := require.New(t)
				coordinator := newCoordinator()
				if tc.allowInsecure {
					coordinator.MakeInsecure()
				}

				manifestBytes, err := json.Marshal(tc.manifest(t))
				require.NoError(err)
				resp, err := coordinator.SetManifest(ownerContext(t), &userapi.SetManifestRequest{Manifest: manifestBytes})
				if tc.wantErr == nil {
					require.NoError(err)
					require.NotNil(resp)
					return
				}

				require.Error(err)
				require.Equal(codes.InvalidArgument, status.Code(err))
				require.ErrorContains(err, tc.wantErr.Error())
			})
		}
	})

	t.Run("atomic manifest update", func(t *testing.T) {
		require := require.New(t)

		coordinator := newCoordinator()
		ctx := rpcContext(t.Context(), trustedKey)
		m, err := json.Marshal(manifestWithTrustedKey)
		require.NoError(err)
		req := &userapi.SetManifestRequest{Manifest: m}
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)
		tr := history.Transition{
			ManifestHash: history.Digest(m),
		}
		prevTransitionHash := tr.Digest()
		req = &userapi.SetManifestRequest{Manifest: m, PreviousTransitionHash: prevTransitionHash[:]}
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)
		state, err := coordinator.guard.GetState(t.Context())
		require.NoError(err)
		// Repeating the request, e.g. after the response got lost, doesn't make another transition.
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)
		repeatedState, err := coordinator.guard.GetState(t.Context())
		require.NoError(err)
		require.Equal(state.LatestTransition().TransitionHash, repeatedState.LatestTransition().TransitionHash)
		// Another manifest at the outdated transition is rejected.
		req = &userapi.SetManifestRequest{Manifest: append(m, ' '), PreviousTransitionHash: prevTransitionHash[:]}
		_, err = coordinator.SetManifest(ctx, req)
		require.ErrorIs(err, ErrTransitionMismatch)
	})

	t.Run("signed manifest update", func(t *testing.T) {
		require := require.New(t)

		coordinator := newCoordinator()
		ctx := rpcContext(t.Context(), nil)
		m, err := json.Marshal(manifestWithTrustedKey)
		require.NoError(err)
		tr := history.Transition{
			ManifestHash: history.Digest(m),
		}
		nextTransitionHash := tr.Digest()
		signBlob := history.Digest(hex.AppendEncode(nil, nextTransitionHash[:]))
		sig, err := ecdsa.SignASN1(rand.Reader, trustedKey, signBlob[:])
		require.NoError(err)
		req := &userapi.SetManifestRequest{
			Manifest:  m,
			Signature: sig,
		}
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)
		tr = history.Transition{
			ManifestHash:           history.Digest(m),
			PreviousTransitionHash: nextTransitionHash,
		}
		nextTransitionHash = tr.Digest()
		signBlob = history.Digest(hex.AppendEncode(nil, nextTransitionHash[:]))
		sig, err = ecdsa.SignASN1(rand.Reader, trustedKey, signBlob[:])
		require.NoError(err)
		req = &userapi.SetManifestRequest{
			Manifest:  m,
			Signature: sig,
		}
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)
	})
}

func TestInitialManifestAuthorization(t *testing.T) {
	trustedKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[0])
	untrustedKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[1])
	withKey, err := json.Marshal(manifestWithWorkloadOwnerKey(trustedKey))
	require.NoError(t, err)
	withoutKey, err := json.Marshal(manifestWithWorkloadOwnerKey(nil))
	require.NoError(t, err)
	// The listed key is valid hex, but not a public key.
	withMalformedKey, err := json.Marshal(&manifest.Manifest{WorkloadOwnerPubKeys: []manifest.HexString{"0102"}})
	require.NoError(t, err)

	sign := func(key *ecdsa.PrivateKey, manifest []byte, previous [history.HashSize]byte) []byte {
		tr := &history.Transition{ManifestHash: history.Digest(manifest), PreviousTransitionHash: previous}
		digest := history.Digest(tr.OwnerSigningMessage())
		sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
		require.NoError(t, err)
		return sig
	}

	for name, tc := range map[string]struct {
		manifest  []byte
		peerKey   *ecdsa.PrivateKey
		signature []byte
		// previous is the previous transition hash of the request, nil for none.
		previous   []byte
		wantGRPC   codes.Code
		wantSigned codes.Code
	}{
		"without keys, unauthenticated": {
			manifest: withoutKey,
		},
		"without keys, peer present": {
			manifest: withoutKey,
			peerKey:  trustedKey,
		},
		"without keys, signed": {
			manifest:   withoutKey,
			signature:  sign(trustedKey, withoutKey, [history.HashSize]byte{}),
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"with keys, unauthenticated": {
			manifest:   withKey,
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"with keys, peer with listed key": {
			manifest:   withKey,
			peerKey:    trustedKey,
			wantSigned: codes.PermissionDenied,
		},
		"with keys, peer with unlisted key": {
			manifest:   withKey,
			peerKey:    untrustedKey,
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"with keys, signed by listed key": {
			manifest:  withKey,
			signature: sign(trustedKey, withKey, [history.HashSize]byte{}),
		},
		"with keys, signed by unlisted key": {
			manifest:   withKey,
			signature:  sign(untrustedKey, withKey, [history.HashSize]byte{}),
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"with keys, signed by unlisted key, peer with listed key": {
			manifest:   withKey,
			peerKey:    trustedKey,
			signature:  sign(untrustedKey, withKey, [history.HashSize]byte{}),
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"malformed key, unauthenticated": {
			manifest:   withMalformedKey,
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"malformed key, signed": {
			manifest:   withMalformedKey,
			signature:  sign(trustedKey, withMalformedKey, [history.HashSize]byte{}),
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
		"with keys, signed, but previous transition hash isn't zero": {
			manifest:   withKey,
			signature:  sign(trustedKey, withKey, [history.HashSize]byte{}),
			previous:   []byte("previous"),
			wantGRPC:   codes.FailedPrecondition,
			wantSigned: codes.FailedPrecondition,
		},
		"with keys, signed over another previous transition": {
			manifest:   withKey,
			signature:  sign(trustedKey, withKey, history.Digest([]byte("previous"))),
			wantGRPC:   codes.PermissionDenied,
			wantSigned: codes.PermissionDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for api, set := range map[string]func(*Server, context.Context, *userapi.SetManifestRequest) error{
				"gRPC": func(s *Server, ctx context.Context, req *userapi.SetManifestRequest) error {
					_, err := s.SetManifest(ctx, req)
					return err
				},
				"signed": func(s *Server, ctx context.Context, req *userapi.SetManifestRequest) error {
					_, _, err := s.SetManifestSigned(ctx, 1, req)
					return err
				},
			} {
				t.Run(api, func(t *testing.T) {
					want := tc.wantGRPC
					if api == "signed" {
						want = tc.wantSigned
					}
					err := set(newCoordinator(), rpcContext(t.Context(), tc.peerKey), &userapi.SetManifestRequest{
						Manifest:               tc.manifest,
						Signature:              tc.signature,
						PreviousTransitionHash: tc.previous,
					})
					require.Equal(t, want, status.Code(err), "error: %v", err)
				})
			}
		})
	}
}

func TestSetManifestSigned(t *testing.T) {
	trustedKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[0])
	untrustedKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[1])
	withKey, err := json.Marshal(manifestWithWorkloadOwnerKey(trustedKey))
	require.NoError(t, err)

	sign := func(key *ecdsa.PrivateKey, manifest []byte, previous [history.HashSize]byte) []byte {
		tr := &history.Transition{ManifestHash: history.Digest(manifest), PreviousTransitionHash: previous}
		digest := history.Digest(tr.OwnerSigningMessage())
		sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
		require.NoError(t, err)
		return sig
	}
	initialTransition := (&history.Transition{ManifestHash: history.Digest(withKey)}).Digest()

	for name, tc := range map[string]struct {
		initial  []byte
		peerKey  *ecdsa.PrivateKey
		req      *userapi.SetManifestRequest
		wantCode codes.Code
	}{
		"update needs a signature": {
			initial:  withKey,
			peerKey:  trustedKey,
			req:      &userapi.SetManifestRequest{Manifest: withKey},
			wantCode: codes.PermissionDenied,
		},
		"update signed by the key of the manifest in force": {
			initial: withKey,
			req:     &userapi.SetManifestRequest{Manifest: withKey, Signature: sign(trustedKey, withKey, initialTransition)},
		},
		"update signed over the wrong previous transition": {
			initial:  withKey,
			req:      &userapi.SetManifestRequest{Manifest: withKey, Signature: sign(trustedKey, withKey, [history.HashSize]byte{})},
			wantCode: codes.PermissionDenied,
		},
		"update signed by another key": {
			initial:  withKey,
			req:      &userapi.SetManifestRequest{Manifest: withKey, Signature: sign(untrustedKey, withKey, initialTransition)},
			wantCode: codes.PermissionDenied,
		},
		"null manifest": {
			req:      &userapi.SetManifestRequest{Manifest: []byte("null")},
			wantCode: codes.InvalidArgument,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			coordinator := newCoordinator()
			if tc.initial != nil {
				_, err := coordinator.SetManifest(rpcContext(t.Context(), trustedKey), &userapi.SetManifestRequest{Manifest: tc.initial})
				require.NoError(err)
			}

			resp, state, err := coordinator.SetManifestSigned(rpcContext(t.Context(), tc.peerKey), 1, tc.req)
			if tc.wantCode != codes.OK {
				require.Equal(tc.wantCode, status.Code(err))
				if tc.wantCode == codes.PermissionDenied && tc.req.Signature != nil {
					require.ErrorIs(err, ErrInvalidSignature)
				}
				return
			}
			require.NoError(err)
			require.Equal(state.CA().GetRootCACert(), resp.RootCA)
			require.Equal(state.CA().GetMeshCACert(), resp.MeshCA)
			require.Equal(tc.req.Manifest, state.ManifestBytes())
			wantTransition := (&history.Transition{ManifestHash: history.Digest(tc.req.Manifest)}).Digest()
			if tc.initial != nil {
				wantTransition = (&history.Transition{ManifestHash: history.Digest(tc.req.Manifest), PreviousTransitionHash: initialTransition}).Digest()
			}
			require.Equal(wantTransition, state.LatestTransition().TransitionHash)
			require.Equal(tc.initial == nil, resp.SeedSharesDoc != nil)
		})
	}
}

func TestGetManifests(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	coordinator := newCoordinator()

	ctx := t.Context()
	resp, err := coordinator.GetManifests(ctx, &userapi.GetManifestsRequest{})
	require.Equal(codes.FailedPrecondition, status.Code(err))
	assert.Nil(resp)

	m := &manifest.Manifest{}
	m.Policies = map[manifest.HexString]manifest.PolicyEntry{
		manifest.HexString("ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"): {SANs: []string{"a1", "a2"}, WorkloadSecretID: "a3"},
		manifest.HexString("3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d"): {SANs: []string{"b1", "b2"}, WorkloadSecretID: "b3"},
	}
	manifestBytes, err := json.Marshal(m)
	require.NoError(err)

	req := &userapi.SetManifestRequest{
		Manifest: manifestBytes,
		Policies: [][]byte{
			[]byte("a"),
			[]byte("b"),
		},
	}
	setResp, err := coordinator.SetManifest(ctx, req)
	require.NoError(err)
	assert.NotNil(setResp)

	resp, err = coordinator.GetManifests(ctx, &userapi.GetManifestsRequest{})

	require.NoError(err)
	assert.Equal("system:coordinator:root", parsePEMCertificate(t, resp.RootCA).Subject.CommonName)
	assert.Equal("system:coordinator:intermediate", parsePEMCertificate(t, resp.MeshCA).Subject.CommonName)
	assert.Len(resp.Policies, len(m.Policies))
}

func TestRecovery(t *testing.T) {
	var seed [32]byte
	var salt [32]byte
	testCases := []struct {
		name         string
		seed         *[]byte
		salt         *[]byte
		force        bool
		unauthorized bool
		peers        []string
		peersErr     error
		wantCode     codes.Code
		wantMessage  string
	}{
		{
			name:        "empty seed",
			seed:        new([]byte),
			wantCode:    codes.InvalidArgument,
			wantMessage: "seed must be",
		},
		{
			name:        "empty salt",
			salt:        new([]byte),
			wantCode:    codes.InvalidArgument,
			wantMessage: "salt must be",
		},
		{
			name:        "short seed",
			seed:        new(seed[:16]),
			wantCode:    codes.InvalidArgument,
			wantMessage: "seed must be",
		},
		{
			name:        "short salt",
			salt:        new(salt[:16]),
			wantCode:    codes.InvalidArgument,
			wantMessage: "salt must be",
		},
		{
			name:        "peer available",
			peers:       []string{"192.0.2.2"},
			wantCode:    codes.FailedPrecondition,
			wantMessage: "peers are available",
		},
		{
			name:        "peer discovery broken",
			peersErr:    assert.AnError,
			wantCode:    codes.Internal,
			wantMessage: assert.AnError.Error(),
		},
		{
			name:         "unauthorized with peers available",
			unauthorized: true,
			peers:        []string{"192.0.2.2"},
			wantCode:     codes.PermissionDenied,
		},
		{
			name:     "peer available but forced",
			force:    true,
			peers:    []string{"192.0.2.2"},
			wantCode: codes.OK,
		},
		{
			name:     "peer discovery broken but forced",
			force:    true,
			peersErr: assert.AnError,
			wantCode: codes.OK,
		},
		{
			name:     "normal values",
			wantCode: codes.OK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			logger := slog.Default()
			fs := afero.NewMemMapFs()
			store := aferostore.New(&afero.Afero{Fs: fs})
			hist := history.NewWithStore(slog.Default(), store)
			auth := stateguard.New(hist, prometheus.NewRegistry(), logger)
			discovery := &stubDiscovery{
				peers: tc.peers,
				err:   tc.peersErr,
			}
			a := New(logger, auth, discovery)

			manifestBytes, policies := newManifestWithSeedshareOwner(t)

			req := &userapi.SetManifestRequest{
				Manifest: manifestBytes,
				Policies: policies,
			}
			resp, err := a.SetManifest(ownerContext(t), req)
			require.NoError(err)
			require.Len(resp.SeedSharesDoc.SeedShares, 1)
			seedShareOwnerKey := testkeys.RSA(t)
			seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, resp.SeedSharesDoc.SeedShares[0])
			require.NoError(err)

			recoverReq := &userapi.RecoverRequest{
				Seed:  seed,
				Salt:  resp.SeedSharesDoc.Salt,
				Force: tc.force,
			}
			// Override with test case data, if present.
			if tc.seed != nil {
				recoverReq.Seed = *tc.seed
			}
			if tc.salt != nil {
				recoverReq.Salt = *tc.salt
			}

			// Simulate a restarted Coordinator.
			a.guard = stateguard.New(hist, prometheus.NewRegistry(), slog.Default())
			_, err = a.GetManifests(t.Context(), nil)
			require.ErrorContains(err, ErrNeedsRecovery.Error())
			var callerKey crypto.PrivateKey = seedShareOwnerKey
			if tc.unauthorized {
				callerKey = testkeys.ECDSA(t)
			}
			_, err = a.Recover(rpcContext(t.Context(), callerKey), recoverReq)
			require.Equal(tc.wantCode, status.Code(err), "actual error: %v", err)
			if tc.wantMessage != "" {
				require.ErrorContains(err, tc.wantMessage)
			}
		})
	}
}

// TestRecoveryFlow exercises the recovery flow's expected path.
func TestRecoveryFlow(t *testing.T) {
	require := require.New(t)

	// 1. A Coordinator is created from empty state.

	logger := slog.Default()
	fs := afero.NewMemMapFs()
	store := aferostore.New(&afero.Afero{Fs: fs})
	hist := history.NewWithStore(slog.Default(), store)
	auth := stateguard.New(hist, prometheus.NewRegistry(), logger)
	a := New(logger, auth, &stubDiscovery{})

	// 2. A manifest is set and the returned seed is recorded.
	manifestBytes, policies := newManifestWithSeedshareOwner(t)

	req := &userapi.SetManifestRequest{
		Manifest: manifestBytes,
		Policies: policies,
	}
	resp1, err := a.SetManifest(ownerContext(t), req)
	require.NoError(err)
	require.NotNil(resp1)
	seedSharesDoc := resp1.GetSeedSharesDoc()
	require.NotNil(seedSharesDoc)
	seedShares := seedSharesDoc.GetSeedShares()
	require.Len(seedShares, 1)

	seedShareOwnerKey := testkeys.RSA(t)
	seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, seedShares[0])
	require.NoError(err)

	recoverReq := &userapi.RecoverRequest{
		Seed: seed,
		Salt: seedSharesDoc.GetSalt(),
	}

	ctx := rpcContext(t.Context(), seedShareOwnerKey)

	// Recovery on this Coordinator should fail now that a manifest is set.
	_, err = a.Recover(ctx, recoverReq)
	require.ErrorContains(err, ErrAlreadyRecovered.Error())

	// 3. A new Coordinator is created with the existing history.
	// GetManifests and SetManifest are expected to fail.

	a.guard = stateguard.New(hist, prometheus.NewRegistry(), slog.Default())
	_, err = a.SetManifest(ownerContext(t), req)
	require.ErrorContains(err, ErrNeedsRecovery.Error())

	_, err = a.GetManifests(t.Context(), &userapi.GetManifestsRequest{})
	require.ErrorContains(err, ErrNeedsRecovery.Error())

	// 4. Recovery is called.
	_, err = a.Recover(ctx, recoverReq)
	require.NoError(err)

	// 5. Coordinator should be operational and know about the latest manifest.
	resp, err := a.GetManifests(t.Context(), &userapi.GetManifestsRequest{})
	require.NoError(err)
	require.NotNil(resp)
	require.Len(resp.Manifests, 1)
	require.Equal([][]byte{manifestBytes}, resp.Manifests)

	// Recover on a recovered Guard should fail.
	_, err = a.Recover(ctx, recoverReq)
	require.Error(err)
}

// TestMinimumAPIVersionPin verifies that the gRPC API can't set a manifest pinning a minimum API
// version, and that such a manifest locks out the gRPC API, including recovery.
func TestMinimumAPIVersionPin(t *testing.T) {
	require := require.New(t)

	logger := slog.Default()
	store := aferostore.New(&afero.Afero{Fs: afero.NewMemMapFs()})
	hist := history.NewWithStore(logger, store)
	guard := stateguard.New(hist, prometheus.NewRegistry(), logger)
	a := New(logger, guard, &stubDiscovery{})

	manifestBytes, policies := newManifestWithSeedshareOwner(t)
	var mnfst manifest.Manifest
	require.NoError(json.Unmarshal(manifestBytes, &mnfst))
	mnfst.MinimumAPIVersion = "v1"
	pinnedManifestBytes, err := json.Marshal(mnfst)
	require.NoError(err)
	pinnedReq := &userapi.SetManifestRequest{Manifest: pinnedManifestBytes, Policies: policies}

	requireTooOld := func(err error) {
		t.Helper()
		require.ErrorIs(err, ErrAPIVersionTooOld)
		require.Equal(codes.FailedPrecondition, status.Code(err))
	}

	// Setting a pin via gRPC would lock out manifest management, neither initially nor as an update.
	_, err = a.SetManifest(ownerContext(t), pinnedReq)
	requireTooOld(err)
	resp, err := a.SetManifest(ownerContext(t), &userapi.SetManifestRequest{Manifest: manifestBytes, Policies: policies})
	require.NoError(err)
	_, err = a.SetManifest(ownerContext(t), pinnedReq)
	requireTooOld(err)

	// Pin the manifest bypassing the gRPC API, as a versioned API would.
	state, err := guard.GetState(t.Context())
	require.NoError(err)
	_, err = guard.UpdateState(t.Context(), state, state.SeedEngine(), pinnedManifestBytes, policies)
	require.NoError(err)

	_, err = a.SetManifest(ownerContext(t), &userapi.SetManifestRequest{Manifest: manifestBytes, Policies: policies})
	requireTooOld(err)
	_, err = a.GetManifests(t.Context(), &userapi.GetManifestsRequest{})
	requireTooOld(err)

	// Recovery is locked out as well, but possible with an API version the pin admits.
	seedShareOwnerKey := testkeys.RSA(t)
	seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, resp.GetSeedSharesDoc().GetSeedShares()[0])
	require.NoError(err)
	a.guard = stateguard.New(hist, prometheus.NewRegistry(), logger)
	recoverReq := &userapi.RecoverRequest{Seed: seed, Salt: resp.GetSeedSharesDoc().GetSalt()}
	_, err = a.Recover(rpcContext(t.Context(), seedShareOwnerKey), recoverReq)
	requireTooOld(err)
	digest := sha256.Sum256([]byte("digest"))
	signature, err := manifest.SignSeedshareOwnerDigest(seedShareOwnerKey, digest[:])
	require.NoError(err)
	_, err = a.RecoverSigned(t.Context(), 0, recoverReq, digest[:], signature)
	requireTooOld(err)
	_, err = a.RecoverSigned(t.Context(), 1, recoverReq, digest[:], signature)
	require.NoError(err)

	_, err = a.GetManifests(t.Context(), &userapi.GetManifestsRequest{})
	requireTooOld(err)
}

func TestRecoverSigned(t *testing.T) {
	seedShareOwnerKey := testkeys.RSA(t)
	otherKey := testkeys.New[rsa.PrivateKey](t, testkeys.RSA2048Keys[1])
	digest := sha256.Sum256([]byte("digest"))
	otherDigest := sha256.Sum256([]byte("other digest"))
	sign := func(key *rsa.PrivateKey, digest [sha256.Size]byte) []byte {
		signature, err := manifest.SignSeedshareOwnerDigest(key, digest[:])
		require.NoError(t, err)
		return signature
	}

	for name, tc := range map[string]struct {
		signature []byte
		wantErr   bool
	}{
		"signed by the seed share owner": {signature: sign(seedShareOwnerKey, digest)},
		"no signature":                   {wantErr: true},
		"signed by another key":          {signature: sign(otherKey, digest), wantErr: true},
		"signed over another digest":     {signature: sign(seedShareOwnerKey, otherDigest), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			logger := slog.Default()
			hist := history.NewWithStore(logger, aferostore.New(&afero.Afero{Fs: afero.NewMemMapFs()}))
			a := New(logger, stateguard.New(hist, prometheus.NewRegistry(), logger), &stubDiscovery{})

			manifestBytes, policies := newManifestWithSeedshareOwner(t)
			resp, err := a.SetManifest(ownerContext(t), &userapi.SetManifestRequest{Manifest: manifestBytes, Policies: policies})
			require.NoError(err)
			seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, resp.SeedSharesDoc.SeedShares[0])
			require.NoError(err)

			// Simulate a restarted Coordinator.
			a.guard = stateguard.New(hist, prometheus.NewRegistry(), logger)
			state, err := a.RecoverSigned(t.Context(), 1, &userapi.RecoverRequest{Seed: seed, Salt: resp.SeedSharesDoc.Salt}, digest[:], tc.signature)
			if tc.wantErr {
				require.ErrorIs(err, ErrInvalidSignature)
				require.Equal(codes.PermissionDenied, status.Code(err))
				_, err = a.guard.GetState(t.Context())
				require.ErrorIs(err, stateguard.ErrStaleState)
				return
			}
			require.NoError(err)
			require.NotNil(state)
			current, err := a.guard.GetState(t.Context())
			require.NoError(err)
			require.Equal(state, current)
		})
	}
}

func TestRepeatedSetManifest(t *testing.T) {
	ownerKey := testkeys.ECDSA(t)
	otherKey := testkeys.New[ecdsa.PrivateKey](t, testkeys.ECDSAP384Keys[1])
	seedShareOwnerKey := testkeys.RSA(t)
	manifestBytes, policies := newManifestWithSeedshareOwner(t)
	var mnfst manifest.Manifest
	require.NoError(t, json.Unmarshal(manifestBytes, &mnfst))
	otherPolicy := []byte("=== OTHER REGO ===")
	otherPolicyHash := history.Digest(otherPolicy)
	mnfst.Policies[manifest.NewHexString(otherPolicyHash[:])] = manifest.PolicyEntry{SANs: []string{"other"}, WorkloadSecretID: "other"}
	updateBytes, err := json.Marshal(mnfst)
	require.NoError(t, err)
	updatePolicies := append(slices.Clone(policies), otherPolicy)

	initialTransition := (&history.Transition{ManifestHash: history.Digest(manifestBytes)}).Digest()
	sign := func(key *ecdsa.PrivateKey, manifest []byte, previous [history.HashSize]byte) []byte {
		digest := history.Digest((&history.Transition{ManifestHash: history.Digest(manifest), PreviousTransitionHash: previous}).OwnerSigningMessage())
		sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
		require.NoError(t, err)
		return sig
	}
	initialReq := func() *userapi.SetManifestRequest {
		return &userapi.SetManifestRequest{
			Manifest:               manifestBytes,
			Policies:               policies,
			PreviousTransitionHash: make([]byte, history.HashSize),
			Signature:              sign(ownerKey, manifestBytes, [history.HashSize]byte{}),
		}
	}
	updateReq := func() *userapi.SetManifestRequest {
		return &userapi.SetManifestRequest{
			Manifest:               updateBytes,
			Policies:               updatePolicies,
			PreviousTransitionHash: initialTransition[:],
			Signature:              sign(ownerKey, updateBytes, initialTransition),
		}
	}

	for name, tc := range map[string]struct {
		// setup are the requests made before, the last one of them is the one that's repeated.
		setup []*userapi.SetManifestRequest
		req   *userapi.SetManifestRequest

		wantCode           codes.Code
		wantSeedShares     bool
		wantHistoryEntries int
	}{
		"repeated initial manifest": {
			setup:              []*userapi.SetManifestRequest{initialReq()},
			req:                initialReq(),
			wantSeedShares:     true,
			wantHistoryEntries: 1,
		},
		"repeated update": {
			setup:              []*userapi.SetManifestRequest{initialReq(), updateReq()},
			req:                updateReq(),
			wantHistoryEntries: 2,
		},
		"repeated initial manifest without authorization": {
			setup: []*userapi.SetManifestRequest{initialReq()},
			req: &userapi.SetManifestRequest{
				Manifest:               manifestBytes,
				Policies:               policies,
				PreviousTransitionHash: make([]byte, history.HashSize),
			},
			wantCode: codes.PermissionDenied,
		},
		"repeated update signed by another key": {
			setup: []*userapi.SetManifestRequest{initialReq(), updateReq()},
			req: &userapi.SetManifestRequest{
				Manifest:               updateBytes,
				Policies:               updatePolicies,
				PreviousTransitionHash: initialTransition[:],
				Signature:              sign(otherKey, updateBytes, initialTransition),
			},
			wantCode: codes.PermissionDenied,
		},
		"repeated update without all policies": {
			setup: []*userapi.SetManifestRequest{initialReq(), updateReq()},
			req: &userapi.SetManifestRequest{
				Manifest:               updateBytes,
				Policies:               policies,
				PreviousTransitionHash: initialTransition[:],
				Signature:              sign(ownerKey, updateBytes, initialTransition),
			},
			wantHistoryEntries: 2,
		},
		"update repeated after another transition": {
			setup: []*userapi.SetManifestRequest{initialReq(), updateReq(), {
				Manifest:               updateBytes,
				Policies:               updatePolicies,
				PreviousTransitionHash: nil,
			}},
			req:      updateReq(),
			wantCode: codes.PermissionDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for api, set := range map[string]func(*Server, context.Context, *userapi.SetManifestRequest) (*userapi.SetManifestResponse, error){
				"gRPC": func(s *Server, ctx context.Context, req *userapi.SetManifestRequest) (*userapi.SetManifestResponse, error) {
					return s.SetManifest(ctx, req)
				},
				"signed": func(s *Server, ctx context.Context, req *userapi.SetManifestRequest) (*userapi.SetManifestResponse, error) {
					resp, _, err := s.SetManifestSigned(ctx, 1, req)
					return resp, err
				},
			} {
				t.Run(api, func(t *testing.T) {
					require := require.New(t)

					coordinator := newCoordinator()
					var original *userapi.SetManifestResponse
					for _, setup := range tc.setup {
						// Set up via the gRPC API with the owner's client certificate, which authorizes any setup request.
						var err error
						original, err = coordinator.SetManifest(rpcContext(t.Context(), ownerKey), setup)
						require.NoError(err)
					}
					before, err := coordinator.guard.GetState(t.Context())
					require.NoError(err)

					resp, err := set(coordinator, t.Context(), tc.req)
					after, stateErr := coordinator.guard.GetState(t.Context())
					require.NoError(stateErr)
					require.Equal(before.LatestTransition().TransitionHash, after.LatestTransition().TransitionHash, "repetition must not make a transition")
					if tc.wantCode != codes.OK {
						require.Equal(tc.wantCode, status.Code(err), "error: %v", err)
						return
					}
					require.NoError(err)

					manifests, _, err := coordinator.guard.GetHistory(t.Context(), after)
					require.NoError(err)
					require.Len(manifests, tc.wantHistoryEntries)
					require.Equal(original.RootCA, resp.RootCA)
					require.Equal(original.MeshCA, resp.MeshCA)
					if !tc.wantSeedShares {
						require.Nil(resp.SeedSharesDoc)
						return
					}
					require.Equal(original.SeedSharesDoc.Salt, resp.SeedSharesDoc.Salt)
					require.Len(resp.SeedSharesDoc.SeedShares, len(original.SeedSharesDoc.SeedShares))
					originalSeed, err := manifest.DecryptSeedShare(seedShareOwnerKey, original.SeedSharesDoc.SeedShares[0])
					require.NoError(err)
					seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, resp.SeedSharesDoc.SeedShares[0])
					require.NoError(err)
					require.Equal(originalSeed, seed)
				})
			}
		})
	}

	t.Run("gRPC request without previous transition hash makes a new transition", func(t *testing.T) {
		require := require.New(t)

		coordinator := newCoordinator()
		ctx := rpcContext(t.Context(), ownerKey)
		req := &userapi.SetManifestRequest{Manifest: manifestBytes, Policies: policies}
		_, err := coordinator.SetManifest(ctx, req)
		require.NoError(err)
		_, err = coordinator.SetManifest(ctx, req)
		require.NoError(err)

		state, err := coordinator.guard.GetState(t.Context())
		require.NoError(err)
		manifests, _, err := coordinator.guard.GetHistory(t.Context(), state)
		require.NoError(err)
		require.Len(manifests, 2)
	})
}

// TestSetManifestSignedMinimumAPIVersion verifies that SetManifestSigned enforces the minimum API version pinned
// by the manifest in force, while the requested manifest may pin any version.
func TestSetManifestSignedMinimumAPIVersion(t *testing.T) {
	withPin := func(t *testing.T, manifestBytes []byte, pin string) []byte {
		var mnfst manifest.Manifest
		require.NoError(t, json.Unmarshal(manifestBytes, &mnfst))
		mnfst.MinimumAPIVersion = pin
		pinned, err := json.Marshal(mnfst)
		require.NoError(t, err)
		return pinned
	}

	for name, tc := range map[string]struct {
		currentPin   string
		requestedPin string
		wantTooOld   bool
		wantInvalid  bool
	}{
		"no pins":                       {},
		"current pin admits the caller": {currentPin: "v1"},
		"current pin rejects the caller": {
			currentPin: "v2",
			wantTooOld: true,
		},
		"requested pin newer than the caller": {requestedPin: "v2"},
		"requested pin invalid": {
			requestedPin: "vbogus",
			wantInvalid:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			logger := slog.Default()
			store := aferostore.New(&afero.Afero{Fs: afero.NewMemMapFs()})
			guard := stateguard.New(history.NewWithStore(logger, store), prometheus.NewRegistry(), logger)
			a := New(logger, guard, &stubDiscovery{})
			manifestBytes, policies := newManifestWithSeedshareOwner(t)

			_, err := a.SetManifest(ownerContext(t), &userapi.SetManifestRequest{Manifest: manifestBytes, Policies: policies})
			require.NoError(err)
			// Pin the manifest in force bypassing the API, as a concurrent update would, after the request
			// passed the HTTP API's version gate.
			state, err := guard.GetState(t.Context())
			require.NoError(err)
			state, err = guard.UpdateState(t.Context(), state, state.SeedEngine(), withPin(t, manifestBytes, tc.currentPin), policies)
			require.NoError(err)

			requested := withPin(t, manifestBytes, tc.requestedPin)
			tr := &history.Transition{ManifestHash: history.Digest(requested), PreviousTransitionHash: state.LatestTransition().TransitionHash}
			digest := history.Digest(tr.OwnerSigningMessage())
			sig, err := ecdsa.SignASN1(rand.Reader, testkeys.ECDSA(t), digest[:])
			require.NoError(err)

			_, _, err = a.SetManifestSigned(t.Context(), 1, &userapi.SetManifestRequest{Manifest: requested, Policies: policies, Signature: sig})
			if tc.wantInvalid {
				require.Equal(codes.InvalidArgument, status.Code(err), "error: %v", err)
				latest, err := guard.GetState(t.Context())
				require.NoError(err)
				require.Equal(state.LatestTransition().TransitionHash, latest.LatestTransition().TransitionHash, "the manifest must not be set")
				return
			}
			if tc.wantTooOld {
				require.ErrorIs(err, ErrAPIVersionTooOld)
				require.Equal(codes.FailedPrecondition, status.Code(err))
				return
			}
			require.NoError(err)
		})
	}
}

// TestRecoveryManifestSecurityMustMatchCoordinator verifies that recovery enforces the same
// security-level matching as setting a manifest.
func TestRecoveryManifestSecurityMustMatchCoordinator(t *testing.T) {
	testCases := []struct {
		name          string
		insecure      bool
		manifest      func(*testing.T) ([]byte, [][]byte)
		mismatchError error
	}{
		{
			name:          "secure manifest",
			manifest:      newManifestWithSeedshareOwner,
			mismatchError: ErrSecureNotAllowed,
		},
		{
			name:          "insecure manifest",
			insecure:      true,
			manifest:      newInsecureManifestWithSeedshareOwner,
			mismatchError: ErrInsecureNotAllowed,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			logger := slog.Default()
			fs := afero.NewMemMapFs()
			store := aferostore.New(&afero.Afero{Fs: fs})
			hist := history.NewWithStore(slog.Default(), store)
			coordinator := New(logger, stateguard.New(hist, prometheus.NewRegistry(), logger), &stubDiscovery{})
			if tc.insecure {
				coordinator.MakeInsecure()
			}

			manifestBytes, policies := tc.manifest(t)
			resp, err := coordinator.SetManifest(ownerContext(t), &userapi.SetManifestRequest{
				Manifest: manifestBytes,
				Policies: policies,
			})
			require.NoError(err)
			require.Len(resp.SeedSharesDoc.SeedShares, 1)
			seedShareOwnerKey := testkeys.RSA(t)
			seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, resp.SeedSharesDoc.SeedShares[0])
			require.NoError(err)

			recoverReq := &userapi.RecoverRequest{
				Seed: seed,
				Salt: resp.SeedSharesDoc.Salt,
			}
			ctx := rpcContext(t.Context(), seedShareOwnerKey)

			mismatched := New(logger, stateguard.New(hist, prometheus.NewRegistry(), logger), &stubDiscovery{})
			if !tc.insecure {
				mismatched.MakeInsecure()
			}
			_, err = mismatched.Recover(ctx, recoverReq)
			require.ErrorContains(err, tc.mismatchError.Error())

			matching := New(logger, stateguard.New(hist, prometheus.NewRegistry(), logger), &stubDiscovery{})
			if tc.insecure {
				matching.MakeInsecure()
			}
			_, err = matching.Recover(ctx, recoverReq)
			require.NoError(err)
		})
	}
}

// TestUserAPIConcurrent tests potential synchronization problems between the different
// gRPCs of the server.
func TestUserAPIConcurrent(t *testing.T) {
	newBaseManifest := func() *manifest.Manifest {
		return &manifest.Manifest{}
	}
	newManifestBytes := func(f func(*manifest.Manifest)) []byte {
		m := newBaseManifest()
		if f != nil {
			f(m)
		}
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return b
	}

	logger := slog.Default()
	fs := afero.NewBasePathFs(afero.NewOsFs(), t.TempDir())
	store := aferostore.New(&afero.Afero{Fs: fs})
	hist := history.NewWithStore(slog.Default(), store)
	auth := stateguard.New(hist, prometheus.NewRegistry(), logger)
	coordinator := New(logger, auth, &stubDiscovery{})

	setReq := &userapi.SetManifestRequest{
		Manifest: newManifestBytes(func(m *manifest.Manifest) {
			m.Policies = map[manifest.HexString]manifest.PolicyEntry{
				manifest.HexString("ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"): {SANs: []string{"a1", "a2"}, WorkloadSecretID: "a3"},
				manifest.HexString("3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d"): {SANs: []string{"b1", "b2"}, WorkloadSecretID: "b3"},
			}
		}),
		Policies: [][]byte{
			[]byte("a"),
			[]byte("b"),
		},
	}

	ctx := t.Context()
	wg := sync.WaitGroup{}

	set := func() {
		defer wg.Done()
		_, _ = coordinator.SetManifest(ctx, setReq)
	}
	get := func() {
		defer wg.Done()
		_, _ = coordinator.GetManifests(ctx, &userapi.GetManifestsRequest{})
	}

	wg.Add(12)
	go set()
	go set()
	go set()
	go get()
	go get()
	go get()
	go set()
	go set()
	go set()
	go get()
	go get()
	go get()
	wg.Wait()
}

func TestOutOfBandUpdates(t *testing.T) {
	require := require.New(t)
	store := newWatchableStore()
	hist := history.NewWithStore(slog.Default(), store)
	a := newCoordinatorWithWatcher(t, hist)

	// Set an initial manifest.
	manifestBytes, policies := newManifestWithSeedshareOwner(t)

	req := &userapi.SetManifestRequest{
		Manifest: manifestBytes,
		Policies: policies,
	}
	setManifestResp, err := a.SetManifest(ownerContext(t), req)
	require.NoError(err)

	// GetManifest should show that the watcher did not mark the state stale.
	getManifestResp, err := a.GetManifests(t.Context(), nil)
	require.NoError(err)
	require.Len(getManifestResp.Manifests, 1)
	require.Equal(manifestBytes, getManifestResp.Manifests[0])

	// Manipulate history directly
	state, err := a.guard.GetState(t.Context())
	require.NoError(err)
	key := state.SeedEngine().TransactionSigningKey()
	oldLatest, err := hist.GetLatest(&key.PublicKey)
	require.NoError(err)
	transition := &history.Transition{
		ManifestHash:           sha256.Sum256(manifestBytes),
		PreviousTransitionHash: oldLatest.TransitionHash,
	}
	transitionHash, err := hist.SetTransition(transition)
	require.NoError(err)
	nextLatest := &history.LatestTransition{
		TransitionHash: transitionHash,
	}
	require.NoError(hist.SetLatest(oldLatest, nextLatest, key))

	// Wait for the staleness to propagate.
	require.Eventually(func() bool {
		_, err := a.guard.GetState(t.Context())
		return errors.Is(err, stateguard.ErrStaleState)
	}, time.Second, 10*time.Millisecond)
	_, err = a.GetManifests(t.Context(), nil)
	require.ErrorContains(err, ErrNeedsRecovery.Error())

	// Recovery should succeed.
	seedShareOwnerKey := testkeys.RSA(t)
	seed, err := manifest.DecryptSeedShare(seedShareOwnerKey, setManifestResp.GetSeedSharesDoc().GetSeedShares()[0])
	require.NoError(err)

	recoverReq := &userapi.RecoverRequest{
		Seed: seed,
		Salt: setManifestResp.GetSeedSharesDoc().GetSalt(),
	}
	_, err = a.Recover(rpcContext(t.Context(), seedShareOwnerKey), recoverReq)
	require.NoError(err)
}

func TestStoreRaces(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	log := slog.Default()

	store := newWatchableStore()
	hist := history.NewWithStore(log, store)
	coordinators := make([]*Server, 10)
	for i := range coordinators {
		coordinator := newCoordinatorWithWatcher(t, hist)
		coordinators[i] = coordinator
	}

	for i, coordinator := range coordinators {
		_, err := coordinator.GetManifests(ctx, nil)
		assert.ErrorContains(t, err, ErrNoManifest.Error(), "coordinator-%d", i)
	}

	passiveCoordinator := newCoordinatorWithWatcher(t, hist)
	_, err := passiveCoordinator.GetManifests(ctx, nil)
	assert.ErrorContains(t, err, ErrNoManifest.Error())

	seedshareOwnerKey := testkeys.RSA(t)
	workloadOwnerKey := testkeys.ECDSA(t)

	manifestBytes, err := json.Marshal(&manifest.Manifest{
		WorkloadOwnerPubKeys:  []manifest.HexString{manifest.MarshalWorkloadOwnerPubKey(&workloadOwnerKey.PublicKey)},
		SeedshareOwnerPubKeys: []manifest.HexString{manifest.MarshalSeedShareOwnerKey(&seedshareOwnerKey.PublicKey)},
	})
	require.NoError(err)
	req := &userapi.SetManifestRequest{
		Manifest: manifestBytes,
	}

	var seed, salt []byte
	t.Run("parallel initial SetManifest calls", func(t *testing.T) {
		assert := assert.New(t)

		wg := sync.WaitGroup{}
		wg.Add(len(coordinators))

		errs := make(chan error, len(coordinators))
		var seedSharesDoc *userapi.SeedShareDocument
		for _, coordinator := range coordinators {
			go func() {
				resp, err := coordinator.SetManifest(rpcContext(ctx, workloadOwnerKey), req)
				errs <- err
				if err == nil {
					seedSharesDoc = resp.GetSeedSharesDoc()
				}
				wg.Done()
			}()
		}
		wg.Wait()
		close(errs)

		nonNil := 0
		for err := range errs {
			if err != nil {
				nonNil++
				// The exact error returned may be different, depending on where in the SetManifest
				// path we detected the concurrent modification (concurrent access to store or
				// staleness update by watcher. Accept that any error is returned for now.
			}
		}
		assert.Equal(len(coordinators)-1, nonNil, "exactly one call should have succeeded")
		assert.NotNil(seedSharesDoc)
		salt = seedSharesDoc.Salt
		assert.Len(seedSharesDoc.SeedShares, 1)
		seed, err = manifest.DecryptSeedShare(seedshareOwnerKey, seedSharesDoc.SeedShares[0])
		assert.NoError(err)
	})

	assert.EventuallyWithT(t, func(t *assert.CollectT) {
		assert := assert.New(t)
		nonNil := 0
		for i, coordinator := range append(coordinators, passiveCoordinator) {
			_, err := coordinator.GetManifests(ctx, nil)
			if err == nil {
				continue
			}
			assert.ErrorContains(err, ErrNeedsRecovery.Error(), "coordinator-%d", i)
			nonNil++
		}
		assert.Equal(len(coordinators), nonNil)
	}, time.Second, 10*time.Millisecond, "coordinators without state must enter recovery mode")

	t.Run("recover coordinators", func(t *testing.T) {
		ctx := rpcContext(t.Context(), seedshareOwnerKey)
		req := &userapi.RecoverRequest{
			Seed: seed,
			Salt: salt,
		}
		for i, coordinator := range append(coordinators, passiveCoordinator) {
			_, err := coordinator.Recover(ctx, req)
			if err != nil {
				assert.ErrorContains(t, err, ErrAlreadyRecovered.Error(), "coordinator-%d", i)
			}
		}
	})

	t.Run("parallel SetManifest calls on initialized coordinators", func(t *testing.T) {
		ctx := rpcContext(t.Context(), workloadOwnerKey)
		assert := assert.New(t)

		wg := sync.WaitGroup{}
		wg.Add(len(coordinators))

		errs := make(chan error, len(coordinators))
		for _, coordinator := range coordinators {
			go func() {
				_, err := coordinator.SetManifest(ctx, req)
				errs <- err
				wg.Done()
			}()
		}
		wg.Wait()
		close(errs)

		nonNil := 0
		for err := range errs {
			if err != nil {
				nonNil++
			}
		}
		assert.Equal(len(coordinators)-1, nonNil, "exactly one call should have succeeded")
	})

	assert.EventuallyWithT(t, func(t *assert.CollectT) {
		assert := assert.New(t)
		nonNil := 0
		for i, coordinator := range append(coordinators, passiveCoordinator) {
			_, err := coordinator.GetManifests(ctx, nil)
			if err == nil {
				continue
			}
			assert.ErrorContains(err, ErrNeedsRecovery.Error(), "coordinator-%d", i)
			nonNil++
		}
		assert.Equal(len(coordinators), nonNil)
	}, time.Second, 300*time.Millisecond, "coordinators with stale state must enter recovery mode")
}

func TestNotificationRaces(t *testing.T) {
	require := require.New(t)

	store := newWatchableStore()
	hist := history.NewWithStore(slog.Default(), store)

	a := newCoordinatorWithWatcher(t, hist)

	// Wait for the first watch call, then swap out the channel so that we control the notifications.
	expectedKey := "transitions/latest"
	select {
	case key := <-store.watchCalled:
		require.Equal(expectedKey, key)
	case <-time.After(time.Second):
		require.Fail("watcher never registered with store")
	}
	store.mu.Lock()
	watchedChs, ok := store.watchers[expectedKey]
	require.True(ok)
	require.Len(watchedChs, 1)
	watchedCh := watchedChs[0]
	notifiedCh := make(chan []byte, 1)
	watchedChs[0] = notifiedCh
	store.mu.Unlock()

	// Set two manifests, but don't send notifications yet.
	seedshareOwnerKey := testkeys.RSA(t)
	workloadOwnerKey := testkeys.ECDSA(t)

	manifestBytes, err := json.Marshal(&manifest.Manifest{
		WorkloadOwnerPubKeys:  []manifest.HexString{manifest.MarshalWorkloadOwnerPubKey(&workloadOwnerKey.PublicKey)},
		SeedshareOwnerPubKeys: []manifest.HexString{manifest.MarshalSeedShareOwnerKey(&seedshareOwnerKey.PublicKey)},
	})
	require.NoError(err)
	req := &userapi.SetManifestRequest{
		Manifest: manifestBytes,
	}
	var transitions [][]byte
	for i := range 2 {
		_, err := a.SetManifest(rpcContext(t.Context(), workloadOwnerKey), req)
		require.NoErrorf(err, "SetManifest call %d", i)
		transitions = append(transitions, <-notifiedCh)
	}
	state, err := a.guard.GetState(t.Context())
	require.NoError(err)
	require.NotNil(state)

	// The manifest is now two steps ahead of the watcher. Verify that it's not marked stale by
	// the notifications arriving late.
	for i, transition := range transitions {
		watchedCh <- transition
		require.Neverf(func() bool {
			_, err := a.guard.GetState(t.Context())
			return err != nil
		}, 10*time.Millisecond, time.Millisecond, "notification %d", i)
	}
}

func newCoordinator() *Server {
	return newCoordinatorWithRegistry(prometheus.NewRegistry())
}

func newCoordinatorWithRegistry(reg *prometheus.Registry) *Server {
	logger := slog.Default()
	fs := afero.NewMemMapFs()
	store := aferostore.New(&afero.Afero{Fs: fs})
	hist := history.NewWithStore(slog.Default(), store)
	auth := stateguard.New(hist, reg, logger)
	return New(logger, auth, &stubDiscovery{})
}

func newInsecureManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	mnfst := &manifest.Manifest{}
	mnfst.ReferenceValues.SNP = []manifest.SNPReferenceValues{
		{Platform: "Metal-QEMU-Insecure"},
	}
	return mnfst
}

func newInsecureManifestWithSeedshareOwner(t *testing.T) ([]byte, [][]byte) {
	t.Helper()
	policy := []byte("=== SOME REGO HERE ===")
	policyHash := sha256.Sum256(policy)
	policyHashHex := manifest.NewHexString(policyHash[:])

	mnfst := newInsecureManifest(t)
	mnfst.Policies = map[manifest.HexString]manifest.PolicyEntry{
		policyHashHex: {
			SANs:             []string{"test"},
			WorkloadSecretID: "test2",
			Role:             manifest.RoleCoordinator,
		},
	}
	seedShareOwnerKey := testkeys.RSA(t)
	mnfst.SeedshareOwnerPubKeys = []manifest.HexString{manifest.MarshalSeedShareOwnerKey(&seedShareOwnerKey.PublicKey)}
	mnfstBytes, err := json.Marshal(mnfst)
	require.NoError(t, err)
	return mnfstBytes, [][]byte{policy}
}

func newMixedManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	mnfst := &manifest.Manifest{}
	mnfst.ReferenceValues.SNP = []manifest.SNPReferenceValues{
		{Platform: "Metal-QEMU-Insecure"},
		{Platform: "Metal-QEMU-SNP"},
	}
	return mnfst
}

func newCoordinatorWithWatcher(t *testing.T, hist *history.History) *Server {
	t.Helper()
	logger := slog.Default()
	auth := stateguard.New(hist, prometheus.NewRegistry(), logger)
	coordinator := New(logger, auth, &stubDiscovery{})

	ctx, cancel := context.WithCancel(t.Context())
	doneCh := make(chan struct{})
	go func() {
		_ = auth.WatchHistory(ctx)
		close(doneCh)
	}()
	t.Cleanup(func() {
		cancel()
		<-doneCh
	})

	return coordinator
}

func newManifestWithSeedshareOwner(t *testing.T) ([]byte, [][]byte) {
	t.Helper()
	policy := []byte("=== SOME REGO HERE ===")
	policyHash := sha256.Sum256(policy)
	policyHashHex := manifest.NewHexString(policyHash[:])

	mnfst := &manifest.Manifest{}
	mnfst.Policies = map[manifest.HexString]manifest.PolicyEntry{
		policyHashHex: {
			SANs:             []string{"test"},
			WorkloadSecretID: "test2",
			Role:             manifest.RoleCoordinator,
		},
	}
	svn0 := manifest.SVN(0)
	measurement := [48]byte{}
	mnfst.ReferenceValues.SNP = []manifest.SNPReferenceValues{{
		ProductName: "Milan",
		MinimumTCB: manifest.SNPTCB{
			BootloaderVersion: &svn0,
			TEEVersion:        &svn0,
			SNPVersion:        &svn0,
			MicrocodeVersion:  &svn0,
		},
		TrustedMeasurement: manifest.NewHexString(measurement[:]),
		APEIP:              "0080b004",
		GuestPolicy: abi.SnpPolicy{
			SMT: true,
		},
	}}
	workloadOwnerKey := testkeys.ECDSA(t)
	workloadOwnerKeyBytes := manifest.MarshalWorkloadOwnerPubKey(&workloadOwnerKey.PublicKey)
	mnfst.WorkloadOwnerPubKeys = []manifest.HexString{workloadOwnerKeyBytes}
	seedShareOwnerKey := testkeys.RSA(t)
	seedShareOwnerKeyBytes := manifest.MarshalSeedShareOwnerKey(&seedShareOwnerKey.PublicKey)
	mnfst.SeedshareOwnerPubKeys = []manifest.HexString{seedShareOwnerKeyBytes}
	mnfstBytes, err := json.Marshal(mnfst)
	require.NoError(t, err)
	return mnfstBytes, [][]byte{policy}
}

// ownerContext returns a context whose peer presents a client certificate for the key of [testkeys.ECDSA], which the
// test manifests list as workload owner key.
func ownerContext(t *testing.T) context.Context {
	return rpcContext(t.Context(), testkeys.ECDSA(t))
}

func rpcContext(ctx context.Context, cryptoKey crypto.PrivateKey) context.Context {
	var peerCertificates []*x509.Certificate
	switch key := cryptoKey.(type) {
	case *rsa.PrivateKey:
		if key != nil {
			peerCertificates = append(peerCertificates, &x509.Certificate{PublicKey: key.Public(), PublicKeyAlgorithm: x509.RSA})
		}
	case *ecdsa.PrivateKey:
		if key != nil {
			peerCertificates = append(peerCertificates, &x509.Certificate{PublicKey: key.Public(), PublicKeyAlgorithm: x509.ECDSA})
		}
	case nil:
		// No key, no certificates.
	default:
		panic(fmt.Sprintf("unsupported key type for rpcContext: %T", cryptoKey))
	}
	return peer.NewContext(ctx, &peer.Peer{
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			PeerCertificates: peerCertificates,
		}},
	})
}

func manifestWithWorkloadOwnerKey(key *ecdsa.PrivateKey) *manifest.Manifest {
	m := &manifest.Manifest{}
	if key == nil {
		return m
	}
	m.WorkloadOwnerPubKeys = []manifest.HexString{manifest.MarshalWorkloadOwnerPubKey(&key.PublicKey)}
	return m
}

func parsePEMCertificate(t *testing.T, pemCert []byte) *x509.Certificate {
	t.Helper()

	block, _ := pem.Decode(pemCert)
	require.NotNil(t, block, "no pem-encoded certificate found")

	// Parse the certificate
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

// watchableStore wraps a Store and adds a simple Watch implementation.
type watchableStore struct {
	history.Store
	watchers map[string][]chan []byte
	// mu protects the watchers map to please the race detector.
	mu sync.Mutex
	// watchCalled is notified on calls to Watch with the provided argument.
	watchCalled chan string
}

func newWatchableStore() *watchableStore {
	fs := afero.NewMemMapFs()
	return &watchableStore{
		Store:       aferostore.New(&afero.Afero{Fs: fs}),
		watchers:    make(map[string][]chan []byte),
		watchCalled: make(chan string, 20),
	}
}

func (fs *watchableStore) Watch(key string) (<-chan []byte, func(), error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ch := make(chan []byte, 10)
	fs.watchers[key] = append(fs.watchers[key], ch)
	fs.watchCalled <- key
	return ch, func() {}, nil
}

func (fs *watchableStore) CompareAndSwap(key string, oldVal, newVal []byte) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	err := fs.Store.CompareAndSwap(key, oldVal, newVal)
	if err != nil {
		return err
	}
	if watchers, ok := fs.watchers[key]; ok {
		for _, watcher := range watchers {
			watcher <- newVal
		}
	}
	return nil
}

type stubDiscovery struct {
	peers []string
	err   error
}

func (d *stubDiscovery) GetPeers(ctx context.Context) ([]string, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return d.peers, d.err
	}
}

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
