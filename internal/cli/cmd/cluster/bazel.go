// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	bazelv1beta "buf.build/gen/go/namespace/cloud/protocolbuffers/go/proto/namespace/cloud/integrations/bazel/v1beta"
	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/console/colors"
	"namespacelabs.dev/foundation/internal/console/tui"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/workspace/dirs"
	"namespacelabs.dev/integrations/api"
)

const bazelCachePathBase = "bazelcache"

func NewBazelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bazel",
		Short: "Bazel-related activities.",
	}

	cache := &cobra.Command{Use: "cache", Short: "Bazel cache related functionality.", Hidden: true}
	cache.AddCommand(newSetupCacheCmd())

	execution := &cobra.Command{
		Use:    "execution",
		Short:  "Bazel remote execution related functionality.",
		Hidden: true,
	}
	execution.AddCommand(newSetupExecutionCmd())
	invocation := &cobra.Command{Use: "invocation", Short: "Bazel invocation related functionality."}
	invocation.AddCommand(newBazelInvocationListCmd())
	invocation.AddCommand(newBazelInvocationReportCmd())

	worker := &cobra.Command{
		Use:     "worker",
		Aliases: []string{"workers"},
		Short:   "Bazel remote execution worker related functionality.",
	}
	worker.AddCommand(newBazelWorkerListCmd())
	worker.AddCommand(newBazelWorkerInspectCmd())
	worker.AddCommand(newBazelWorkerDrainCmd())

	cmd.AddCommand(cache)
	cmd.AddCommand(execution)
	cmd.AddCommand(invocation)
	cmd.AddCommand(worker)
	cmd.AddCommand(newBazelCreateTokenCmd())
	cmd.AddCommand(newSetupBazelCmd())

	return cmd
}

func newBazelInvocationListCmd() *cobra.Command {
	var output string
	var maxEntries int32
	var since time.Duration

	return fncobra.Cmd(&cobra.Command{
		Use:   "list",
		Short: "List recent Bazel invocations.",
		Args:  cobra.NoArgs,
	}).WithFlags(func(flags *pflag.FlagSet) {
		flags.StringVarP(&output, "output", "o", "plain", "One of plain or json.")
		flags.Int32Var(&maxEntries, "max_entries", 50, "Maximum number of invocations to return (up to 100).")
		fncobra.DurationVar(flags, &since, "since", 0, "Only list invocations started within this duration.")
	}).Do(func(ctx context.Context) error {
		if output != "plain" && output != "json" {
			return fnerrors.Newf("unsupported output format %q, supported values: plain, json", output)
		}
		if maxEntries <= 0 || maxEntries > 100 {
			return fnerrors.Newf("--max_entries must be between 1 and 100")
		}
		if since < 0 {
			return fnerrors.Newf("--since must not be negative")
		}

		tok, err := fnapi.FetchToken(ctx)
		if err != nil {
			return err
		}

		client, conn, err := newBazelServiceClient(ctx, tok)
		if err != nil {
			return err
		}
		defer conn.Close()

		req := &bazelv1beta.ListInvocationsRequest{}
		req.SetMaxEntries(maxEntries)
		if since > 0 {
			req.SetNotOlderThan(timestamppb.New(time.Now().Add(-since)))
		}

		response, err := client.ListInvocations(ctx, req)
		if err != nil {
			return fnerrors.Newf("failed to list Bazel invocations: %w", err)
		}

		return writeBazelInvocationList(ctx, response, output)
	})
}

type bazelInvocationView struct {
	InvocationID string `json:"invocation_id"`
	Command      string `json:"command,omitempty"`
	StartedAt    string `json:"started_at"`
	CompletedAt  string `json:"completed_at,omitempty"`
}

func writeBazelInvocationList(ctx context.Context, response *bazelv1beta.ListInvocationsResponse, output string) error {
	invocations := response.GetInvocations()

	if output == "json" {
		return writeBazelInvocationListJSON(console.Stdout(ctx), invocations)
	}

	if len(invocations) == 0 {
		if _, err := fmt.Fprintln(console.Stdout(ctx), "No Bazel invocations found."); err != nil {
			return fnerrors.InternalError("failed to write Bazel invocations: %w", err)
		}
		return nil
	}

	cols := []tui.Column{
		{Key: "invocation_id", Title: "Invocation ID", MinWidth: 10, MaxWidth: 36},
		{Key: "command", Title: "Command", MinWidth: 10, MaxWidth: 80},
		{Key: "started_at", Title: "Started", MinWidth: 10, MaxWidth: 20},
		{Key: "completed_at", Title: "Completed", MinWidth: 10, MaxWidth: 20},
	}

	return tui.StaticTable(ctx, cols, bazelInvocationRows(invocations))
}

func writeBazelInvocationListJSON(w io.Writer, invocations []*bazelv1beta.InvocationListEntry) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(bazelInvocationViews(invocations)); err != nil {
		return fnerrors.InternalError("failed to encode Bazel invocations: %w", err)
	}
	return nil
}

func bazelInvocationViews(invocations []*bazelv1beta.InvocationListEntry) []bazelInvocationView {
	views := make([]bazelInvocationView, 0, len(invocations))
	for _, invocation := range invocations {
		view := bazelInvocationView{
			InvocationID: invocation.GetInvocationId(),
			StartedAt:    formatBazelInvocationTime(invocation.GetStartedAt()),
		}
		if command := formatBazelInvocationCommand(invocation); command != "" {
			view.Command = command
		}
		if invocation.GetCompletedAt() != nil {
			view.CompletedAt = formatBazelInvocationTime(invocation.GetCompletedAt())
		}
		views = append(views, view)
	}
	return views
}

func bazelInvocationRows(invocations []*bazelv1beta.InvocationListEntry) []tui.Row {
	rows := make([]tui.Row, 0, len(invocations))
	for _, invocation := range invocations {
		command := "-"
		if cmd := formatBazelInvocationCommand(invocation); cmd != "" {
			command = cmd
		}
		rows = append(rows, tui.Row{
			"invocation_id": invocation.GetInvocationId(),
			"command":       command,
			"started_at":    humanizeBazelInvocationTime(invocation.GetStartedAt()),
			"completed_at":  humanizeBazelInvocationTime(invocation.GetCompletedAt()),
		})
	}
	return rows
}

func formatBazelInvocationTime(value *timestamppb.Timestamp) string {
	if value == nil {
		return ""
	}
	return value.AsTime().Format(time.RFC3339)
}

func humanizeBazelInvocationTime(value *timestamppb.Timestamp) string {
	if value == nil {
		return "-"
	}
	return humanize.Time(value.AsTime().Local())
}

// formatBazelInvocationCommand renders the command and target patterns from
// an invocation list entry into a single display string, e.g. "bazel build //foo:bar".
func formatBazelInvocationCommand(entry *bazelv1beta.InvocationListEntry) string {
	command := entry.GetCommand()
	patterns := entry.GetTargetPatterns()

	if command == "" && len(patterns) == 0 {
		return ""
	}

	parts := make([]string, 0, 2+len(patterns))
	if command != "" {
		parts = append(parts, "bazel", command)
	}
	parts = append(parts, patterns...)
	return strings.Join(parts, " ")
}

func newBazelInvocationReportCmd() *cobra.Command {
	return fncobra.Cmd(&cobra.Command{
		Use:   "report [invocation-id]",
		Short: "Stream a JSON report for a Bazel invocation.",
		Args:  cobra.ExactArgs(1),
	}).DoWithArgs(func(ctx context.Context, args []string) error {
		tok, err := fnapi.FetchToken(ctx)
		if err != nil {
			return err
		}

		client, conn, err := newBazelServiceClient(ctx, tok)
		if err != nil {
			return err
		}
		defer conn.Close()

		stream, err := client.StreamInvocationReport(ctx, &bazelv1beta.StreamInvocationReportRequest{InvocationId: args[0]})
		if err != nil {
			return fnerrors.Newf("failed to stream Bazel invocation report: %w", err)
		}

		for {
			record, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fnerrors.Newf("failed to receive Bazel invocation report: %w", err)
			}

			if err := writeBazelInvocationReportRecord(console.Stdout(ctx), record); err != nil {
				return err
			}
		}
	})
}

func writeBazelInvocationReportRecord(w io.Writer, record *bazelv1beta.StreamInvocationReportResponse) error {
	encoded, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(record)
	if err != nil {
		return fnerrors.InternalError("failed to encode Bazel invocation report record: %w", err)
	}

	if _, err := fmt.Fprintln(w, string(encoded)); err != nil {
		return fnerrors.InternalError("failed to write Bazel invocation report record: %w", err)
	}

	return nil
}

// NewBazelCacheCmd returns a "bazel" command with setup directly
// underneath, for use under "nsc cache bazel setup".
func NewBazelCacheCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bazel",
		Short: "Bazel cache related functionality.",
	}

	cmd.AddCommand(newSetupCacheCmd())

	return cmd
}

const defaultBazelCommand = "build"

func newSetupCacheCmd() *cobra.Command {
	var bazelRcPath, output, certPath, bazelCommand, tokenFile string
	var experimentalCacheName string
	var sendBuildEvents, disableBuildEvents, useAbsoluteCredHelperPath, static, experimentalDirect, enableRemoteAssetAPI bool
	var version int64
	var staticDur time.Duration

	return fncobra.Cmd(&cobra.Command{
		Use:   "setup",
		Short: "Set up a remote Bazel cache and generate a bazelrc to use it.",
	}).WithFlags(func(flags *pflag.FlagSet) {
		flags.StringVar(&bazelRcPath, "bazelrc", "", "If specified, write the bazelrc to this path.")
		flags.StringVarP(&output, "output", "o", "plain", "One of plain or json.")
		flags.StringVar(&certPath, "cred_path", "", "If specified, write credentials to this directory. Using this flag also ensures stable file names for all emitted credentials.")
		flags.BoolVar(&sendBuildEvents, "send_build_events", true, "Deprecated: build events are sent by default; use --disable_build_events to opt out.")
		flags.BoolVar(&disableBuildEvents, "disable_build_events", false, "If specified, do not configure Bazel to send build events.")
		flags.BoolVar(&useAbsoluteCredHelperPath, "use_absolute_credentialhelper_path", false, "If specified, use an absolute path to the credential helper binary.")
		flags.StringVar(&tokenFile, "token", "", "Use the bearer token stored at this location for authentication instead of the default. Implies --static.")
		flags.BoolVar(&static, "static", false, "If specified, use a static bearer token in --remote_header instead of a credential helper.")
		flags.BoolVar(&experimentalDirect, "experimental_direct", false, "If specified, configure Bazel to connect directly to the cache endpoint with a freshly issued client certificate.")
		flags.StringVar(&experimentalCacheName, "experimental_cache_name", "", "If specified, request a named experimental Bazel cache backing instance.")
		flags.Int64Var(&version, "version", 1, "Which bazel version to use.")
		fncobra.DurationVar(flags, &staticDur, "static_token_duration", 4*time.Hour, "The minimum duration of the static token configured (requires --static).")
		flags.StringVar(&bazelCommand, "command", defaultBazelCommand, "The bazel command to use in the generated bazelrc (e.g., 'build' or 'common').")
		flags.BoolVar(&enableRemoteAssetAPI, "enable_remote_asset_api", false, "If specified, opt-in to the remote asset API.")

		flags.MarkHidden("cred_path")
		flags.MarkHidden("use_absolute_credentialhelper_path")
		flags.MarkHidden("send_build_events")
		flags.MarkHidden("version")
	}).Do(func(ctx context.Context) error {
		disableBuildEvents = disableBuildEvents || !sendBuildEvents

		var tokenSource api.TokenSource
		if tokenFile != "" {
			loaded, err := loadTokenFromFile(tokenFile)
			if err != nil {
				return fnerrors.Newf("failed to load token from file: %w", err)
			}
			tokenSource = loaded
			static = true
		} else {
			loaded, err := fnapi.FetchToken(ctx)
			if err != nil {
				return err
			}
			tokenSource = loaded
		}
		client := fnapi.NewBazelCacheServiceClientWithToken(tokenSource)

		if experimentalDirect && static {
			return fnerrors.Newf("--experimental_direct may not be used with --static")
		}

		msg := makeEnsureBazelCacheRequest(version, experimentalDirect, enableRemoteAssetAPI, experimentalCacheName)

		resp, err := retryBazelProvisioning(ctx, func() (*connect.Response[bazelv1beta.EnsureBazelCacheResponse], error) {
			return client.EnsureBazelCache(ctx, connect.NewRequest(msg))
		})
		if err != nil {
			return fnerrors.Newf("failed to provision bazel cache: %w", err)
		}

		response := resp.Msg
		if response.GetCacheEndpoint() == "" {
			return fnerrors.Newf("did not receive a valid cache endpoint")
		}

		useWorkloadMtls := response.GetUseWorkloadMtls()
		if useWorkloadMtls && static {
			return fnerrors.Newf("server requires workload mTLS; --static may not be used")
		}

		if certPath != "" {
			if err := os.MkdirAll(certPath, 0755); err != nil {
				return fnerrors.Newf("failed to create certificate directory: %w", err)
			}
		}

		var expiresAt *time.Time
		if response.GetExpiresAt() != nil {
			t := response.GetExpiresAt().AsTime()
			expiresAt = &t
		}

		out := baseBazelSetup(response, expiresAt)

		// The three auth modes below are mutually exclusive: workload mTLS
		// (client cert issued on the fly), credential helper (auth handled by
		// an external binary per request), or legacy TLS material returned in
		// the response. Pick exactly one.
		switch {
		case useWorkloadMtls:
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

			if certPath == "" {
				loc, err := writeTempFile(bazelCachePathBase, "*.cert", []byte(clientCertPem))
				if err != nil {
					return fnerrors.Newf("failed to create temp file: %w", err)
				}

				out.ClientCert = loc
			} else {
				out.ClientCert = filepath.Join(certPath, "client.cert")

				if err := writeCredentialFile(out.ClientCert, []byte(clientCertPem)); err != nil {
					return err
				}
			}

			if certPath == "" {
				loc, err := writeTempFile(bazelCachePathBase, "*.key", privateKeyPem)
				if err != nil {
					return fnerrors.Newf("failed to create temp file: %w", err)
				}

				out.ClientKey = loc
			} else {
				out.ClientKey = filepath.Join(certPath, "client.key")

				if err := writeCredentialFile(out.ClientKey, privateKeyPem); err != nil {
					return err
				}
			}

		case len(response.GetCredentialHelperDomains()) > 0:
			// Credential helper is the sole auth mechanism; baseBazelSetup
			// already populated CredentialHelperDomains and the HTTPS endpoint.
			// Do not also emit TLS client cert/key/CA.

		default:
			if len(response.GetServerCaPem()) > 0 {
				if certPath == "" {
					loc, err := writeTempFile(bazelCachePathBase, "*.cert", []byte(response.GetServerCaPem()))
					if err != nil {
						return fnerrors.Newf("failed to create temp file: %w", err)
					}

					out.ServerCaCert = loc
				} else {
					out.ServerCaCert = filepath.Join(certPath, "server_ca.cert")

					if err := writeCredentialFile(out.ServerCaCert, []byte(response.GetServerCaPem())); err != nil {
						return err
					}
				}
			}

			if len(response.GetClientCertPem()) > 0 {
				if certPath == "" {
					loc, err := writeTempFile(bazelCachePathBase, "*.cert", []byte(response.GetClientCertPem()))
					if err != nil {
						return fnerrors.Newf("failed to create temp file: %w", err)
					}

					out.ClientCert = loc
				} else {
					out.ClientCert = filepath.Join(certPath, "client.cert")

					if err := writeCredentialFile(out.ClientCert, []byte(response.GetClientCertPem())); err != nil {
						return err
					}
				}
			}

			if len(response.GetClientKeyPem()) > 0 {
				if certPath == "" {
					loc, err := writeTempFile(bazelCachePathBase, "*.key", []byte(response.GetClientKeyPem()))
					if err != nil {
						return fnerrors.Newf("failed to create temp file: %w", err)
					}

					out.ClientKey = loc
				} else {
					out.ClientKey = filepath.Join(certPath, "client.key")

					if err := writeCredentialFile(out.ClientKey, []byte(response.GetClientKeyPem())); err != nil {
						return err
					}
				}
			}
		}

		if static {
			if response.GetHttpsCacheEndpoint() == "" {
				return fnerrors.Newf("--static requires HTTPS cache endpoint but it was not provided")
			}

			token, err := tokenSource.IssueToken(ctx, staticDur, false)
			if err != nil {
				return fnerrors.Newf("failed to issue bearer token: %w", err)
			}

			out.Endpoint = response.GetHttpsCacheEndpoint()
			out.ServerCaCert = ""
			out.ClientCert = ""
			out.ClientKey = ""
			out.CredentialHelperDomains = nil
			out.StaticToken = token
		}

		if response.GetRemoteAssetEndpoint() != "" {
			out.RemoteAssetEndpoint = response.GetRemoteAssetEndpoint()
		}

		readinessToken := out.StaticToken
		if readinessToken == "" && len(out.CredentialHelperDomains) > 0 {
			readinessToken, err = tokenSource.IssueToken(ctx, bazelCacheReadinessTimeout, false)
			if err != nil {
				return fnerrors.Newf("failed to issue token for bazel cache readiness check: %w", err)
			}
		}
		if err := waitForBazelCacheReady(ctx, bazelCacheReadinessConfig{
			endpoint:    out.Endpoint,
			serverCA:    out.ServerCaCert,
			clientCert:  out.ClientCert,
			clientKey:   out.ClientKey,
			bearerToken: readinessToken,
			waitTimeout: bazelCacheReadinessTimeout,
		}); err != nil {
			return fnerrors.Newf("failed waiting for bazel cache readiness: %w", err)
		}
		if disableBuildEvents {
			out.BuildEventEndpoint = ""
		}

		// If set, we always generate a bazelrc file.
		if bazelRcPath != "" {
			data, err := toBazelConfig(ctx, out, useAbsoluteCredHelperPath, bazelCommand, disableBuildEvents)
			if err != nil {
				return err
			}

			if err := writeCredentialFile(bazelRcPath, data); err != nil {
				return err
			}
		}

		switch output {
		case "json":
			d := json.NewEncoder(console.Stdout(ctx))
			d.SetIndent("", "  ")
			if err := d.Encode(out); err != nil {
				return fnerrors.InternalError("failed to encode token as JSON output: %w", err)
			}

		default:
			if output != "" && output != "plain" {
				fmt.Fprintf(console.Warnings(ctx), "unsupported output %q, defaulting to plain\n", output)
			}

			// For plain output, flush the state to a temp bazelrc if none is written yet.
			if bazelRcPath == "" {
				data, err := toBazelConfig(ctx, out, useAbsoluteCredHelperPath, bazelCommand, disableBuildEvents)
				if err != nil {
					return err
				}

				loc, err := writeTempFile(bazelCachePathBase, "*.bazelrc", data)
				if err != nil {
					return fnerrors.Newf("failed to create temp file: %w", err)
				}

				bazelRcPath = loc
			}

			fmt.Fprintf(console.Stdout(ctx), "Wrote bazelrc configuration for remote cache to %s.\n", bazelRcPath)

			style := colors.Ctx(ctx)
			fmt.Fprintf(console.Stdout(ctx), "\nStart using it by adding:\n")
			fmt.Fprintf(console.Stdout(ctx), "  %s", style.Highlight.Apply(fmt.Sprintf("--bazelrc=%s\n", bazelRcPath)))
		}

		return nil
	})
}

func makeEnsureBazelCacheRequest(version int64, experimentalDirect, enableRemoteAsset bool, experimentalCacheName string) *bazelv1beta.EnsureBazelCacheRequest {
	msg := &bazelv1beta.EnsureBazelCacheRequest{}
	msg.SetVersion(version)
	msg.SetExperimentalDirectMtls(experimentalDirect)
	msg.SetExperimentalCacheName(experimentalCacheName)
	msg.SetEnableRemoteAssetApi(enableRemoteAsset)

	return msg
}

func baseBazelSetup(response *bazelv1beta.EnsureBazelCacheResponse, expiresAt *time.Time) bazelSetup {
	out := bazelSetup{
		Endpoint:           response.GetCacheEndpoint(),
		ExpiresAt:          expiresAt,
		BuildEventEndpoint: response.GetBuildEventEndpoint(),
	}

	if len(response.GetCredentialHelperDomains()) > 0 && !response.GetUseWorkloadMtls() {
		out.Endpoint = response.GetHttpsCacheEndpoint()
		out.CredentialHelperDomains = response.GetCredentialHelperDomains()
	}

	return out
}

func convertECPrivateKeyToPKCS8(privateKeyPem []byte) ([]byte, error) {
	block, _ := pem.Decode(privateKeyPem)
	if block == nil {
		return nil, fnerrors.New("failed to decode private key PEM")
	}

	privateKey, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}

	privateKeyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, err
	}

	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKeyBytes}), nil
}

func writeTempFile(base, pattern string, content []byte) (string, error) {
	f, err := dirs.CreateUserTemp(base, pattern)
	if err != nil {
		return "", fnerrors.Newf("failed to create temp file: %w", err)
	}

	if _, err := f.Write(content); err != nil {
		return "", fnerrors.Newf("failed to write to %s: %w", f.Name(), err)
	}

	if err := f.Close(); err != nil {
		return "", fnerrors.Newf("failed to close %s: %w", f.Name(), err)
	}

	return f.Name(), nil
}

func toBazelConfig(ctx context.Context, out bazelSetup, useAbsoluteCredHelperPath bool, command string, disableBuildEvents bool) ([]byte, error) {
	var buffer bytes.Buffer
	if _, err := buffer.WriteString(fmt.Sprintf("%s --remote_cache=%s\n", command, out.Endpoint)); err != nil {
		return nil, fnerrors.Newf("failed to append cache endpoint: %w", err)
	}

	if len(out.ServerCaCert) > 0 {
		if _, err := buffer.WriteString(fmt.Sprintf("%s --tls_certificate=%s\n", command, out.ServerCaCert)); err != nil {
			return nil, fnerrors.Newf("failed to append tls_certificate config: %w", err)
		}
	}

	if len(out.ClientCert) > 0 {
		if _, err := buffer.WriteString(fmt.Sprintf("%s --tls_client_certificate=%s\n", command, out.ClientCert)); err != nil {
			return nil, fnerrors.Newf("failed to append tls_client_certificate config: %w", err)
		}
	}

	if len(out.ClientKey) > 0 {
		if _, err := buffer.WriteString(fmt.Sprintf("%s --tls_client_key=%s\n", command, out.ClientKey)); err != nil {
			return nil, fnerrors.Newf("failed to append tls_client_key config: %w", err)
		}
	}

	if out.BuildEventEndpoint != "" && !disableBuildEvents {
		if _, err := buffer.WriteString(fmt.Sprintf("%s --bes_backend=%s\n", command, out.BuildEventEndpoint)); err != nil {
			return nil, fnerrors.Newf("failed to append bes_backend: %w", err)
		}
	}

	if out.RemoteAssetEndpoint != "" {
		if _, err := buffer.WriteString(fmt.Sprintf("%s --experimental_remote_downloader=%s\n", command, out.RemoteAssetEndpoint)); err != nil {
			return nil, fnerrors.Newf("failed to append experimental_remote_downloader: %w", err)
		}
	}

	if out.StaticToken != "" {
		if _, err := buffer.WriteString(fmt.Sprintf("%s --remote_header=x-nsc-ingress-auth=Bearer\\ %s\n", command, out.StaticToken)); err != nil {
			return nil, fnerrors.Newf("failed to append x-nsc-ingress-auth header: %w", err)
		}
		if out.BuildEventEndpoint != "" && !disableBuildEvents {
			if _, err := buffer.WriteString(fmt.Sprintf("%s --bes_header=Authorization=Bearer\\ %s\n", command, out.StaticToken)); err != nil {
				return nil, fnerrors.Newf("failed to append authorization BES header: %w", err)
			}
			if _, err := buffer.WriteString(fmt.Sprintf("%s --bes_header=x-nsc-ingress-auth=Bearer\\ %s\n", command, out.StaticToken)); err != nil {
				return nil, fnerrors.Newf("failed to append x-nsc-ingress-auth BES header: %w", err)
			}
		}
	} else if len(out.CredentialHelperDomains) > 0 {
		path, err := exec.LookPath(BazelCredHelperBinary)
		if err != nil {
			stdout := console.Stdout(ctx)
			style := colors.Ctx(ctx)

			if errors.Is(err, exec.ErrNotFound) {
				fmt.Fprintln(stdout)
				fmt.Fprint(stdout, style.Highlight.Apply(fmt.Sprintf("We didn't find %s in your $PATH.", BazelCredHelperBinary)))
				fmt.Fprintf(stdout, "\nIt's usually installed along-side nsc; so if you have added nsc to the $PATH, %s will also be available.\n", BazelCredHelperBinary)
				fmt.Fprintf(stdout, "\nWhile your $PATH is not updated, accessing the remote bazel cache won't work.\n")
			}
			if !errors.Is(err, exec.ErrNotFound) || useAbsoluteCredHelperPath {
				return nil, fnerrors.Newf("failed to look up %s in $PATH: %w", BazelCredHelperBinary, err)
			}
		}

		for _, domain := range out.CredentialHelperDomains {
			credHelper := BazelCredHelperBinary
			if useAbsoluteCredHelperPath {
				credHelper = path
			}
			if _, err := buffer.WriteString(fmt.Sprintf("%s --credential_helper=*.%s=%s\n", command, domain, credHelper)); err != nil {
				return nil, fnerrors.Newf("failed to append credential_helper: %w", err)
			}
		}
	}

	return buffer.Bytes(), nil
}

type bazelSetup struct {
	Endpoint                string     `json:"endpoint,omitempty"`
	ServerCaCert            string     `json:"server_ca_cert,omitempty"`
	ClientCert              string     `json:"client_cert,omitempty"`
	ClientKey               string     `json:"client_key,omitempty"`
	ExpiresAt               *time.Time `json:"expires_at,omitempty"`
	CredentialHelperDomains []string   `json:"credential_helper_domains,omitempty"`
	BuildEventEndpoint      string     `json:"build_event_endpoint,omitempty"`
	RemoteAssetEndpoint     string     `json:"remote_asset_endpoint,omitempty"`
	StaticToken             string     `json:"static_token,omitempty"`
}
