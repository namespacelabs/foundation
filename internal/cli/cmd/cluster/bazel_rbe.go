// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"time"

	bazelv1betagrpc "buf.build/gen/go/namespace/cloud/grpc/go/proto/namespace/cloud/integrations/bazel/v1beta/bazelv1betagrpc"
	bazelv1beta "buf.build/gen/go/namespace/cloud/protocolbuffers/go/proto/namespace/cloud/integrations/bazel/v1beta"
	"connectrpc.com/connect"
	"github.com/cenkalti/backoff/v4"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/console/colors"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/nsc/grpcapi"
)

const (
	bazelExecutionPathBase      = "bazelrbe"
	defaultBazelRbeCommand      = "build"
	bazelProvisioningMaxRetries = 3
	bazelProvisioningRetryWait  = 200 * time.Millisecond
	bazelStorageReadOnly        = "read-only"
	bazelStorageReadWrite       = "read-write"
	bazelDirectCAS              = "cas"
)

func newSetupExecutionCmd() *cobra.Command {
	return newSetupExecutionCmdWithRemoteFlag(false)
}

func newSetupBazelCmd() *cobra.Command {
	return newSetupExecutionCmdWithRemoteFlag(true)
}

func newSetupExecutionCmdWithRemoteFlag(includeRemoteFlag bool) *cobra.Command {
	var bazelRcPath, output, bazelCommand, clusterName, tokenFile, storageMode, direct string
	var staticDur time.Duration
	var static, enableRemoteAssetAPI, disableBuildEvents bool
	remote := true

	return fncobra.Cmd(&cobra.Command{
		Use:    "setup",
		Short:  "Set up a remote Bazel execution cluster and generate a bazelrc to use it.",
		Hidden: !includeRemoteFlag,
	}).WithFlags(func(flags *pflag.FlagSet) {
		flags.StringVar(&bazelRcPath, "bazelrc", "", "If specified, write the bazelrc to this path.")
		flags.StringVarP(&output, "output", "o", "plain", "One of plain or json.")
		flags.StringVar(&bazelCommand, "command", defaultBazelRbeCommand, "The bazel command to use in the generated bazelrc (e.g., 'build' or 'common').")
		flags.StringVar(&clusterName, "cluster_name", "", "Bazel execution or storage cluster name. Defaults to 'default'.")
		flags.StringVar(&clusterName, "key", "", "Alias for --cluster_name.")
		flags.MarkHidden("key")
		flags.StringVar(&tokenFile, "token", "", "Use the bearer token stored at this location for authentication instead of the default. Implies --static.")
		flags.BoolVar(&static, "static", false, "If specified, authenticate using a static bearer token in --remote_header against the public endpoints instead of issuing an mTLS client certificate.")
		flags.BoolVar(&enableRemoteAssetAPI, "enable_remote_asset_api", false, "If specified, opt-in to the remote asset API and configure bazel's --experimental_remote_downloader.")
		flags.BoolVar(&disableBuildEvents, "disable_build_events", false, "If specified, do not configure Bazel to send build events.")
		fncobra.DurationVar(flags, &staticDur, "static_token_duration", 4*time.Hour, "The minimum duration of the static token configured (requires --static).")
		if includeRemoteFlag {
			flags.BoolVar(&remote, "remote", true, "If false, configure remote caching without remote execution.")
			flags.StringVar(&storageMode, "storage", bazelStorageReadWrite, "Storage access mode. Valid options: read-only, read-write.")
			flags.StringVar(&direct, "experimental_direct", "", "Endpoints Bazel connects to directly with a freshly issued mTLS client certificate instead of through the bearer-authenticated ingress. Valid options: cas (the remote cache; the scheduler keeps the credential helper).")
		}
	}).Do(func(ctx context.Context) error {
		if storageMode != "" && storageMode != bazelStorageReadOnly && storageMode != bazelStorageReadWrite {
			return fnerrors.BadInputError("invalid storage mode %q (valid values: read-only, read-write)", storageMode)
		}
		if remote && storageMode == bazelStorageReadOnly {
			return fnerrors.BadInputError("--storage=read-only requires --remote=false")
		}
		if enableRemoteAssetAPI && storageMode == bazelStorageReadOnly {
			return fnerrors.BadInputError("--enable_remote_asset_api may not be used with --storage=read-only")
		}
		if direct != "" && direct != bazelDirectCAS {
			return fnerrors.BadInputError("invalid --experimental_direct %q (valid values: cas)", direct)
		}
		directCAS := direct == bazelDirectCAS
		if directCAS && (static || tokenFile != "") {
			// A client certificate minted from a revocable token cannot be revoked with it.
			return fnerrors.BadInputError("--experimental_direct may not be used with --static or --token")
		}
		if directCAS && storageMode == bazelStorageReadOnly {
			return fnerrors.BadInputError("--experimental_direct may not be used with --storage=read-only")
		}

		var tok api.TokenSource
		if tokenFile != "" {
			loaded, err := loadTokenFromFile(tokenFile)
			if err != nil {
				return fnerrors.Newf("failed to load token from file: %w", err)
			}
			tok = loaded
			static = true
		} else {
			loaded, err := fnapi.FetchToken(ctx)
			if err != nil {
				return err
			}
			tok = loaded
		}

		authMode := bazelv1beta.BazelExecutionAuthMode_BAZEL_EXECUTION_AUTH_MODE_MTLS
		// Cache-only setup uses public endpoints with either the credential helper
		// or --static. With a direct cache, the scheduler also stays on its public
		// endpoint with the credential helper; the cache endpoint is requested
		// separately.
		if static || !remote || directCAS {
			authMode = bazelv1beta.BazelExecutionAuthMode_BAZEL_EXECUTION_AUTH_MODE_STATIC
		}

		var out bazelRbeSetup
		if remote {
			res, err := ensureBazelExecutionCluster(ctx, tok, clusterName, authMode, enableRemoteAssetAPI)
			if err != nil {
				return fnerrors.Newf("failed to provision bazel execution cluster: %w", err)
			}

			if res.GetSchedulerEndpoint() == "" || res.GetStorageEndpoint() == "" {
				return fnerrors.Newf("received incomplete response (scheduler=%q storage=%q)", res.GetSchedulerEndpoint(), res.GetStorageEndpoint())
			}

			out = bazelRbeSetup{
				SchedulerEndpoint:     res.GetSchedulerEndpoint(),
				StorageEndpoint:       res.GetStorageEndpoint(),
				RemoteAssetEndpoint:   res.GetRemoteAssetEndpoint(),
				Jobs:                  int32(res.GetRecommendedBazelJobs()),
				RemoteTimeout:         time.Duration(res.GetRecommendedBazelRemoteTimeoutSeconds()) * time.Second,
				RemoteLocalFallback:   res.GetRecommendedBazelRemoteLocalFallback(),
				RemoteDownloadOutputs: res.GetRecommendedBazelRemoteDownloadOutputs(),
			}

			// The build event endpoint is a separate, bearer-authenticated host
			// (the regional API gateway), independent of the scheduler/storage auth
			// mode. The server only returns it (and the credential helper domains
			// used to authenticate it in the default mTLS mode) when build event
			// ingestion is enabled for the workspace.
			out.BuildEventEndpoint = res.GetBuildEventEndpoint()
			out.BuildEventResultsURL = res.GetBuildEventResultsUrl()
			out.CredentialHelperDomains = res.GetCredentialHelperDomains()

			if directCAS {
				cache, err := ensureDirectBazelCache(ctx, tok, clusterName, enableRemoteAssetAPI)
				if err != nil {
					return err
				}
				out, err = withDirectCAS(out, cache)
				if err != nil {
					return err
				}
			}
		} else if directCAS {
			cache, err := ensureDirectBazelCache(ctx, tok, clusterName, enableRemoteAssetAPI)
			if err != nil {
				return err
			}
			// The direct cache is always read-write.
			uploadLocalResults := true
			out, err = withDirectCAS(bazelRbeSetup{RemoteUploadLocalResults: &uploadLocalResults}, cache)
			if err != nil {
				return err
			}
			// Build events on a direct cache go to the scheduler's mTLS endpoint,
			// which the client certificate authenticates.
			out.BuildEventEndpoint = cache.GetBuildEventEndpoint()
		} else {
			res, err := ensureBazelStorageCluster(ctx, tok, clusterName, authMode, enableRemoteAssetAPI, bazelStorageAccessMode(storageMode))
			if err != nil {
				return fnerrors.Newf("failed to provision bazel storage cluster: %w", err)
			}
			if res.GetStorageEndpoint() == "" {
				return fnerrors.Newf("received incomplete response (storage=%q)", res.GetStorageEndpoint())
			}

			out, err = bazelStorageSetup(res, authMode)
			if err != nil {
				return err
			}
		}

		if static {
			// In static mode the server returns the public, bearer-authenticated
			// endpoints (and deliberately does not expose the mTLS endpoints). A
			// bearer token (e.g. a revocable token) can be revoked server-side,
			// whereas a client certificate minted from it cannot be easily
			// revoked, so we authenticate with the token itself via the ingress
			// auth header instead of issuing a client certificate.
			bearerToken, err := tok.IssueToken(ctx, staticDur, false)
			if err != nil {
				return fnerrors.Newf("failed to issue bearer token: %w", err)
			}

			out.IngressAuthToken = bearerToken
		} else if remote || directCAS {
			// Cache-only setup uses the credential helper unless the cache is
			// direct; execution still needs a client certificate alongside any
			// bearer-authenticated endpoints.
			privateKeyPem, publicKeyPem, err := genPrivAndPublicKeysPEM()
			if err != nil {
				return fnerrors.Newf("failed to generate client key pair: %w", err)
			}

			privateKeyPem, err = convertECPrivateKeyToPKCS8(privateKeyPem)
			if err != nil {
				return fnerrors.Newf("failed to encode client key in PKCS#8: %w", err)
			}

			clientCertPem, err := fetchTenantClientCert(ctx, string(publicKeyPem))
			if err != nil {
				return fnerrors.Newf("failed to issue client certificate: %w", err)
			}

			clientCertPath, err := writeTempFile(bazelExecutionPathBase, "*.cert", []byte(clientCertPem))
			if err != nil {
				return fnerrors.Newf("failed to create client cert temp file: %w", err)
			}

			clientKeyPath, err := writeTempFile(bazelExecutionPathBase, "*.key", privateKeyPem)
			if err != nil {
				return fnerrors.Newf("failed to create client key temp file: %w", err)
			}

			out.ClientCert = clientCertPath
			out.ClientKey = clientKeyPath
		}

		// Standalone storage uses bearer authentication even when the scheduler
		// uses mTLS. The readiness RPC does not invoke Bazel's credential helper.
		// A direct cache authenticates the client certificate instead.
		readinessToken := out.IngressAuthToken
		if readinessToken == "" && len(out.CredentialHelperDomains) > 0 && !directCAS {
			token, err := tok.IssueToken(ctx, bazelCacheReadinessTimeout, false)
			if err != nil {
				return fnerrors.Newf("failed to issue token for bazel cache readiness check: %w", err)
			}
			readinessToken = token
		}
		if err := waitForBazelCacheReady(ctx, bazelCacheReadinessConfig{
			endpoint:    out.StorageEndpoint,
			clientCert:  out.ClientCert,
			clientKey:   out.ClientKey,
			bearerToken: readinessToken,
			waitTimeout: bazelCacheReadinessTimeout,
		}); err != nil {
			return fnerrors.Newf("failed waiting for bazel storage readiness: %w", err)
		}

		if bazelRcPath != "" {
			data, err := toBazelExecutionConfig(ctx, out, bazelCommand, remote, disableBuildEvents)
			if err != nil {
				return err
			}

			if err := writeCredentialFile(bazelRcPath, data); err != nil {
				return err
			}
		}

		switch output {
		case "none":
			// Programmatic callers don't need a second rendering of the setup.
		case "json":
			d := json.NewEncoder(console.Stdout(ctx))
			d.SetIndent("", "  ")
			if err := d.Encode(out); err != nil {
				return fnerrors.InternalError("failed to encode response as JSON: %w", err)
			}

		default:
			if output != "" && output != "plain" {
				fmt.Fprintf(console.Warnings(ctx), "unsupported output %q, defaulting to plain\n", output)
			}

			if bazelRcPath == "" {
				data, err := toBazelExecutionConfig(ctx, out, bazelCommand, remote, disableBuildEvents)
				if err != nil {
					return err
				}

				loc, err := writeTempFile(bazelExecutionPathBase, "*.bazelrc", data)
				if err != nil {
					return fnerrors.Newf("failed to create temp file: %w", err)
				}

				bazelRcPath = loc
			}

			configuration := "remote execution"
			if !remote {
				configuration = "remote caching without remote execution"
			}
			fmt.Fprintf(console.Stdout(ctx), "Wrote bazelrc configuration for %s to %s.\n", configuration, bazelRcPath)

			style := colors.Ctx(ctx)
			fmt.Fprintf(console.Stdout(ctx), "\nStart using it by adding:\n")
			fmt.Fprintf(console.Stdout(ctx), "  %s", style.Highlight.Apply(fmt.Sprintf("--bazelrc=%s\n", bazelRcPath)))
		}

		return nil
	})
}

type bazelRbeSetup struct {
	SchedulerEndpoint        string        `json:"scheduler_endpoint,omitempty"`
	StorageEndpoint          string        `json:"storage_endpoint,omitempty"`
	RemoteAssetEndpoint      string        `json:"remote_asset_endpoint,omitempty"`
	RemoteUploadLocalResults *bool         `json:"remote_upload_local_results,omitempty"`
	ClientCert               string        `json:"client_cert,omitempty"`
	ClientKey                string        `json:"client_key,omitempty"`
	IngressAuthToken         string        `json:"ingress_auth_token,omitempty"`
	Jobs                     int32         `json:"jobs,omitempty"`
	RemoteTimeout            time.Duration `json:"remote_timeout,omitempty"`
	RemoteLocalFallback      bool          `json:"remote_local_fallback,omitempty"`
	RemoteDownloadOutputs    string        `json:"remote_download_outputs,omitempty"`
	BuildEventEndpoint       string        `json:"build_event_endpoint,omitempty"`
	BuildEventResultsURL     string        `json:"build_event_results_url,omitempty"`
	CredentialHelperDomains  []string      `json:"credential_helper_domains,omitempty"`
}

func bazelStorageSetup(response *bazelv1beta.EnsureStorageClusterResponse, authMode bazelv1beta.BazelExecutionAuthMode) (bazelRbeSetup, error) {
	remoteUploadLocalResults := response.GetRecommendedBazelRemoteUploadLocalResults()
	out := bazelRbeSetup{
		StorageEndpoint:          response.GetStorageEndpoint(),
		RemoteAssetEndpoint:      response.GetRemoteAssetEndpoint(),
		RemoteUploadLocalResults: &remoteUploadLocalResults,
		BuildEventEndpoint:       response.GetBuildEventEndpoint(),
		BuildEventResultsURL:     response.GetBuildEventResultsUrl(),
	}
	if authMode != bazelv1beta.BazelExecutionAuthMode_BAZEL_EXECUTION_AUTH_MODE_STATIC {
		return out, nil
	}
	domains, err := credentialHelperDomains(out.StorageEndpoint, out.RemoteAssetEndpoint, out.BuildEventEndpoint)
	if err != nil {
		return bazelRbeSetup{}, err
	}
	out.CredentialHelperDomains = domains
	return out, nil
}

// ensureDirectBazelCache requests the cluster's storage endpoint that accepts
// tenant client certificates, as nsc bazel cache setup --experimental_direct does.
func ensureDirectBazelCache(ctx context.Context, tok api.TokenSource, clusterName string, enableRemoteAssetAPI bool) (*bazelv1beta.EnsureBazelCacheResponse, error) {
	client := fnapi.NewBazelCacheServiceClientWithToken(tok)
	req := makeEnsureBazelCacheRequest(1, true, enableRemoteAssetAPI, clusterName)
	resp, err := retryBazelProvisioning(ctx, func() (*connect.Response[bazelv1beta.EnsureBazelCacheResponse], error) {
		return client.EnsureBazelCache(ctx, connect.NewRequest(req))
	})
	if err != nil {
		return nil, fnerrors.Newf("failed to provision bazel cache: %w", err)
	}
	return resp.Msg, nil
}

// withDirectCAS points the cache at the mTLS storage endpoint. Only the
// scheduler and build event hosts keep using the credential helper.
func withDirectCAS(out bazelRbeSetup, cache *bazelv1beta.EnsureBazelCacheResponse) (bazelRbeSetup, error) {
	// Without workload mTLS the server returned a bearer-authenticated endpoint,
	// which a client certificate alone cannot use.
	if !cache.GetUseWorkloadMtls() || cache.GetCacheEndpoint() == "" {
		return bazelRbeSetup{}, fnerrors.Newf("server did not return a direct mTLS cache endpoint (cache=%q)", cache.GetCacheEndpoint())
	}
	out.StorageEndpoint = cache.GetCacheEndpoint()
	out.RemoteAssetEndpoint = cache.GetRemoteAssetEndpoint()
	domains, err := credentialHelperDomains(out.SchedulerEndpoint, out.BuildEventEndpoint)
	if err != nil {
		return bazelRbeSetup{}, err
	}
	out.CredentialHelperDomains = domains
	return out, nil
}

func credentialHelperDomains(endpoints ...string) ([]string, error) {
	var domains []string
	for _, endpoint := range endpoints {
		if endpoint == "" {
			continue
		}
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Hostname() == "" {
			return nil, fnerrors.Newf("invalid Bazel endpoint %q", endpoint)
		}
		if host := parsed.Hostname(); !slices.Contains(domains, host) {
			domains = append(domains, host)
		}
	}
	return domains, nil
}

func toBazelExecutionConfig(ctx context.Context, out bazelRbeSetup, command string, remote, disableBuildEvents bool) ([]byte, error) {
	var buf bytes.Buffer

	var lines []string
	if remote {
		lines = append(lines, fmt.Sprintf("--remote_executor=%s", out.SchedulerEndpoint))
	}
	lines = append(lines, fmt.Sprintf("--remote_cache=%s", out.StorageEndpoint))
	if remote {
		lines = append(lines,
			"--spawn_strategy=remote",
			"--genrule_strategy=remote",
			fmt.Sprintf("--remote_local_fallback=%t", out.RemoteLocalFallback),
		)
	}

	if out.ClientCert != "" {
		lines = append(lines, fmt.Sprintf("--tls_client_certificate=%s", out.ClientCert))
	}
	if out.ClientKey != "" {
		lines = append(lines, fmt.Sprintf("--tls_client_key=%s", out.ClientKey))
	}
	if out.IngressAuthToken != "" {
		lines = append(lines, fmt.Sprintf("--remote_header=x-nsc-ingress-auth=Bearer\\ %s", out.IngressAuthToken))
	}

	if out.RemoteAssetEndpoint != "" {
		lines = append(lines, fmt.Sprintf("--experimental_remote_downloader=%s", out.RemoteAssetEndpoint))
	}
	if out.RemoteDownloadOutputs != "" {
		lines = append(lines, fmt.Sprintf("--remote_download_outputs=%s", out.RemoteDownloadOutputs))
	}
	if out.RemoteUploadLocalResults != nil {
		lines = append(lines, fmt.Sprintf("--remote_upload_local_results=%t", *out.RemoteUploadLocalResults))
	}
	if out.Jobs > 0 {
		lines = append(lines, fmt.Sprintf("--jobs=%d", out.Jobs))
	}
	if out.RemoteTimeout > 0 {
		// Bazel expects whole seconds.
		lines = append(lines, fmt.Sprintf("--remote_timeout=%d", int(out.RemoteTimeout.Seconds())))
	}

	if out.BuildEventEndpoint != "" && !disableBuildEvents {
		lines = append(lines, fmt.Sprintf("--bes_backend=%s", out.BuildEventEndpoint))
		if out.BuildEventResultsURL != "" {
			lines = append(lines, fmt.Sprintf("--bes_results_url=%s", out.BuildEventResultsURL))
		}

		if out.IngressAuthToken != "" {
			lines = append(lines,
				fmt.Sprintf("--bes_header=Authorization=Bearer\\ %s", out.IngressAuthToken),
				fmt.Sprintf("--bes_header=x-nsc-ingress-auth=Bearer\\ %s", out.IngressAuthToken),
			)
		}
	}

	for _, line := range lines {
		if _, err := fmt.Fprintf(&buf, "%s %s\n", command, line); err != nil {
			return nil, fnerrors.Newf("failed to write bazelrc line: %w", err)
		}
	}

	if out.IngressAuthToken == "" && len(out.CredentialHelperDomains) > 0 {
		if err := appendExecutionCredentialHelper(ctx, &buf, command, out.CredentialHelperDomains); err != nil {
			return nil, err
		}
	}

	return buf.Bytes(), nil
}

func appendExecutionCredentialHelper(ctx context.Context, buf *bytes.Buffer, command string, domains []string) error {
	if _, err := exec.LookPath(BazelCredHelperBinary); err != nil {
		stdout := console.Stdout(ctx)
		style := colors.Ctx(ctx)

		if errors.Is(err, exec.ErrNotFound) {
			fmt.Fprintln(stdout)
			fmt.Fprint(stdout, style.Highlight.Apply(fmt.Sprintf("We didn't find %s in your $PATH.", BazelCredHelperBinary)))
			fmt.Fprintf(stdout, "\nIt's usually installed along-side nsc; so if you have added nsc to the $PATH, %s will also be available.\n", BazelCredHelperBinary)
			fmt.Fprintf(stdout, "\nWhile your $PATH is not updated, authenticating to the configured Bazel endpoints won't work.\n")
		}
		if !errors.Is(err, exec.ErrNotFound) {
			return fnerrors.Newf("failed to look up %s in $PATH: %w", BazelCredHelperBinary, err)
		}
	}

	for _, domain := range domains {
		if _, err := fmt.Fprintf(buf, "%s --credential_helper=*.%s=%s\n", command, domain, BazelCredHelperBinary); err != nil {
			return fnerrors.Newf("failed to append credential_helper: %w", err)
		}
	}

	return nil
}

func ensureBazelExecutionCluster(ctx context.Context, tok api.TokenSource, key string, authMode bazelv1beta.BazelExecutionAuthMode, enableRemoteAssetAPI bool) (*bazelv1beta.EnsureClusterResponse, error) {
	client, conn, err := newBazelServiceClient(ctx, tok)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	req := &bazelv1beta.EnsureClusterRequest{}
	req.SetKey(key)
	req.SetAuthMode(authMode)
	req.SetEnableRemoteAssetApi(enableRemoteAssetAPI)

	return retryBazelProvisioning(ctx, func() (*bazelv1beta.EnsureClusterResponse, error) {
		return client.EnsureCluster(ctx, req)
	})
}

func ensureBazelStorageCluster(ctx context.Context, tok api.TokenSource, key string, authMode bazelv1beta.BazelExecutionAuthMode, enableRemoteAssetAPI bool, accessMode bazelv1beta.BazelStorageAccessMode) (*bazelv1beta.EnsureStorageClusterResponse, error) {
	client, conn, err := newBazelServiceClient(ctx, tok)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	req := makeEnsureBazelStorageClusterRequest(key, authMode, enableRemoteAssetAPI, accessMode)

	return retryBazelProvisioning(ctx, func() (*bazelv1beta.EnsureStorageClusterResponse, error) {
		return client.EnsureStorageCluster(ctx, req)
	})
}

func makeEnsureBazelStorageClusterRequest(key string, authMode bazelv1beta.BazelExecutionAuthMode, enableRemoteAssetAPI bool, accessMode bazelv1beta.BazelStorageAccessMode) *bazelv1beta.EnsureStorageClusterRequest {
	req := &bazelv1beta.EnsureStorageClusterRequest{}
	req.SetKey(key)
	req.SetAuthMode(authMode)
	req.SetEnableRemoteAssetApi(enableRemoteAssetAPI)
	req.SetAccessMode(accessMode)
	return req
}

func bazelStorageAccessMode(storageMode string) bazelv1beta.BazelStorageAccessMode {
	if storageMode == bazelStorageReadOnly {
		return bazelv1beta.BazelStorageAccessMode_BAZEL_STORAGE_ACCESS_MODE_READ_ONLY
	}
	return bazelv1beta.BazelStorageAccessMode_BAZEL_STORAGE_ACCESS_MODE_READ_WRITE
}

func retryBazelProvisioning[T any](ctx context.Context, call func() (T, error)) (T, error) {
	return retryBazelProvisioningWithBackoff(ctx, backoff.NewConstantBackOff(bazelProvisioningRetryWait), call)
}

func retryBazelProvisioningWithBackoff[T any](ctx context.Context, b backoff.BackOff, call func() (T, error)) (T, error) {
	var result T
	err := backoff.Retry(func() error {
		value, err := call()
		if err == nil {
			result = value
			return nil
		}
		if !retryableBazelProvisioningError(err) {
			return backoff.Permanent(err)
		}
		return err
	}, backoff.WithMaxRetries(backoff.WithContext(b, ctx), bazelProvisioningMaxRetries))
	return result, err
}

func retryableBazelProvisioningError(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeAborted, connect.CodeDeadlineExceeded, connect.CodeResourceExhausted:
		return true
	}

	switch status.Code(err) {
	case codes.Unavailable, codes.Aborted, codes.DeadlineExceeded, codes.ResourceExhausted:
		return true
	default:
		return false
	}
}

func newBazelServiceClient(ctx context.Context, tok api.TokenSource) (bazelv1betagrpc.BazelServiceClient, *grpc.ClientConn, error) {
	conn, err := grpcapi.NewConnectionWithEndpoint(ctx, fnapi.GlobalEndpoint(), tok)
	if err != nil {
		return nil, nil, err
	}

	return bazelv1betagrpc.NewBazelServiceClient(conn), conn, nil
}
