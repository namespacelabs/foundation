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
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/console/tui"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
)

const (
	bazelSchedulerDiagnosticPort  = 8081
	bazelSchedulerControlTimeout  = 10 * time.Second
	bazelSchedulerTokenDuration   = 15 * time.Minute
	bazelSchedulerListMaxEntries  = 200
	bazelSchedulerGetStatusPath   = "/namespace.private.bazel.SchedulerControlService/GetStatus"
	bazelSchedulerDrainWorkerPath = "/namespace.private.bazel.SchedulerControlService/DrainWorker"
)

var bazelLegacySchedulerRe = regexp.MustCompile(`^bazel-exec-(?:static-)?(?:(?:observe|apply)-)?scheduler-(.+)-([a-z0-9]{13})$`)

type protoInt64 int64

func (v *protoInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*v = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		if s == "" {
			*v = 0
			return nil
		}
		parsed, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*v = protoInt64(parsed)
		return nil
	}
	var parsed int64
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return err
	}
	*v = protoInt64(parsed)
	return nil
}

type protoUint64 uint64

func (v *protoUint64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*v = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		if s == "" {
			*v = 0
			return nil
		}
		parsed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return err
		}
		*v = protoUint64(parsed)
		return nil
	}
	var parsed uint64
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return err
	}
	*v = protoUint64(parsed)
	return nil
}

type schedulerGetStatusRequest struct {
	CompletedOperationsLimit uint32 `json:"completedOperationsLimit"`
	RecentInvocationsLimit   uint32 `json:"recentInvocationsLimit"`
}

type schedulerGetStatusResponse struct {
	GeneratedAt       string                     `json:"generatedAt"`
	Workers           []schedulerWorkerStatus    `json:"workers"`
	OngoingOperations []schedulerOperationStatus `json:"ongoingOperations"`
}

type schedulerOperationStatus struct {
	Name              string     `json:"name"`
	Stage             string     `json:"stage"`
	Done              bool       `json:"done"`
	ActionDigestHash  string     `json:"actionDigestHash"`
	ActionDigestSize  protoInt64 `json:"actionDigestSize"`
	DigestFunction    string     `json:"digestFunction"`
	Worker            string     `json:"worker"`
	CreatedAt         string     `json:"createdAt"`
	QueuedAt          string     `json:"queuedAt"`
	WorkerStartedAt   string     `json:"workerStartedAt"`
	ExecutionPriority *int32     `json:"executionPriority"`
}

type schedulerWorkerStatus struct {
	Name                   string      `json:"name"`
	InstanceIdentity       string      `json:"instanceIdentity"`
	InstanceID             string      `json:"instanceId"`
	LeaseState             string      `json:"leaseState"`
	OperationName          string      `json:"operationName"`
	Platform               string      `json:"platform"`
	WorkerImage            string      `json:"workerImage"`
	ServedImage            string      `json:"servedImage"`
	LocalCacheSizeBytes    protoInt64  `json:"localCacheSizeBytes"`
	LocalCacheMaxSizeBytes protoInt64  `json:"localCacheMaxSizeBytes"`
	CompletedOperations    protoUint64 `json:"completedOperations"`
	Eligible               bool        `json:"eligible"`
	Draining               bool        `json:"draining"`
	SlotCount              uint32      `json:"slotCount"`
	ActiveOperationNames   []string    `json:"activeOperationNames"`
	CPUCount               uint32      `json:"cpuCount"`
	ServedPool             string      `json:"servedPool"`
	SchedulingMode         string      `json:"schedulingMode"`
}

type schedulerDrainWorkerRequest struct {
	Worker string `json:"worker"`
}

type schedulerDrainWorkerResponse struct {
	Worker   string `json:"worker"`
	Eligible bool   `json:"eligible"`
}

type bazelSchedulerCluster struct {
	Name       string
	Site       string
	Schedulers []api.KubernetesClusterMetadata
}

type bazelSchedulerReport struct {
	Cluster           bazelSchedulerCluster
	Scheduler         api.KubernetesClusterMetadata
	BaseURL           string
	GeneratedAt       time.Time
	Workers           []schedulerWorkerStatus
	OngoingOperations []schedulerOperationStatus
	Err               error
}

type bazelWorkerRegistration struct {
	Scheduler         api.KubernetesClusterMetadata
	BaseURL           string
	Worker            schedulerWorkerStatus
	OngoingOperations []schedulerOperationStatus
}

type bazelClusterWorker struct {
	Key           string
	Cluster       string
	Site          string
	Worker        schedulerWorkerStatus
	Registrations []bazelWorkerRegistration
}

type bazelWorkerView struct {
	Cluster                string   `json:"cluster"`
	Site                   string   `json:"site,omitempty"`
	InstanceID             string   `json:"instance_id,omitempty"`
	Name                   string   `json:"name"`
	State                  string   `json:"state"`
	Eligible               bool     `json:"eligible"`
	Draining               bool     `json:"draining"`
	Platform               string   `json:"platform,omitempty"`
	Pool                   string   `json:"pool,omitempty"`
	ActiveSlots            int      `json:"active_slots"`
	SlotCount              uint32   `json:"slot_count"`
	CPUCount               uint32   `json:"cpu_count,omitempty"`
	SchedulingMode         string   `json:"scheduling_mode,omitempty"`
	LocalCacheSizeBytes    int64    `json:"local_cache_size_bytes,omitempty"`
	LocalCacheMaxSizeBytes int64    `json:"local_cache_max_size_bytes,omitempty"`
	CompletedOperations    uint64   `json:"completed_operations,omitempty"`
	WorkerImage            string   `json:"worker_image,omitempty"`
	ServedImage            string   `json:"served_image,omitempty"`
	ActiveOperationNames   []string `json:"active_operation_names,omitempty"`
	SchedulerInstanceIDs   []string `json:"scheduler_instance_ids,omitempty"`
}

type bazelWorkerDrainTarget struct {
	Cluster     string
	Site        string
	InstanceID  string
	WorkerName  string
	SchedulerID string
	BaseURL     string
}

type bazelWorkerDrainResult struct {
	Cluster             string `json:"cluster"`
	Site                string `json:"site,omitempty"`
	InstanceID          string `json:"instance_id,omitempty"`
	Name                string `json:"name"`
	SchedulerInstanceID string `json:"scheduler_instance_id"`
	Eligible            bool   `json:"eligible"`
}

func newBazelWorkerListCmd() *cobra.Command {
	var output, clusterName, site string

	return fncobra.Cmd(&cobra.Command{
		Use:   "list",
		Short: "List connected Bazel remote execution workers.",
		Args:  cobra.NoArgs,
	}).WithFlags(func(flags *pflag.FlagSet) {
		flags.StringVarP(&output, "output", "o", "plain", "One of plain or json.")
		flags.StringVar(&clusterName, "cluster_name", "", "Filter to workers in the specified Bazel cluster.")
		flags.StringVar(&site, "site", "", "Filter to workers in the specified site.")
	}).Do(func(ctx context.Context) error {
		if output != "plain" && output != "json" {
			return fnerrors.BadInputError("unsupported output format %q, supported values: plain, json", output)
		}

		token, err := fnapi.IssueToken(ctx, bazelSchedulerTokenDuration)
		if err != nil {
			return err
		}

		workers, _, err := fetchBazelWorkers(ctx, token, clusterName, site)
		if err != nil {
			return err
		}

		return writeBazelWorkerList(ctx, workers, output)
	})
}

func newBazelWorkerDrainCmd() *cobra.Command {
	var output, clusterName, site string
	var all bool

	return fncobra.Cmd(&cobra.Command{
		Use:   "drain [worker-id...]",
		Short: "Drain one or more Bazel remote execution workers.",
		Long:  "Stop scheduling new work on the specified Bazel remote execution workers while allowing active work to finish.",
	}).WithFlags(func(flags *pflag.FlagSet) {
		flags.StringVarP(&output, "output", "o", "plain", "One of plain or json.")
		flags.StringVar(&clusterName, "cluster_name", "", "Bazel cluster name.")
		_ = cobra.MarkFlagRequired(flags, "cluster_name")
		flags.StringVar(&site, "site", "", "Restrict to workers in the specified site.")
		flags.BoolVar(&all, "all", false, "Drain all eligible connected workers matching the filters.")
	}).DoWithArgs(func(ctx context.Context, args []string) error {
		if output != "plain" && output != "json" {
			return fnerrors.BadInputError("unsupported output format %q, supported values: plain, json", output)
		}
		clusterName = strings.TrimSpace(clusterName)
		if clusterName == "" {
			return fnerrors.BadInputError("--cluster_name is required")
		}
		if all && len(args) > 0 {
			return fnerrors.BadInputError("cannot combine worker IDs with --all")
		}
		if !all && len(args) == 0 {
			return fnerrors.BadInputError("specify at least one worker ID or pass --all")
		}

		workerIDs := make([]string, 0, len(args))
		for _, arg := range args {
			trimmed := strings.TrimSpace(arg)
			if trimmed == "" {
				return fnerrors.BadInputError("worker ID must not be empty")
			}
			workerIDs = append(workerIDs, trimmed)
		}

		token, err := fnapi.IssueToken(ctx, bazelSchedulerTokenDuration)
		if err != nil {
			return err
		}

		workers, unreachableCount, err := fetchBazelWorkers(ctx, token, clusterName, site)
		if err != nil {
			return err
		}

		targets, err := selectDrainTargets(workers, workerIDs, all, unreachableCount)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			if output == "json" {
				return writeBazelWorkerDrainResultsJSON(console.Stdout(ctx), nil)
			}
			if _, err := fmt.Fprintln(console.Stdout(ctx), "No eligible Bazel workers to drain."); err != nil {
				return fnerrors.InternalError("failed to write Bazel worker drain output: %w", err)
			}
			return nil
		}

		results, drainErr := drainBazelWorkerTargets(ctx, http.DefaultClient, token, targets)
		if len(results) > 0 || drainErr == nil {
			if err := writeBazelWorkerDrainResults(ctx, results, output); err != nil {
				return err
			}
		}
		return drainErr
	})
}

func fetchBazelWorkers(ctx context.Context, token, clusterName, site string) ([]bazelClusterWorker, int, error) {
	list, err := api.ListClusters(ctx, api.Methods, api.ListOpts{
		All:        true,
		MaxEntries: bazelSchedulerListMaxEntries,
		Labels: map[string]string{
			"bazel.purpose": "scheduler",
		},
	})
	if err != nil {
		return nil, 0, fnerrors.Newf("failed to list Bazel schedulers: %w", err)
	}

	clusters := filterBazelSchedulerClusters(groupBazelSchedulers(list.Clusters), clusterName, site)
	if len(clusters) == 0 {
		return nil, 0, nil
	}

	totalSchedulers := 0
	for _, cluster := range clusters {
		totalSchedulers += len(cluster.Schedulers)
	}

	reports := make([]bazelSchedulerReport, totalSchedulers)
	var wg sync.WaitGroup
	idx := 0
	for _, cluster := range clusters {
		for _, scheduler := range cluster.Schedulers {
			slot := idx
			idx++
			cluster := cluster
			scheduler := scheduler
			wg.Add(1)
			go func() {
				defer wg.Done()
				reports[slot] = queryBazelScheduler(ctx, http.DefaultClient, token, cluster, scheduler, listSchedulerIngresses)
			}()
		}
	}
	wg.Wait()

	var errs []error
	responding := 0
	reportsByCluster := map[string][]bazelSchedulerReport{}
	for _, report := range reports {
		if report.Err != nil {
			errs = append(errs, fmt.Errorf("scheduler %s (%s): %w", report.Scheduler.ClusterId, report.Cluster.Name, report.Err))
			continue
		}
		responding++
		key := clusterKey(report.Cluster.Name, report.Cluster.Site)
		reportsByCluster[key] = append(reportsByCluster[key], report)
	}

	if responding == 0 {
		return nil, len(errs), fnerrors.Newf("failed to query Bazel schedulers: %w", errors.Join(errs...))
	}

	for _, queryErr := range errs {
		fmt.Fprintf(console.Warnings(ctx), "%v\n", queryErr)
	}

	var workers []bazelClusterWorker
	for _, cluster := range clusters {
		clusterReports := reportsByCluster[clusterKey(cluster.Name, cluster.Site)]
		workers = append(workers, deduplicateClusterWorkers(cluster, clusterReports)...)
	}

	return workers, len(errs), nil
}

func listSchedulerIngresses(ctx context.Context, scheduler api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error) {
	return api.ListIngresses(ctx, api.Methods, &api.KubernetesCluster{ClusterId: scheduler.ClusterId})
}

func queryBazelScheduler(
	ctx context.Context,
	httpClient *http.Client,
	token string,
	cluster bazelSchedulerCluster,
	scheduler api.KubernetesClusterMetadata,
	fetchIngresses func(context.Context, api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error),
) bazelSchedulerReport {
	report := bazelSchedulerReport{
		Cluster:   cluster,
		Scheduler: scheduler,
	}

	host, err := resolveSchedulerDiagnosticHost(ctx, scheduler, fetchIngresses)
	if err != nil {
		report.Err = err
		return report
	}
	report.BaseURL = "https://" + host

	statusResp, err := callSchedulerControl[schedulerGetStatusRequest, schedulerGetStatusResponse](
		ctx,
		httpClient,
		report.BaseURL,
		token,
		bazelSchedulerGetStatusPath,
		schedulerGetStatusRequest{
			CompletedOperationsLimit: 1,
			RecentInvocationsLimit:   1,
		},
	)
	if err != nil {
		report.Err = err
		return report
	}

	if statusResp.GeneratedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, statusResp.GeneratedAt); err == nil {
			report.GeneratedAt = parsed
		}
	}
	report.Workers = statusResp.Workers
	report.OngoingOperations = statusResp.OngoingOperations
	return report
}

func resolveSchedulerDiagnosticHost(
	ctx context.Context,
	scheduler api.KubernetesClusterMetadata,
	fetchIngresses func(context.Context, api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error),
) (string, error) {
	if host := schedulerDiagnosticHost(scheduler); host != "" {
		return host, nil
	}
	if fetchIngresses == nil {
		return "", errors.New("diagnostics are not enabled")
	}

	ingresses, err := fetchIngresses(ctx, scheduler)
	if err != nil {
		return "", fmt.Errorf("failed to list ingresses: %w", err)
	}
	if ingresses != nil {
		for _, port := range ingresses.ExportedInstancePort {
			if port.Port == bazelSchedulerDiagnosticPort && port.IngressFqdn != "" {
				return port.IngressFqdn, nil
			}
		}
	}
	return "", errors.New("diagnostics are not enabled")
}

func schedulerDiagnosticHost(instance api.KubernetesClusterMetadata) string {
	for _, container := range instance.InitialContainers {
		for _, port := range container.ExportedPort {
			if port.ContainerPort == bazelSchedulerDiagnosticPort && port.IngressFqdn != "" {
				return port.IngressFqdn
			}
		}
	}
	return ""
}

func callSchedulerControl[Req, Resp any](
	ctx context.Context,
	httpClient *http.Client,
	baseURL, token, procedure string,
	req Req,
) (Resp, error) {
	var zero Resp

	reqCtx, cancel := context.WithTimeout(ctx, bazelSchedulerControlTimeout)
	defer cancel()

	body, err := json.Marshal(req)
	if err != nil {
		return zero, fnerrors.InternalError("failed to marshal scheduler request: %w", err)
	}

	endpointURL := strings.TrimRight(baseURL, "/") + procedure
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return zero, fnerrors.InternalError("failed to build scheduler request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Connect-Protocol-Version", "1")
	if token != "" {
		httpReq.Header.Set("x-nsc-ingress-auth", "Bearer "+token)
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return zero, fnerrors.InvocationError("bazel", "failed to reach scheduler %s: %w", baseURL, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return zero, fnerrors.InvocationError("bazel", "failed to read scheduler response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return zero, parseSchedulerControlError(endpointURL, resp.StatusCode, resp.Status, respBody)
	}

	var out Resp
	if err := json.Unmarshal(respBody, &out); err != nil {
		return zero, fnerrors.InternalError("failed to decode scheduler response: %w", err)
	}
	return out, nil
}

func parseSchedulerControlError(endpointURL string, statusCode int, statusText string, body []byte) error {
	var connectErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &connectErr) == nil && connectErr.Message != "" {
		msg = connectErr.Message
	}

	switch statusCode {
	case http.StatusUnauthorized:
		if msg != "" {
			return fnerrors.ReauthError("%s requires authentication: %s", endpointURL, msg)
		}
		return fnerrors.ReauthError("%s requires authentication", endpointURL)
	case http.StatusForbidden:
		if msg != "" {
			return fnerrors.PermissionDeniedError("%s denied access: %s", endpointURL, msg)
		}
		return fnerrors.PermissionDeniedError("%s denied access", endpointURL)
	default:
		if msg != "" {
			return fnerrors.Newf("%s", msg)
		}
		return fnerrors.InvocationError("bazel", "scheduler returned %s", statusText)
	}
}

func groupBazelSchedulers(instances []api.KubernetesClusterMetadata) []bazelSchedulerCluster {
	clusters := map[string]*bazelSchedulerCluster{}
	seen := map[string]bool{}

	for _, instance := range instances {
		if !isRunningBazelScheduler(instance) {
			continue
		}
		if clusterLabel(instance, "bazel.purpose") != "scheduler" {
			continue
		}
		if seen[instance.ClusterId] {
			continue
		}
		seen[instance.ClusterId] = true

		name := clusterLabel(instance, "bazel.cluster")
		if name == "" {
			if match := bazelLegacySchedulerRe.FindStringSubmatch(instance.UniqueTag); len(match) > 1 {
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

		key := clusterKey(name, site)
		cluster := clusters[key]
		if cluster == nil {
			cluster = &bazelSchedulerCluster{
				Name: name,
				Site: site,
			}
			clusters[key] = cluster
		}
		cluster.Schedulers = append(cluster.Schedulers, instance)
	}

	result := make([]bazelSchedulerCluster, 0, len(clusters))
	for _, cluster := range clusters {
		slices.SortFunc(cluster.Schedulers, func(a, b api.KubernetesClusterMetadata) int {
			return strings.Compare(a.ClusterId, b.ClusterId)
		})
		result = append(result, *cluster)
	}
	slices.SortFunc(result, func(a, b bazelSchedulerCluster) int {
		if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Site, b.Site)
	})
	return result
}

func filterBazelSchedulerClusters(clusters []bazelSchedulerCluster, clusterName, site string) []bazelSchedulerCluster {
	if clusterName == "" && site == "" {
		return clusters
	}
	filtered := make([]bazelSchedulerCluster, 0, len(clusters))
	for _, cluster := range clusters {
		if clusterName != "" && cluster.Name != clusterName {
			continue
		}
		if site != "" && cluster.Site != site {
			continue
		}
		filtered = append(filtered, cluster)
	}
	return filtered
}

func isRunningBazelScheduler(instance api.KubernetesClusterMetadata) bool {
	if instance.Status != "" {
		return instance.Status == "RUNNING"
	}
	return instance.DestroyedAt == ""
}

func clusterLabel(instance api.KubernetesClusterMetadata, name string) string {
	if value, ok := instance.UserLabel[name]; ok {
		return value
	}
	for _, entry := range instance.Label {
		if entry != nil && entry.Name == name {
			return entry.Value
		}
	}
	return ""
}

func clusterKey(name, site string) string {
	return name + "\x00" + site
}

func deduplicateClusterWorkers(cluster bazelSchedulerCluster, reports []bazelSchedulerReport) []bazelClusterWorker {
	ordered := slices.Clone(reports)
	// During a reconnect, prefer the newest report of the same worker VM.
	slices.SortFunc(ordered, func(a, b bazelSchedulerReport) int {
		if !a.GeneratedAt.Equal(b.GeneratedAt) {
			if a.GeneratedAt.After(b.GeneratedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Scheduler.ClusterId, b.Scheduler.ClusterId)
	})

	byKey := map[string]*bazelClusterWorker{}
	for _, report := range ordered {
		for _, worker := range report.Workers {
			key := worker.InstanceID
			if key == "" {
				key = report.Scheduler.ClusterId + ":" + worker.Name
			}
			reg := bazelWorkerRegistration{
				Scheduler:         report.Scheduler,
				BaseURL:           report.BaseURL,
				Worker:            worker,
				OngoingOperations: report.OngoingOperations,
			}
			if existing, ok := byKey[key]; ok {
				existing.Registrations = append(existing.Registrations, reg)
				continue
			}
			byKey[key] = &bazelClusterWorker{
				Key:           key,
				Cluster:       cluster.Name,
				Site:          cluster.Site,
				Worker:        worker,
				Registrations: []bazelWorkerRegistration{reg},
			}
		}
	}

	workers := make([]bazelClusterWorker, 0, len(byKey))
	for _, worker := range byKey {
		workers = append(workers, *worker)
	}
	slices.SortFunc(workers, func(a, b bazelClusterWorker) int {
		return strings.Compare(a.Key, b.Key)
	})
	return workers
}

func selectDrainTargets(workers []bazelClusterWorker, workerIDs []string, all bool, unreachableCount int) ([]bazelWorkerDrainTarget, error) {
	var selected []bazelClusterWorker
	if all {
		for _, w := range workers {
			if hasEligibleWorkerRegistration(w) {
				selected = append(selected, w)
			}
		}
	} else {
		seenKeys := map[string]bool{}
		for _, id := range workerIDs {
			matches := matchWorkersByID(workers, id)
			if len(matches) == 0 {
				if unreachableCount > 0 {
					return nil, fnerrors.Newf("worker %q is not connected on any responding scheduler (%d scheduler(s) unreachable)", id, unreachableCount)
				}
				return nil, fnerrors.Newf("worker %q is not connected", id)
			}
			if len(matches) > 1 {
				return nil, fnerrors.BadInputError("worker name %q matches multiple workers; specify the worker instance ID or --site", id)
			}
			match := matches[0]
			if seenKeys[match.Key] {
				continue
			}
			seenKeys[match.Key] = true
			selected = append(selected, match)
		}
	}

	// Worker names are scheduler-local; drain every reported registration of each selected VM.
	var targets []bazelWorkerDrainTarget
	seenTarget := map[string]bool{}
	for _, w := range selected {
		for _, reg := range w.Registrations {
			if reg.Worker.Name == "" {
				continue
			}
			dedupKey := reg.Scheduler.ClusterId + "\x00" + reg.Worker.Name
			if seenTarget[dedupKey] {
				continue
			}
			seenTarget[dedupKey] = true
			targets = append(targets, bazelWorkerDrainTarget{
				Cluster:     w.Cluster,
				Site:        w.Site,
				InstanceID:  reg.Worker.InstanceID,
				WorkerName:  reg.Worker.Name,
				SchedulerID: reg.Scheduler.ClusterId,
				BaseURL:     reg.BaseURL,
			})
		}
	}
	if !all && len(targets) == 0 {
		return nil, fnerrors.Newf("matched worker has no drainable scheduler registration")
	}
	return targets, nil
}

func hasEligibleWorkerRegistration(w bazelClusterWorker) bool {
	for _, reg := range w.Registrations {
		if reg.Worker.Eligible && !reg.Worker.Draining && reg.Worker.Name != "" {
			return true
		}
	}
	return false
}

func matchWorkersByID(workers []bazelClusterWorker, id string) []bazelClusterWorker {
	var instanceMatches []bazelClusterWorker
	for _, w := range workers {
		if w.Worker.InstanceID != "" && w.Worker.InstanceID == id {
			instanceMatches = append(instanceMatches, w)
		}
	}
	if len(instanceMatches) > 0 {
		return instanceMatches
	}

	var nameMatches []bazelClusterWorker
	for _, w := range workers {
		for _, reg := range w.Registrations {
			if reg.Worker.Name == id {
				nameMatches = append(nameMatches, w)
				break
			}
		}
	}
	return nameMatches
}

func drainBazelWorkerTargets(
	ctx context.Context,
	httpClient *http.Client,
	token string,
	targets []bazelWorkerDrainTarget,
) ([]bazelWorkerDrainResult, error) {
	type outcome struct {
		result bazelWorkerDrainResult
		err    error
	}

	outcomes := make([]outcome, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		i := i
		target := target
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := callSchedulerControl[schedulerDrainWorkerRequest, schedulerDrainWorkerResponse](
				ctx,
				httpClient,
				target.BaseURL,
				token,
				bazelSchedulerDrainWorkerPath,
				schedulerDrainWorkerRequest{Worker: target.WorkerName},
			)
			if err != nil {
				workerID := target.InstanceID
				if workerID == "" {
					workerID = target.WorkerName
				}
				outcomes[i].err = fmt.Errorf("failed to drain worker %s on scheduler %s: %w", workerID, target.SchedulerID, err)
				return
			}
			name := resp.Worker
			if name == "" {
				name = target.WorkerName
			}
			outcomes[i].result = bazelWorkerDrainResult{
				Cluster:             target.Cluster,
				Site:                target.Site,
				InstanceID:          target.InstanceID,
				Name:                name,
				SchedulerInstanceID: target.SchedulerID,
				Eligible:            resp.Eligible,
			}
		}()
	}
	wg.Wait()

	results := make([]bazelWorkerDrainResult, 0, len(targets))
	var errs []error
	for _, item := range outcomes {
		if item.err != nil {
			errs = append(errs, item.err)
			continue
		}
		results = append(results, item.result)
	}
	if len(errs) > 0 {
		return results, errors.Join(errs...)
	}
	return results, nil
}

func bazelWorkerState(worker schedulerWorkerStatus) string {
	if worker.Draining {
		return "draining"
	}
	if !worker.Eligible {
		return "unavailable"
	}
	if len(worker.ActiveOperationNames) > 0 || worker.OperationName != "" {
		return "busy"
	}
	return "idle"
}

func bazelWorkerActiveSlots(worker schedulerWorkerStatus) int {
	if len(worker.ActiveOperationNames) > 0 {
		return len(worker.ActiveOperationNames)
	}
	if worker.OperationName != "" {
		return 1
	}
	return 0
}

func bazelWorkerTotalSlots(worker schedulerWorkerStatus) uint32 {
	if worker.SlotCount > 0 {
		return worker.SlotCount
	}
	return 1
}

func writeBazelWorkerList(ctx context.Context, workers []bazelClusterWorker, output string) error {
	if output == "json" {
		return writeBazelWorkerListJSON(console.Stdout(ctx), workers)
	}

	if len(workers) == 0 {
		if _, err := fmt.Fprintln(console.Stdout(ctx), "No Bazel workers found."); err != nil {
			return fnerrors.InternalError("failed to write Bazel workers: %w", err)
		}
		return nil
	}

	cols := []tui.Column{
		{Key: "worker", Title: "Worker", MinWidth: 10, MaxWidth: 36},
		{Key: "cluster", Title: "Cluster", MinWidth: 7, MaxWidth: 30},
		{Key: "site", Title: "Site", MinWidth: 4, MaxWidth: 20},
		{Key: "state", Title: "State", MinWidth: 5, MaxWidth: 12},
		{Key: "platform", Title: "Platform", MinWidth: 8, MaxWidth: 20},
		{Key: "pool", Title: "Pool", MinWidth: 4, MaxWidth: 24},
		{Key: "slots", Title: "Slots", MinWidth: 5, MaxWidth: 12},
		{Key: "cpus", Title: "CPUs", MinWidth: 4, MaxWidth: 8},
		{Key: "cache", Title: "Local Cache", MinWidth: 11, MaxWidth: 24},
	}

	return tui.StaticTable(ctx, cols, bazelWorkerRows(workers))
}

func writeBazelWorkerListJSON(w io.Writer, workers []bazelClusterWorker) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(bazelWorkerViews(workers)); err != nil {
		return fnerrors.InternalError("failed to encode Bazel workers: %w", err)
	}
	return nil
}

func bazelWorkerViews(workers []bazelClusterWorker) []bazelWorkerView {
	views := make([]bazelWorkerView, 0, len(workers))
	for _, entry := range workers {
		w := entry.Worker
		schedulerIDs := make([]string, 0, len(entry.Registrations))
		for _, reg := range entry.Registrations {
			if !slices.Contains(schedulerIDs, reg.Scheduler.ClusterId) {
				schedulerIDs = append(schedulerIDs, reg.Scheduler.ClusterId)
			}
		}

		activeOps := w.ActiveOperationNames
		if len(activeOps) == 0 && w.OperationName != "" {
			activeOps = []string{w.OperationName}
		}

		views = append(views, bazelWorkerView{
			Cluster:                entry.Cluster,
			Site:                   entry.Site,
			InstanceID:             w.InstanceID,
			Name:                   w.Name,
			State:                  bazelWorkerState(w),
			Eligible:               w.Eligible,
			Draining:               w.Draining,
			Platform:               w.Platform,
			Pool:                   w.ServedPool,
			ActiveSlots:            bazelWorkerActiveSlots(w),
			SlotCount:              bazelWorkerTotalSlots(w),
			CPUCount:               w.CPUCount,
			SchedulingMode:         w.SchedulingMode,
			LocalCacheSizeBytes:    int64(w.LocalCacheSizeBytes),
			LocalCacheMaxSizeBytes: int64(w.LocalCacheMaxSizeBytes),
			CompletedOperations:    uint64(w.CompletedOperations),
			WorkerImage:            w.WorkerImage,
			ServedImage:            w.ServedImage,
			ActiveOperationNames:   activeOps,
			SchedulerInstanceIDs:   schedulerIDs,
		})
	}
	return views
}

func bazelWorkerRows(workers []bazelClusterWorker) []tui.Row {
	rows := make([]tui.Row, 0, len(workers))
	for _, entry := range workers {
		w := entry.Worker
		workerID := w.InstanceID
		if workerID == "" {
			workerID = w.Name
		}
		site := entry.Site
		if site == "" {
			site = "-"
		}
		platform := w.Platform
		if platform == "" {
			platform = "-"
		}
		pool := w.ServedPool
		if pool == "" {
			pool = "default"
		}
		cpus := "-"
		if w.CPUCount > 0 {
			cpus = strconv.FormatUint(uint64(w.CPUCount), 10)
		}
		cache := "-"
		if w.LocalCacheMaxSizeBytes > 0 {
			sizeBytes := max(int64(w.LocalCacheSizeBytes), 0)
			cache = fmt.Sprintf("%s / %s", humanize.IBytes(uint64(sizeBytes)), humanize.IBytes(uint64(w.LocalCacheMaxSizeBytes)))
		}

		rows = append(rows, tui.Row{
			"worker":   workerID,
			"cluster":  entry.Cluster,
			"site":     site,
			"state":    bazelWorkerState(w),
			"platform": platform,
			"pool":     pool,
			"slots":    fmt.Sprintf("%d/%d", bazelWorkerActiveSlots(w), bazelWorkerTotalSlots(w)),
			"cpus":     cpus,
			"cache":    cache,
		})
	}
	return rows
}

func writeBazelWorkerDrainResults(ctx context.Context, results []bazelWorkerDrainResult, output string) error {
	if output == "json" {
		return writeBazelWorkerDrainResultsJSON(console.Stdout(ctx), results)
	}

	stdout := console.Stdout(ctx)
	printed := map[string]bool{}
	for _, res := range results {
		workerID := res.InstanceID
		if workerID == "" {
			workerID = res.Name
		}
		key := res.Cluster + "\x00" + res.Site + "\x00" + workerID
		if printed[key] {
			continue
		}
		printed[key] = true

		location := fmt.Sprintf("cluster: %s", res.Cluster)
		if res.Site != "" {
			location += fmt.Sprintf(", site: %s", res.Site)
		}
		if _, err := fmt.Fprintf(stdout, "Draining worker %s (%s). Active work will finish; no new work will be assigned.\n", workerID, location); err != nil {
			return fnerrors.InternalError("failed to write Bazel worker drain output: %w", err)
		}
	}
	return nil
}

func writeBazelWorkerDrainResultsJSON(w io.Writer, results []bazelWorkerDrainResult) error {
	if results == nil {
		results = []bazelWorkerDrainResult{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(results); err != nil {
		return fnerrors.InternalError("failed to encode Bazel worker drain results: %w", err)
	}
	return nil
}
