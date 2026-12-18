// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package stateguard

import (
	"context"
	"crypto/tls"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"github.com/edgelesssys/contrast/internal/atls"
	"github.com/edgelesssys/contrast/internal/attestation"
	"github.com/edgelesssys/contrast/internal/attestation/certcache"
	"github.com/edgelesssys/contrast/internal/constants"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/credentials"
)

// Credentials are gRPC transport credentials that dynamically update with the Coordinator state.
type Credentials struct {
	issuer   atls.Issuer
	getState func(context.Context) (*State, error)

	logger                     *slog.Logger
	attestationFailuresCounter prometheus.Counter
	kdsGetter                  *certcache.CachedHTTPSGetter
}

// Credentials creates new transport credentials that validate peers according to the latest manifest.
func (a *Guard) Credentials(reg *prometheus.Registry, issuer atls.Issuer, httpsGetter *certcache.CachedHTTPSGetter) *Credentials {
	attestationFailuresCounter := promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Subsystem: "contrast_meshapi",
		Name:      "attestation_failures_total",
		Help:      "Number of attestation failures from workloads to the Coordinator.",
	})

	return &Credentials{
		issuer:                     issuer,
		getState:                   a.GetState,
		logger:                     a.logger,
		attestationFailuresCounter: attestationFailuresCounter,
		kdsGetter:                  httpsGetter,
	}
}

// ServerHandshake implements an aTLS handshake for the latest state.
//
// If successful, the state will be passed to gRPC as [AuthInfo].
func (c *Credentials) ServerHandshake(rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), constants.ATLSServerHandshakeTimeout)
	defer cancel()

	log := c.logger.With("peer", rawConn.RemoteAddr())
	state, err := c.getState(ctx)
	if err != nil {
		log.Warn("Could not get manifest state to validate peer", "error", err)
		return nil, nil, fmt.Errorf("getting state: %w", err)
	}

	authInfo := AuthInfo{
		State: state,
	}

	validator, err := state.Manifest().Validator(log, c.kdsGetter, &authInfo)
	if err != nil {
		return nil, nil, fmt.Errorf("creating validator from manifest: %w", err)
	}

	serverCfg := atls.CreateAttestationServerTLSConfig(c.issuer, validator, c.attestationFailuresCounter)

	conn := tls.Server(rawConn, serverCfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, nil, fmt.Errorf("handshake error: %w", err)
	}

	authInfo.TLSInfo = credentials.TLSInfo{
		State: conn.ConnectionState(),
		CommonAuthInfo: credentials.CommonAuthInfo{
			SecurityLevel: credentials.PrivacyAndIntegrity,
		},
	}

	return conn, authInfo, nil
}

// Info provides information about the protocol.
func (c *Credentials) Info() credentials.ProtocolInfo {
	return credentials.NewTLS(nil).Info()
}

// Clone is only necessary for clients and thus not implemented.
func (c *Credentials) Clone() credentials.TransportCredentials {
	panic("stateguard.Credentials does not implement Clone()")
}

// OverrideServerName is not implemented.
func (c *Credentials) OverrideServerName(_ string) error {
	return errors.New("OverrideServerName is not implemented")
}

// ClientHandshake is not implemented.
func (c *Credentials) ClientHandshake(_ context.Context, _ string, _ net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("ClientHandshake is not implemented")
}

// AuthInfo is used to pass channel authentication information and state to gRPC handlers.
//
// It implements [snp.validateCallbacker] to capture report data from the TLS handshake.
type AuthInfo struct {
	// TLSInfo holds details from the TLS handshake.
	credentials.TLSInfo
	// State is the coordinator state at the time of the TLS handshake.
	State *State
	// Report is the attestation report sent by the peer.
	Report attestation.Report
}

// SetReport takes the validated report and attaches it to the [AuthInfo].
func (a *AuthInfo) SetReport(report attestation.Report) {
	a.Report = report
}

// ErrInvalidEvidence is returned by [Credentials.ValidateEvidence] if the evidence doesn't validate against the manifest.
var ErrInvalidEvidence = errors.New("invalid evidence")

// ValidateEvidence validates an attestation document outside of an aTLS handshake, against the manifest of the latest state.
//
// It returns the state the evidence was validated against, and the validated report.
// Errors of getting the state, for example [ErrNoState], remain detectable with [errors.Is], and a failed validation is wrapped in [ErrInvalidEvidence].
func (c *Credentials) ValidateEvidence(ctx context.Context, oid asn1.ObjectIdentifier, attDoc, reportData []byte) (*State, attestation.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, constants.ATLSServerHandshakeTimeout)
	defer cancel()

	state, err := c.getState(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("getting state: %w", err)
	}

	var authInfo AuthInfo
	validator, err := state.Manifest().Validator(c.logger, c.kdsGetter, &authInfo)
	if err != nil {
		return nil, nil, fmt.Errorf("creating validator from manifest: %w", err)
	}

	if err := validator.Validate(ctx, oid, attDoc, reportData); err != nil {
		c.attestationFailuresCounter.Inc()
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidEvidence, err)
	}
	return state, authInfo.Report, nil
}
