// Copyright 2024 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package cmd

import (
	"cmp"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/edgelesssys/contrast/apitypes"
	"github.com/edgelesssys/contrast/internal/atls"
	"github.com/edgelesssys/contrast/internal/grpc/dialer"
	"github.com/edgelesssys/contrast/internal/manifest"
	"github.com/edgelesssys/contrast/internal/retry"
	"github.com/edgelesssys/contrast/internal/spinner"
	"github.com/edgelesssys/contrast/internal/userapi"
	"github.com/edgelesssys/contrast/sdk/apiv1"
	"github.com/spf13/cobra"
)

// NewRecoverCmd creates the contrast recover subcommand.
func NewRecoverCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recover [flags]",
		Short: "recover a contrast deployment after restart",
		Long: `Recover a contrast deployment after restart.

The state of the Coordinator is stored protected on a persistent volume.
After a restart, the Coordinator requires the seed to derive the signing
key and verify the state integrity.

The recover command is used to provide the seed to the Coordinator.`,
		RunE: withTelemetry(runRecover),
	}
	cmd.SetOut(commandOut())

	cmd.Flags().StringP("manifest", "m", manifestFilename, "path to manifest (.json) file")
	cmd.Flags().StringP("coordinator", "c", "", "endpoint the coordinator can be reached at, required unless coordinator-http is set")
	cmd.Flags().String("workload-owner-key", workloadOwnerPEM,
		"path to workload owner key (.pem) file (can be passed more than once)")
	cmd.Flags().String("seedshare-owner-key", seedshareOwnerPEM, "private key file to decrypt the seed share")
	cmd.Flags().String("seed", seedSharesFilename, "file with the encrypted seed shares")
	cmd.Flags().Bool("force", false, "skip sanity checks while recovering")
	addCollateralProxyFlag(cmd)
	cmd.Flags().String("coordinator-http", "", "base URL of the coordinator's HTTP API, for example http://192.0.2.1:1314, to recover through instead of the gRPC API; required if a minimum API version is pinned")
	must(cmd.Flags().MarkHidden("coordinator-http"))
	cmd.MarkFlagsMutuallyExclusive("coordinator", "coordinator-http")
	cmd.Flags().String("minimum-api-version", "", "oldest Coordinator HTTP API version to accept, for example v1")
	must(cmd.Flags().MarkHidden("minimum-api-version"))

	return cmd
}

func runRecover(cmd *cobra.Command, _ []string) error {
	flags, err := parseRecoverFlags(cmd)
	if err != nil {
		return fmt.Errorf("parsing flags: %w", err)
	}

	if flags.coordinator == "" && flags.coordinatorHTTP == "" {
		return errors.New("either the \"coordinator\" or the \"coordinator-http\" flag must be set")
	}

	log, err := newCLILogger(cmd)
	if err != nil {
		return err
	}
	log.Debug("Starting recovery")

	manifestBytes, err := os.ReadFile(flags.manifestPath)
	if err != nil {
		return fmt.Errorf("failed to read manifest file: %w", err)
	}
	var m manifest.Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return fmt.Errorf("failed to unmarshal manifest: %w", err)
	}
	seedShareOwnerKey, err := loadSeedShareOwnerKey(flags.seedShareOwnerKeyPath)
	if err != nil {
		return fmt.Errorf("loading seedshare owner key: %w", err)
	}
	seed, salt, err := decryptedSeedFromShares(seedShareOwnerKey, flags.seedSharesFilename)
	if err != nil {
		return fmt.Errorf("decrypting seed: %w", err)
	}

	pin := cmp.Or(flags.minimumAPIVersion, m.MinimumAPIVersion)
	if flags.coordinatorHTTP != "" {
		if err := recoverHTTP(cmd.Context(), cmd.OutOrStdout(), &httpRecoverRequest{
			baseURL:         flags.coordinatorHTTP,
			collateralProxy: flags.collateralProxyURL,
			// Using the HTTP API implies at least v1, so the SDK enforces that even if nothing pins a version.
			minimumAPIVersion: cmp.Or(pin, apiv1.Version),
			manifest:          manifestBytes,
			seed:              seed,
			salt:              salt,
			seedShareOwnerKey: seedShareOwnerKey,
			force:             flags.force,
		}, log); err != nil {
			return fmt.Errorf("recovering: %w", err)
		}
		fmt.Fprintln(cmd.OutOrStdout(), "✔️ Successfully recovered the Coordinator")
		return nil
	}
	if pin != "" {
		return fmt.Errorf("API version %s is pinned, but the coordinator-http flag isn't set", pin)
	}

	kdsGetter, err := cachedHTTPSGetter(log, flags.collateralProxyURL)
	if err != nil {
		return fmt.Errorf("configuring KDS cache: %w", err)
	}
	validator, err := m.CoordinatorValidator(log, kdsGetter)
	if err != nil {
		return fmt.Errorf("getting validators: %w", err)
	}

	dialer := dialer.NewWithKey(atls.NoIssuer, validator, atls.NoMetrics, nil, seedShareOwnerKey, log)

	log.Debug("Dialing coordinator", "endpoint", flags.coordinator)
	conn, err := dialer.Dial(cmd.Context(), flags.coordinator)
	if err != nil {
		return fmt.Errorf("dialing coordinator: %w", err)
	}
	defer conn.Close()

	client := userapi.NewUserAPIClient(conn)
	req := &userapi.RecoverRequest{
		Seed:  seed,
		Salt:  salt,
		Force: flags.force,
	}
	if _, err := client.Recover(cmd.Context(), req); err != nil {
		return fmt.Errorf("recovering: %w", err)
	}
	log.Debug("Got response")

	fmt.Fprintln(cmd.OutOrStdout(), "✔️ Successfully recovered the Coordinator")
	return nil
}

type recoverFlags struct {
	coordinator           string
	seedSharesFilename    string
	seedShareOwnerKeyPath string
	workloadOwnerKeyPath  string
	manifestPath          string
	workspaceDir          string
	collateralProxyURL    string
	coordinatorHTTP       string
	minimumAPIVersion     string
	force                 bool
}

func loadSeedShareOwnerKey(seedShareOwnerKeyPath string) (*rsa.PrivateKey, error) {
	keyBytes, err := os.ReadFile(seedShareOwnerKeyPath)
	if err != nil {
		return nil, fmt.Errorf("reading seedshare owner key: %w", err)
	}
	key, err := manifest.ParseSeedshareOwnerPrivateKey(keyBytes)
	if err != nil {
		return nil, err
	}
	return key, nil
}

func decryptedSeedFromShares(key *rsa.PrivateKey, seedSharesPath string) ([]byte, []byte, error) {
	pubHexStr := manifest.MarshalSeedShareOwnerKey(&key.PublicKey).String()
	var seedShareDoc userapi.SeedShareDocument
	seedShareBytes, err := os.ReadFile(seedSharesPath)
	if err != nil {
		return nil, nil, fmt.Errorf("reading seed shares: %w", err)
	}
	if err := json.Unmarshal(seedShareBytes, &seedShareDoc); err != nil {
		return nil, nil, fmt.Errorf("unmarshaling seed shares: %w", err)
	}
	for _, share := range seedShareDoc.SeedShares {
		if share.PublicKey != pubHexStr {
			continue
		}
		seed, err := manifest.DecryptSeedShare(key, share)
		if err != nil {
			return nil, nil, fmt.Errorf("decrypting seed share: %w", err)
		}
		return seed, seedShareDoc.Salt, nil
	}
	return nil, nil, fmt.Errorf("no matching seed share found")
}

func parseRecoverFlags(cmd *cobra.Command) (*recoverFlags, error) {
	coordinator, err := cmd.Flags().GetString("coordinator")
	if err != nil {
		return nil, err
	}
	seed, err := cmd.Flags().GetString("seed")
	if err != nil {
		return nil, err
	}
	seedShareOwnerKeyPath, err := cmd.Flags().GetString("seedshare-owner-key")
	if err != nil {
		return nil, err
	}
	workloadOwnerKeyPath, err := cmd.Flags().GetString("workload-owner-key")
	if err != nil {
		return nil, err
	}
	manifestPath, err := cmd.Flags().GetString("manifest")
	if err != nil {
		return nil, err
	}
	workspaceDir, err := cmd.Flags().GetString("workspace-dir")
	if err != nil {
		return nil, err
	}
	force, err := cmd.Flags().GetBool("force")
	if err != nil {
		return nil, err
	}
	collateralProxyURL, err := cmd.Flags().GetString("collateral-proxy")
	if err != nil {
		return nil, err
	}
	coordinatorHTTP, err := cmd.Flags().GetString("coordinator-http")
	if err != nil {
		return nil, err
	}
	minimumAPIVersion, err := cmd.Flags().GetString("minimum-api-version")
	if err != nil {
		return nil, err
	}
	if minimumAPIVersion != "" {
		if _, err := apitypes.ParseAPIVersion(minimumAPIVersion); err != nil {
			return nil, fmt.Errorf("invalid minimum-api-version: %w", err)
		}
	}

	if workspaceDir != "" {
		// Prepend default paths with workspaceDir
		if !cmd.Flags().Changed("manifest") {
			manifestPath = filepath.Join(workspaceDir, manifestFilename)
		}
		if !cmd.Flags().Changed("workload-owner-key") {
			workloadOwnerKeyPath = filepath.Join(workspaceDir, workloadOwnerKeyPath)
		}
		if !cmd.Flags().Changed("seedshare-owner-key") {
			seedShareOwnerKeyPath = filepath.Join(workspaceDir, seedShareOwnerKeyPath)
		}
		if !cmd.Flags().Changed("seed") {
			seed = filepath.Join(workspaceDir, seedSharesFilename)
		}
	}

	return &recoverFlags{
		coordinator:           coordinator,
		seedSharesFilename:    seed,
		seedShareOwnerKeyPath: seedShareOwnerKeyPath,
		workloadOwnerKeyPath:  workloadOwnerKeyPath,
		manifestPath:          manifestPath,
		workspaceDir:          workspaceDir,
		collateralProxyURL:    collateralProxyURL,
		coordinatorHTTP:       coordinatorHTTP,
		minimumAPIVersion:     minimumAPIVersion,
		force:                 force,
	}, nil
}

// httpRecoverRequest holds the inputs of recoverHTTP.
type httpRecoverRequest struct {
	// baseURL is the root of the Coordinator's HTTP API.
	baseURL           string
	collateralProxy   string
	minimumAPIVersion string

	manifest          []byte
	seed              []byte
	salt              []byte
	seedShareOwnerKey *rsa.PrivateKey
	force             bool
}

// recoverHTTP recovers the Coordinator through its HTTP API and validates the attested result.
func recoverHTTP(ctx context.Context, out io.Writer, req *httpRecoverRequest, log *slog.Logger) (retErr error) {
	client, err := newHTTPAPIClient(req.baseURL, req.collateralProxy, req.minimumAPIVersion, log)
	if err != nil {
		return err
	}

	spinner := spinner.New("  Waiting for coordinator ", 500*time.Millisecond, out)
	spinner.Start()
	defer func() {
		if retErr != nil {
			spinner.Stop("\r❌\n")
		} else {
			spinner.Stop("\x1b[2K\r✔️ Connected to coordinator\n")
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	var version string
	negotiate := retry.DoerFunc(func(ctx context.Context) (err error) {
		version, err = client.NegotiateAPIVersion(ctx)
		if err != nil {
			return fmt.Errorf("negotiating API version: %w", err)
		}
		return nil
	})
	// Negotiating is read-only, so it's retried like for setting a manifest.
	if err := retry.NewIntervalRetrier(negotiate, time.Second, isRetriableSetError).Do(ctx); err != nil {
		return err
	}

	recoverCoordinator := retry.DoerFunc(func(ctx context.Context) error {
		switch version {
		case apiv1.Version:
			_, err := client.V1().Recover(ctx, &apiv1.RecoverRequest{
				Manifest:          req.manifest,
				Seed:              req.seed,
				Salt:              req.salt,
				SeedshareOwnerKey: req.seedShareOwnerKey,
				Force:             req.force,
			})
			return err
		default:
			return fmt.Errorf("recovering isn't implemented for API version %q", version)
		}
	})
	return retry.NewIntervalRetrier(recoverCoordinator, time.Second, isRetriableRecoverError).Do(ctx)
}

// isRetriableRecoverError reports whether repeating the recovery may succeed where err failed.
// Recovering isn't idempotent, so only errors are retried for which the Coordinator can't have processed the request.
// A bad gateway doesn't qualify, since the proxy may have lost the connection after forwarding the request.
// Cancellation and deadline of the whole operation are handled by the retrier.
func isRetriableRecoverError(err error) bool {
	if apiErr, ok := errors.AsType[*apitypes.APIError](err); ok {
		return apiErr.StatusCode == http.StatusServiceUnavailable ||
			// The Coordinator lost the key of the exchange, which a new exchange replaces.
			apiErr.Code == apitypes.ErrorCodeNoPendingKey
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}
