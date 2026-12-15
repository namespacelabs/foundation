// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	executionv2 "buf.build/gen/go/namespace/bazel/protocolbuffers/go/build/bazel/remote/execution/v2"
	bazelv1beta "buf.build/gen/go/namespace/cloud/protocolbuffers/go/proto/namespace/cloud/integrations/bazel/v1beta"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
)

const (
	bazelStorageReadOnlyGrpcPort  = 8084
	bazelStorageReadWriteGrpcPort = 8082
	bazelBatchReadBlobsMethod     = "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs"
	bazelPlainMaxOutputs          = 5
	bazelPlainMaxCommandLen       = 240
)

var bazelLegacyStorageRe = regexp.MustCompile(`^bazel-exec-(?:static-)?(?:(?:observe|apply)-)?storage-(?:i-)?(.+)$`)

type bazelWorkerInspectView struct {
	bazelWorkerView
	ActiveOperations []bazelWorkerOperationView `json:"active_operations"`
}

type bazelWorkerOperationView struct {
	Name              string                   `json:"name"`
	Stage             string                   `json:"stage,omitempty"`
	ActionDigestHash  string                   `json:"action_digest_hash,omitempty"`
	ActionDigestSize  int64                    `json:"action_digest_size,omitempty"`
	DigestFunction    string                   `json:"digest_function,omitempty"`
	ExecutionPriority *int32                   `json:"execution_priority,omitempty"`
	CreatedAt         string                   `json:"created_at,omitempty"`
	QueuedAt          string                   `json:"queued_at,omitempty"`
	WorkerStartedAt   string                   `json:"worker_started_at,omitempty"`
	Action            *bazelResolvedActionView `json:"action,omitempty"`
}

type bazelResolvedActionView struct {
	Arguments          []string          `json:"arguments,omitempty"`
	Outputs            []string          `json:"outputs,omitempty"`
	WorkingDirectory   string            `json:"working_directory,omitempty"`
	TimeoutSeconds     float64           `json:"timeout_seconds,omitempty"`
	DoNotCache         bool              `json:"do_not_cache,omitempty"`
	PlatformProperties map[string]string `json:"platform_properties,omitempty"`
}

type casBatchReadFunc func(ctx context.Context, req *executionv2.BatchReadBlobsRequest) (*executionv2.BatchReadBlobsResponse, error)

func newBazelWorkerInspectCmd() *cobra.Command {
	var output, clusterName, site string
	resolveActions := true

	return fncobra.Cmd(&cobra.Command{
		Use:   "inspect <worker-id>",
		Short: "Inspect a Bazel remote execution worker and its active operations.",
		Args:  cobra.ExactArgs(1),
	}).WithFlags(func(flags *pflag.FlagSet) {
		flags.StringVarP(&output, "output", "o", "plain", "One of plain or json.")
		flags.StringVar(&clusterName, "cluster_name", "", "Filter to workers in the specified Bazel cluster.")
		flags.StringVar(&site, "site", "", "Filter to workers in the specified site.")
		flags.BoolVar(&resolveActions, "resolve_actions", true, "Resolve active operation digests against cluster CAS to show commands and outputs.")
	}).DoWithArgs(func(ctx context.Context, args []string) error {
		if output != "plain" && output != "json" {
			return fnerrors.BadInputError("unsupported output format %q, supported values: plain, json", output)
		}

		workerID := strings.TrimSpace(args[0])
		if workerID == "" {
			return fnerrors.BadInputError("worker ID must not be empty")
		}

		token, err := fnapi.IssueToken(ctx, bazelSchedulerTokenDuration)
		if err != nil {
			return err
		}

		workers, unreachableCount, err := fetchBazelWorkers(ctx, token, clusterName, site)
		if err != nil {
			return err
		}

		worker, err := selectWorkerToInspect(workers, workerID, unreachableCount)
		if err != nil {
			return err
		}

		ops := collectWorkerOperations(worker)
		var resolved map[casDigestKey]*bazelResolvedActionView
		if resolveActions && hasActionDigests(ops) {
			resolved, err = resolveClusterWorkerActions(ctx, token, worker, ops)
			if err != nil {
				fmt.Fprintf(console.Warnings(ctx), "failed to resolve actions from CAS: %v\n", err)
			}
		}

		view := buildBazelWorkerInspectView(worker, ops, resolved)
		return writeBazelWorkerInspect(ctx, view, output, time.Now())
	})
}

func selectWorkerToInspect(workers []bazelClusterWorker, workerID string, unreachableCount int) (bazelClusterWorker, error) {
	matches := matchWorkersByID(workers, workerID)
	if len(matches) == 0 {
		if unreachableCount > 0 {
			return bazelClusterWorker{}, fnerrors.Newf("worker %q is not connected on any responding scheduler (%d scheduler(s) unreachable)", workerID, unreachableCount)
		}
		return bazelClusterWorker{}, fnerrors.Newf("worker %q is not connected", workerID)
	}
	if len(matches) > 1 {
		return bazelClusterWorker{}, fnerrors.BadInputError("worker name %q matches multiple workers; specify the worker instance ID or --cluster_name", workerID)
	}
	return matches[0], nil
}

func collectWorkerOperations(worker bazelClusterWorker) []schedulerOperationStatus {
	byName := map[string]schedulerOperationStatus{}

	// Registrations are ordered newest-first, so the first report of an operation wins.
	for _, reg := range worker.Registrations {
		activeSet := map[string]bool{}
		for _, opName := range reg.Worker.ActiveOperationNames {
			if opName != "" {
				activeSet[opName] = true
			}
		}
		if reg.Worker.OperationName != "" {
			activeSet[reg.Worker.OperationName] = true
		}

		for _, op := range reg.OngoingOperations {
			if op.Name == "" {
				continue
			}
			if (reg.Worker.Name != "" && op.Worker == reg.Worker.Name) || activeSet[op.Name] {
				if _, exists := byName[op.Name]; !exists {
					byName[op.Name] = op
				}
			}
		}

		for opName := range activeSet {
			if _, exists := byName[opName]; !exists {
				byName[opName] = schedulerOperationStatus{
					Name:   opName,
					Stage:  "EXECUTING",
					Worker: reg.Worker.Name,
				}
			}
		}
	}

	ops := make([]schedulerOperationStatus, 0, len(byName))
	for _, op := range byName {
		ops = append(ops, op)
	}
	slices.SortFunc(ops, func(a, b schedulerOperationStatus) int {
		ta := operationSortTime(a)
		tb := operationSortTime(b)
		if !ta.Equal(tb) {
			if ta.IsZero() {
				return 1
			}
			if tb.IsZero() {
				return -1
			}
			if ta.Before(tb) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return ops
}

func operationSortTime(op schedulerOperationStatus) time.Time {
	for _, raw := range []string{op.WorkerStartedAt, op.QueuedAt, op.CreatedAt} {
		if raw == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func hasActionDigests(ops []schedulerOperationStatus) bool {
	for _, op := range ops {
		if op.ActionDigestHash != "" {
			return true
		}
	}
	return false
}

type casDigestKey struct {
	fn   executionv2.DigestFunction_Value
	hash string
	size int64
}

func resolveClusterWorkerActions(
	ctx context.Context,
	token string,
	worker bazelClusterWorker,
	ops []schedulerOperationStatus,
) (map[casDigestKey]*bazelResolvedActionView, error) {
	list, err := api.ListClusters(ctx, api.Methods, api.ListOpts{
		All:        true,
		MaxEntries: bazelSchedulerListMaxEntries,
		Labels: map[string]string{
			"bazel.purpose": "storage",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("list Bazel storage instances: %w", err)
	}

	endpoint, err := resolveClusterStorageEndpoint(ctx, worker, list.Clusters, listSchedulerIngresses, lookupBazelStorageEndpoint)
	if err != nil {
		return nil, err
	}

	parsed, err := parseBazelCacheEndpoint(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse Bazel storage endpoint %q: %w", endpoint, err)
	}

	var transportCredentials credentials.TransportCredentials
	if parsed.secure {
		transportCredentials = credentials.NewTLS(&tls.Config{ServerName: parsed.serverName})
	} else {
		transportCredentials = insecure.NewCredentials()
	}

	conn, err := grpc.NewClient(parsed.target, grpc.WithTransportCredentials(transportCredentials))
	if err != nil {
		return nil, fmt.Errorf("dial Bazel storage %q: %w", parsed.target, err)
	}
	defer conn.Close()

	readFn := func(ctx context.Context, req *executionv2.BatchReadBlobsRequest) (*executionv2.BatchReadBlobsResponse, error) {
		callCtx, cancel := context.WithTimeout(ctx, bazelSchedulerControlTimeout)
		defer cancel()
		if token != "" {
			bearer := "Bearer " + token
			callCtx = metadata.AppendToOutgoingContext(callCtx, "authorization", bearer, "x-nsc-ingress-auth", bearer)
		}
		resp := &executionv2.BatchReadBlobsResponse{}
		if err := conn.Invoke(callCtx, bazelBatchReadBlobsMethod, req, resp); err != nil {
			return nil, err
		}
		return resp, nil
	}

	return resolveActionsFromCAS(ctx, ops, readFn)
}

func resolveClusterStorageEndpoint(
	ctx context.Context,
	worker bazelClusterWorker,
	storageInstances []api.KubernetesClusterMetadata,
	fetchIngresses func(context.Context, api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error),
	lookupEndpoint func(context.Context, string) (string, error),
) (string, error) {
	candidates := matchClusterStorageInstances(worker, storageInstances)
	if len(candidates) == 0 {
		if lookupEndpoint != nil {
			endpoint, err := lookupEndpoint(ctx, worker.Cluster)
			if err == nil && endpoint != "" {
				return endpoint, nil
			}
			if err != nil {
				return "", fmt.Errorf("no running storage instance found for cluster %q (storage lookup failed: %w)", worker.Cluster, err)
			}
		}
		return "", fmt.Errorf("no running storage instance found for cluster %q", worker.Cluster)
	}

	var lastErr error
	for _, candidate := range candidates {
		if host := storagePublicGrpcHost(candidate); host != "" {
			return "grpcs://" + net.JoinHostPort(host, "443"), nil
		}
		if fetchIngresses == nil {
			continue
		}
		ingresses, err := fetchIngresses(ctx, candidate)
		if err != nil {
			lastErr = err
			continue
		}
		if host := storagePublicGrpcHostFromIngresses(ingresses); host != "" {
			return "grpcs://" + net.JoinHostPort(host, "443"), nil
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("no public storage endpoint available: %w", lastErr)
	}
	return "", errors.New("no public storage endpoint available")
}

func lookupBazelStorageEndpoint(ctx context.Context, clusterName string) (string, error) {
	tok, err := fnapi.FetchToken(ctx)
	if err != nil {
		return "", err
	}
	client, conn, err := newBazelServiceClient(ctx, tok)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	callCtx, cancel := context.WithTimeout(ctx, bazelSchedulerControlTimeout)
	defer cancel()

	req := makeEnsureBazelStorageClusterRequest(
		clusterName,
		bazelv1beta.BazelExecutionAuthMode_BAZEL_EXECUTION_AUTH_MODE_STATIC,
		false,
		bazelv1beta.BazelStorageAccessMode_BAZEL_STORAGE_ACCESS_MODE_READ_ONLY,
	)
	resp, err := client.EnsureStorageCluster(callCtx, req)
	if err != nil {
		return "", err
	}
	return resp.GetStorageEndpoint(), nil
}

func matchClusterStorageInstances(worker bazelClusterWorker, instances []api.KubernetesClusterMetadata) []api.KubernetesClusterMetadata {
	legacyStorageIDs := map[string]bool{}
	for _, reg := range worker.Registrations {
		if match := bazelLegacySchedulerRe.FindStringSubmatch(reg.Scheduler.UniqueTag); len(match) > 2 {
			legacyStorageIDs[match[2]] = true
		}
	}

	var matched []api.KubernetesClusterMetadata
	seen := map[string]bool{}
	for _, instance := range instances {
		if !isRunningBazelScheduler(instance) {
			continue
		}
		if clusterLabel(instance, "bazel.purpose") != "storage" {
			continue
		}
		if seen[instance.ClusterId] {
			continue
		}
		seen[instance.ClusterId] = true

		if legacyStorageIDs[instance.ClusterId] {
			matched = append(matched, instance)
			continue
		}

		name := clusterLabel(instance, "bazel.cluster")
		if name == "" {
			if match := bazelLegacyStorageRe.FindStringSubmatch(instance.UniqueTag); len(match) > 1 {
				name = match[1]
			}
		}
		if name == "" {
			name = instance.UniqueTag
		}
		if name == "" {
			name = instance.ClusterId
		}

		site := instance.Site
		if site == "" {
			site = instance.IngressDomain
		}

		if name == worker.Cluster && (worker.Site == "" || site == worker.Site) {
			matched = append(matched, instance)
		}
	}

	slices.SortFunc(matched, func(a, b api.KubernetesClusterMetadata) int {
		return strings.Compare(a.ClusterId, b.ClusterId)
	})
	return matched
}

func storagePublicGrpcHost(instance api.KubernetesClusterMetadata) string {
	var rwHost string
	for _, container := range instance.InitialContainers {
		for _, port := range container.ExportedPort {
			if port.IngressFqdn == "" {
				continue
			}
			if port.ContainerPort == bazelStorageReadOnlyGrpcPort {
				return port.IngressFqdn
			}
			if port.ContainerPort == bazelStorageReadWriteGrpcPort && rwHost == "" {
				rwHost = port.IngressFqdn
			}
		}
	}
	return rwHost
}

func storagePublicGrpcHostFromIngresses(ingresses *api.ListIngressesResponse) string {
	if ingresses == nil {
		return ""
	}
	var rwHost string
	for _, port := range ingresses.ExportedInstancePort {
		if port.IngressFqdn == "" {
			continue
		}
		if port.Port == bazelStorageReadOnlyGrpcPort {
			return port.IngressFqdn
		}
		if port.Port == bazelStorageReadWriteGrpcPort && rwHost == "" {
			rwHost = port.IngressFqdn
		}
	}
	return rwHost
}

func resolveActionsFromCAS(
	ctx context.Context,
	ops []schedulerOperationStatus,
	batchRead casBatchReadFunc,
) (map[casDigestKey]*bazelResolvedActionView, error) {
	byFn := map[executionv2.DigestFunction_Value][]*executionv2.Digest{}
	seenAction := map[casDigestKey]bool{}

	for _, op := range ops {
		if op.ActionDigestHash == "" {
			continue
		}
		fn := parseDigestFunction(op.DigestFunction)
		key := casDigestKey{fn: fn, hash: op.ActionDigestHash, size: int64(op.ActionDigestSize)}
		if seenAction[key] {
			continue
		}
		seenAction[key] = true
		byFn[fn] = append(byFn[fn], &executionv2.Digest{
			Hash:      op.ActionDigestHash,
			SizeBytes: int64(op.ActionDigestSize),
		})
	}
	if len(byFn) == 0 {
		return nil, nil
	}

	resolved := map[casDigestKey]*bazelResolvedActionView{}
	var errs []error

	for fn, actionDigests := range byFn {
		actionResp, err := batchRead(ctx, &executionv2.BatchReadBlobsRequest{
			Digests:        actionDigests,
			DigestFunction: fn,
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}

		actionsByKey := map[casDigestKey]*executionv2.Action{}
		var cmdDigests []*executionv2.Digest
		seenCmd := map[casDigestKey]bool{}

		for _, item := range actionResp.GetResponses() {
			if item.GetStatus().GetCode() != int32(codes.OK) || item.GetDigest() == nil {
				continue
			}
			if item.GetCompressor() != executionv2.Compressor_IDENTITY {
				continue
			}
			action := &executionv2.Action{}
			if err := proto.Unmarshal(item.GetData(), action); err != nil {
				continue
			}
			key := casDigestKey{
				fn:   fn,
				hash: item.GetDigest().GetHash(),
				size: item.GetDigest().GetSizeBytes(),
			}
			actionsByKey[key] = action
			if cmdDigest := action.GetCommandDigest(); cmdDigest != nil && cmdDigest.GetHash() != "" {
				cmdKey := casDigestKey{fn: fn, hash: cmdDigest.GetHash(), size: cmdDigest.GetSizeBytes()}
				if !seenCmd[cmdKey] {
					seenCmd[cmdKey] = true
					cmdDigests = append(cmdDigests, cmdDigest)
				}
			}
		}

		commandsByKey := map[casDigestKey]*executionv2.Command{}
		if len(cmdDigests) > 0 {
			cmdResp, err := batchRead(ctx, &executionv2.BatchReadBlobsRequest{
				Digests:        cmdDigests,
				DigestFunction: fn,
			})
			if err != nil {
				errs = append(errs, err)
			} else {
				for _, item := range cmdResp.GetResponses() {
					if item.GetStatus().GetCode() != int32(codes.OK) || item.GetDigest() == nil {
						continue
					}
					if item.GetCompressor() != executionv2.Compressor_IDENTITY {
						continue
					}
					command := &executionv2.Command{}
					if err := proto.Unmarshal(item.GetData(), command); err != nil {
						continue
					}
					cmdKey := casDigestKey{
						fn:   fn,
						hash: item.GetDigest().GetHash(),
						size: item.GetDigest().GetSizeBytes(),
					}
					commandsByKey[cmdKey] = command
				}
			}
		}

		for key, action := range actionsByKey {
			var command *executionv2.Command
			if cmdDigest := action.GetCommandDigest(); cmdDigest != nil {
				command = commandsByKey[casDigestKey{fn: fn, hash: cmdDigest.GetHash(), size: cmdDigest.GetSizeBytes()}]
			}
			resolved[key] = buildResolvedActionView(action, command)
		}
	}

	if len(resolved) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return resolved, nil
}

func buildResolvedActionView(action *executionv2.Action, command *executionv2.Command) *bazelResolvedActionView {
	view := &bazelResolvedActionView{
		DoNotCache: action.GetDoNotCache(),
	}
	if timeout := action.GetTimeout(); timeout != nil {
		view.TimeoutSeconds = timeout.AsDuration().Seconds()
	}

	var platform *executionv2.Platform
	if action.GetPlatform() != nil && len(action.GetPlatform().GetProperties()) > 0 {
		platform = action.GetPlatform()
	}
	if command != nil {
		view.Arguments = command.GetArguments()
		view.WorkingDirectory = command.GetWorkingDirectory()
		if len(command.GetOutputPaths()) > 0 {
			view.Outputs = command.GetOutputPaths()
		} else {
			outputs := make([]string, 0, len(command.GetOutputFiles())+len(command.GetOutputDirectories()))
			outputs = append(outputs, command.GetOutputFiles()...)
			outputs = append(outputs, command.GetOutputDirectories()...)
			view.Outputs = outputs
		}
		if platform == nil && command.GetPlatform() != nil && len(command.GetPlatform().GetProperties()) > 0 {
			platform = command.GetPlatform()
		}
	}
	if platform != nil {
		props := make(map[string]string, len(platform.GetProperties()))
		for _, prop := range platform.GetProperties() {
			if prop.GetName() != "" {
				props[prop.GetName()] = prop.GetValue()
			}
		}
		if len(props) > 0 {
			view.PlatformProperties = props
		}
	}
	return view
}

func parseDigestFunction(raw string) executionv2.DigestFunction_Value {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return executionv2.DigestFunction_UNKNOWN
	}
	if v, ok := executionv2.DigestFunction_Value_value[strings.ToUpper(trimmed)]; ok {
		return executionv2.DigestFunction_Value(v)
	}
	if n, err := strconv.ParseInt(trimmed, 10, 32); err == nil {
		return executionv2.DigestFunction_Value(n)
	}
	return executionv2.DigestFunction_UNKNOWN
}

func buildBazelWorkerInspectView(
	worker bazelClusterWorker,
	ops []schedulerOperationStatus,
	resolved map[casDigestKey]*bazelResolvedActionView,
) bazelWorkerInspectView {
	base := bazelWorkerViews([]bazelClusterWorker{worker})[0]
	opViews := make([]bazelWorkerOperationView, 0, len(ops))
	for _, op := range ops {
		opView := bazelWorkerOperationView{
			Name:              op.Name,
			Stage:             op.Stage,
			ActionDigestHash:  op.ActionDigestHash,
			ActionDigestSize:  int64(op.ActionDigestSize),
			DigestFunction:    op.DigestFunction,
			ExecutionPriority: op.ExecutionPriority,
			CreatedAt:         op.CreatedAt,
			QueuedAt:          op.QueuedAt,
			WorkerStartedAt:   op.WorkerStartedAt,
		}
		if op.ActionDigestHash != "" && len(resolved) > 0 {
			key := casDigestKey{
				fn:   parseDigestFunction(op.DigestFunction),
				hash: op.ActionDigestHash,
				size: int64(op.ActionDigestSize),
			}
			opView.Action = resolved[key]
		}
		opViews = append(opViews, opView)
	}
	return bazelWorkerInspectView{
		bazelWorkerView:  base,
		ActiveOperations: opViews,
	}
}

func writeBazelWorkerInspect(ctx context.Context, view bazelWorkerInspectView, output string, now time.Time) error {
	stdout := console.Stdout(ctx)
	if output == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(view); err != nil {
			return fnerrors.InternalError("failed to encode Bazel worker details: %w", err)
		}
		return nil
	}
	return writeBazelWorkerInspectPlain(stdout, view, now)
}

func writeBazelWorkerInspectPlain(w io.Writer, view bazelWorkerInspectView, now time.Time) error {
	workerLabel := view.InstanceID
	if workerLabel == "" {
		workerLabel = view.Name
	} else if view.Name != "" && view.Name != view.InstanceID {
		workerLabel = fmt.Sprintf("%s (%s)", view.InstanceID, view.Name)
	}

	clusterLabel := view.Cluster
	if view.Site != "" {
		clusterLabel = fmt.Sprintf("%s (%s)", view.Cluster, view.Site)
	}

	platform := view.Platform
	if platform == "" {
		platform = "-"
	}
	pool := view.Pool
	if pool == "" {
		pool = "default"
	}

	cpus := "unlimited"
	if view.CPUCount > 0 {
		cpus = strconv.FormatUint(uint64(view.CPUCount), 10)
	}

	cache := "-"
	if view.LocalCacheMaxSizeBytes > 0 {
		sizeBytes := max(view.LocalCacheSizeBytes, 0)
		cache = fmt.Sprintf("%s / %s", humanize.IBytes(uint64(sizeBytes)), humanize.IBytes(uint64(view.LocalCacheMaxSizeBytes)))
	}

	lines := []string{
		fmt.Sprintf("Worker:       %s", workerLabel),
		fmt.Sprintf("Cluster:      %s", clusterLabel),
		fmt.Sprintf("State:        %s (%d/%d slots, %d completed)", view.State, view.ActiveSlots, view.SlotCount, view.CompletedOperations),
		fmt.Sprintf("Platform:     %s (pool: %s)", platform, pool),
		fmt.Sprintf("CPUs:         %s", cpus),
		fmt.Sprintf("Local Cache:  %s", cache),
	}
	if view.WorkerImage != "" {
		lines = append(lines, fmt.Sprintf("Worker Image: %s", view.WorkerImage))
	}
	if view.ServedImage != "" {
		lines = append(lines, fmt.Sprintf("Served Image: %s", view.ServedImage))
	}

	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
		}
	}

	if len(view.ActiveOperations) == 0 {
		if _, err := fmt.Fprintln(w, "\nActive operations: none"); err != nil {
			return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
		}
		return nil
	}

	if _, err := fmt.Fprintf(w, "\nActive operations (%d):\n", len(view.ActiveOperations)); err != nil {
		return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
	}
	for i, op := range view.ActiveOperations {
		stage := op.Stage
		if stage == "" {
			stage = "UNKNOWN"
		}
		header := fmt.Sprintf("  %d. %s  %s", i+1, op.Name, stage)
		if timing := formatOperationTiming(op, now); timing != "" {
			header += "  " + timing
		}
		if _, err := fmt.Fprintln(w, header); err != nil {
			return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
		}

		if op.ActionDigestHash != "" {
			digest := fmt.Sprintf("%s/%d", op.ActionDigestHash, op.ActionDigestSize)
			if op.DigestFunction != "" && op.DigestFunction != "UNKNOWN" {
				digest += fmt.Sprintf(" (%s)", op.DigestFunction)
			}
			if _, err := fmt.Fprintf(w, "     Digest:   %s\n", digest); err != nil {
				return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
			}
		}

		if op.Action != nil {
			if len(op.Action.Outputs) > 0 {
				if _, err := fmt.Fprintf(w, "     Outputs:  %s\n", formatActionOutputs(op.Action.Outputs)); err != nil {
					return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
				}
			}
			if op.Action.WorkingDirectory != "" {
				if _, err := fmt.Fprintf(w, "     Workdir:  %s\n", op.Action.WorkingDirectory); err != nil {
					return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
				}
			}
			if len(op.Action.Arguments) > 0 {
				if _, err := fmt.Fprintf(w, "     Command:  %s\n", formatActionCommand(op.Action.Arguments)); err != nil {
					return fnerrors.InternalError("failed to write Bazel worker description: %w", err)
				}
			}
		}
	}

	return nil
}

func formatOperationTiming(op bazelWorkerOperationView, now time.Time) string {
	var parts []string

	startedAt, hasStarted := parseRFC3339(op.WorkerStartedAt)
	queuedAt, hasQueued := parseRFC3339(op.QueuedAt)
	createdAt, hasCreated := parseRFC3339(op.CreatedAt)

	if hasStarted {
		parts = append(parts, "running "+formatShortDuration(now.Sub(startedAt)))
		if hasQueued {
			parts = append(parts, "queued "+formatShortDuration(startedAt.Sub(queuedAt)))
		}
	} else if hasQueued {
		parts = append(parts, "queued "+formatShortDuration(now.Sub(queuedAt)))
	} else if hasCreated {
		parts = append(parts, "elapsed "+formatShortDuration(now.Sub(createdAt)))
	}

	if op.ExecutionPriority != nil {
		parts = append(parts, fmt.Sprintf("priority %d", *op.ExecutionPriority))
	}
	if op.Action != nil && op.Action.TimeoutSeconds > 0 {
		parts = append(parts, "timeout "+formatShortDuration(time.Duration(op.Action.TimeoutSeconds*float64(time.Second))))
	}
	return strings.Join(parts, ", ")
}

func parseRFC3339(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func formatShortDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	if d < time.Minute {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

func formatActionOutputs(outputs []string) string {
	if len(outputs) <= bazelPlainMaxOutputs {
		return strings.Join(outputs, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(outputs[:bazelPlainMaxOutputs], ", "), len(outputs)-bazelPlainMaxOutputs)
}

func formatActionCommand(args []string) string {
	formatted := make([]string, len(args))
	for i, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\"'") {
			formatted[i] = strconv.Quote(arg)
		} else {
			formatted[i] = arg
		}
	}
	joined := strings.Join(formatted, " ")
	if len(joined) > bazelPlainMaxCommandLen {
		return joined[:bazelPlainMaxCommandLen-3] + "..."
	}
	return joined
}
