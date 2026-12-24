// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package api

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/cenkalti/backoff"
	"go.uber.org/atomic"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"namespacelabs.dev/foundation/internal/compute"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api/public"
	"namespacelabs.dev/foundation/internal/providers/nscloud/endpoint"
	"namespacelabs.dev/foundation/std/tasks"
	"namespacelabs.dev/go-ids"
	computeapi "namespacelabs.dev/integrations/api/compute"
	builderv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/builder/v1beta"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
	stdlib "namespacelabs.dev/integrations/proto/namespace/stdlib"
)

type API struct {
	SignSSHCertificate          fnapi.Call[SignSSHCertificateRequest]
	CreateInstance              fnapi.Call[CreateInstanceRequest]
	GetKubernetesCluster        fnapi.Call[GetKubernetesClusterRequest]
	EnsureKubernetesCluster     fnapi.Call[EnsureKubernetesClusterRequest]
	ListKubernetesClusters      fnapi.Call[ListKubernetesClustersRequest]
	DestroyKubernetesCluster    fnapi.Call[DestroyKubernetesClusterRequest]
	ReleaseKubernetesCluster    fnapi.Call[ReleaseKubernetesClusterRequest]
	GetKubernetesClusterSummary fnapi.Call[GetKubernetesClusterSummaryRequest]
	GetKubernetesConfig         fnapi.Call[GetKubernetesConfigRequest]
	GetImageRegistry            fnapi.Call[emptypb.Empty]
	FetchClusterLogs            fnapi.Call[FetchLogsRequest]
	GetProfile                  fnapi.Call[emptypb.Empty]
	RegisterIngress             fnapi.Call[RegisterIngressRequest]
	ListIngresses               fnapi.Call[ListIngressesRequest]
	DeleteIngress               fnapi.Call[DeleteIngressRequest]
	ListVolumes                 fnapi.Call[emptypb.Empty]
	DestroyVolume               fnapi.Call[DestroyVolumeRequest]
	DestroyVolumeByTag          fnapi.Call[DestroyVolumeByTagRequest]
}

var (
	Methods = MakeAPI()
)

func MakeAPI() API {
	return API{
		SignSSHCertificate: fnapi.Call[SignSSHCertificateRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.cloud.compute.v1beta.ComputeService/SignSSHCertificate",
		},

		CreateInstance: fnapi.Call[CreateInstanceRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.compute.InstanceService/CreateInstance",
		},

		GetImageRegistry: fnapi.Call[emptypb.Empty]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.VMService/GetImageRegistry",
			Retryable:        true,
		},

		FetchClusterLogs: fnapi.Call[FetchLogsRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.frontend.LoggingService2/FetchLogs",
		},

		GetProfile: fnapi.Call[emptypb.Empty]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.VMService/GetProfile",
			Retryable:        true,
		},

		// Global APIs.
		RegisterIngress: fnapi.Call[RegisterIngressRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/RegisterIngress",
		},

		ListIngresses: fnapi.Call[ListIngressesRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/ListIngresses",
			Retryable:        true,
		},

		DeleteIngress: fnapi.Call[DeleteIngressRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/DeleteIngress",
		},

		GetKubernetesCluster: fnapi.Call[GetKubernetesClusterRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/GetKubernetesCluster",
			Retryable:        true,
		},

		EnsureKubernetesCluster: fnapi.Call[EnsureKubernetesClusterRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/EnsureKubernetesCluster",
		},

		ListKubernetesClusters: fnapi.Call[ListKubernetesClustersRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/ListKubernetesClusters",
			Retryable:        true,
		},

		DestroyKubernetesCluster: fnapi.Call[DestroyKubernetesClusterRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/DestroyKubernetesCluster",
		},

		ReleaseKubernetesCluster: fnapi.Call[ReleaseKubernetesClusterRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/ReleaseKubernetesCluster",
		},

		GetKubernetesClusterSummary: fnapi.Call[GetKubernetesClusterSummaryRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/GetKubernetesClusterSummary",
			Retryable:        true,
		},

		GetKubernetesConfig: fnapi.Call[GetKubernetesConfigRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/GetKubernetesConfig",
			Retryable:        true,
		},

		ListVolumes: fnapi.Call[emptypb.Empty]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/ListVolumes",
			Retryable:        true,
		},

		DestroyVolume: fnapi.Call[DestroyVolumeRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/DestroyVolume",
		},

		DestroyVolumeByTag: fnapi.Call[DestroyVolumeByTagRequest]{
			IssueBearerToken: fnapi.IssueBearerToken,
			Method:           "namespace.private.vm.GlobalVMService/DestroyVolumeByTag",
		},
	}
}

type CreateClusterResult struct {
	ClusterId    string
	Cluster      *KubernetesCluster
	BuildCluster *BuildCluster
	Deadline     *time.Time
}

type CreateInstanceOpts struct {
	MachineType string

	// Whether to keep the cluster alive, regardless of it being ephemeral.
	// This is typically needed if you want to execute multiple ns commands on an ephemeral cluster.
	KeepAtExit bool

	Purpose                       string
	Features                      []string
	UniqueTag                     string
	Labels                        map[string]string
	Duration                      time.Duration
	Experimental                  map[string]any
	ExperimentalInstanceFeatures  any
	Volumes                       []VolumeSpec
	SecretIDs                     []string
	AdditionalWorkloadPermissions []*Permission
	IngressBaseDomain             string

	WaitClusterOpts
}

type WaitClusterOpts struct {
	ApiEndpoint string // If not set, resolved from the environment.

	CreateLabel string // Used as human-facing label, e.g. "Creating Environment: ..."

	WaitKind string // One of kubernetes, buildcluster, or something else.

	WaitForService string
}

func (w WaitClusterOpts) label() string {
	if w.CreateLabel == "" {
		return "Creating Environment"
	}

	return w.CreateLabel
}

func CreateCluster(ctx context.Context, api API, opts CreateInstanceOpts) (*CreateInstanceResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.cluster-create").HumanReadable(opts.label()), func(ctx context.Context) (*CreateInstanceResponse, error) {
		tryOnce := func(ctx context.Context) (*CreateInstanceResponse, error) {
			req := CreateInstanceRequest{
				DocumentedPurpose:             opts.Purpose,
				MachineType:                   opts.MachineType,
				Feature:                       opts.Features,
				UniqueTag:                     opts.UniqueTag,
				Experimental:                  opts.Experimental,
				Features:                      opts.ExperimentalInstanceFeatures,
				AdditionalWorkloadPermissions: opts.AdditionalWorkloadPermissions,
				AppDomainOverride:             opts.IngressBaseDomain,
			}

			if len(opts.Volumes) > 0 {
				if req.Experimental == nil {
					req.Experimental = map[string]any{}
				}

				if _, ok := req.Experimental["volumes"]; ok {
					return nil, fnerrors.Newf("not supported")
				}

				req.Experimental["volumes"] = opts.Volumes
			}

			if opts.Duration > 0 {
				dl := time.Now().Add(opts.Duration)
				req.Deadline = &dl
			}

			labelKeys := maps.Keys(opts.Labels)
			slices.Sort(labelKeys)
			for _, key := range labelKeys {
				req.Label = append(req.Label, &LabelEntry{
					Name:  key,
					Value: opts.Labels[key],
				})
			}

			for _, sid := range opts.SecretIDs {
				req.AvailableSecrets = append(req.AvailableSecrets, &SecretRef{SecretID: sid})
			}

			var resp CreateInstanceResponse
			if err := api.CreateInstance.Do(ctx, req, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&resp)); err != nil {
				return nil, fnerrors.Newf("failed to create cluster: %w", err)
			}

			tasks.Attachments(ctx).AddResult("cluster_id", resp.InstanceId)

			fmt.Fprintf(console.Debug(ctx), "[nsc] created instance: %s\n", resp.InstanceId)

			if !opts.KeepAtExit {
				fmt.Fprintf(console.Debug(ctx), "[nsc] instance will be removed on exit: %s\n", resp.InstanceId)

				compute.On(ctx).Cleanup(tasks.Action("nscloud.cluster-cleanup"), func(ctx context.Context) error {
					fmt.Fprintf(console.Debug(ctx), "[nsc] Removing instance for nscloud.cluster-cleanup %s\n", resp.InstanceId)
					if err := DestroyCluster(ctx, api, MaybeEndpoint(resp.ApiEndpoint), resp.InstanceId); err != nil {
						// The cluster being gone is an acceptable state (it could have
						// been deleted by DeleteRecursively for example).
						if status.Code(err) == codes.NotFound {
							return nil
						}
					}

					return nil
				})
			}

			return &resp, nil
		}

		b := &backoff.ExponentialBackOff{
			InitialInterval:     5 * time.Second,
			RandomizationFactor: 0.5,
			Multiplier:          1.5,
			MaxInterval:         30 * time.Second,
			Clock:               backoff.SystemClock,
		}

		var r *CreateInstanceResponse
		if err := backoff.Retry(func() error {
			resp, err := tryOnce(ctx)
			if err != nil {
				if status.Code(err) == codes.ResourceExhausted {
					fmt.Fprintf(console.Debug(ctx), "[nsc] resource exhausted, will retry: %v\n", err)
					return err
				}

				return backoff.Permanent(err)
			}

			r = resp
			return nil
		}, backoff.WithContext(b, ctx)); err != nil {
			return nil, err
		}

		return r, nil
	})
}

func CreateAndWaitCluster(ctx context.Context, api API, waitFor time.Duration, opts CreateInstanceOpts) (*CreateClusterResult, error) {
	cluster, err := CreateCluster(ctx, api, opts)
	if err != nil {
		return nil, err
	}

	if waitFor == 0 {
		return &CreateClusterResult{ClusterId: cluster.InstanceId}, nil
	}

	opts.WaitClusterOpts.ApiEndpoint = cluster.ApiEndpoint

	return WaitClusterReady(ctx, api, cluster.InstanceId, waitFor, opts.WaitClusterOpts)
}

type BuilderConfiguration struct {
	SkipPrespawn bool
	Name         string
	Experimental string
	Shape        *computev1beta.InstanceShape
}

func GetBuilderConfiguration(ctx context.Context, platform BuildPlatform, conf BuilderConfiguration) (*builderv1beta.GetBuilderConfigurationResponse, error) {
	token, err := fnapi.IssueBearerToken(ctx)
	if err != nil {
		return nil, err
	}

	return tasks.Return(ctx, tasks.Action("nsc.get-builder-configuration").HumanReadablef("Fetching Builder config for platform: %s", platform),
		func(ctx context.Context) (*builderv1beta.GetBuilderConfigurationResponse, error) {
			tid := ids.NewRandomBase32ID(4)

			cli, conn, err := public.NewBuilderServiceClient(ctx, tid, token)
			if err != nil {
				return nil, err
			}

			defer conn.Close()

			t := time.Now()
			fmt.Fprintf(console.Debug(ctx), "[%s] RPC: calling GetBuilderConfiguration {platform: %v}\n", tid, platform)
			response, err := cli.GetBuilderConfiguration(ctx, &builderv1beta.GetBuilderConfigurationRequest{
				Platform:            string(platform),
				SkipBuilderPreSpawn: conf.SkipPrespawn,
				BuilderName:         conf.Name,
				Experimental:        conf.Experimental,
				BuilderShape:        conf.Shape,
			})
			if err != nil {
				return nil, fnerrors.Newf("failed while creating %v build cluster: %w", platform, err)
			}

			fmt.Fprintf(console.Debug(ctx), "[%s] RPC: got buildkit_endpoint=%s server_ca_pem=%s shape=%s (took %v)\n",
				tid, response.GetBuildkitEndpoint(), response.GetServerCaPem(), response.GetShape(), time.Since(t))
			return response, nil
		})
}

func EnsureBuildCluster(ctx context.Context, platform BuildPlatform) (*builderv1beta.EnsureBuildInstanceResponse, error) {
	token, err := fnapi.IssueBearerToken(ctx)
	if err != nil {
		return nil, err
	}

	return tasks.Return(ctx, tasks.Action("nsc.ensure-build-cluster").HumanReadablef("Creating %s Build Cluster", platform),
		func(ctx context.Context) (*builderv1beta.EnsureBuildInstanceResponse, error) {
			tid := ids.NewRandomBase32ID(4)

			cli, conn, err := public.NewBuilderServiceClient(ctx, tid, token)
			if err != nil {
				return nil, err
			}

			defer conn.Close()

			t := time.Now()
			fmt.Fprintf(console.Debug(ctx), "[%s] RPC: calling EnsureBuildInstance {platform: %v}\n", tid, platform)
			response, err := cli.EnsureBuildInstance(ctx, &builderv1beta.EnsureBuildInstanceRequest{
				Platform: string(platform),
			})
			if err != nil {
				return nil, fnerrors.Newf("failed while creating %v build cluster: %w", platform, err)
			}

			fmt.Fprintf(console.Debug(ctx), "[%s] RPC: got instance_id=%s endpoint=%s authentication=%s encapsulation=%s (took %v)\n",
				tid, response.InstanceId, response.Endpoint, response.Authentication, response.Encapsulation, time.Since(t))
			return response, nil
		})
}

func MaybeEndpoint(api string) fnapi.ResolveFunc {
	return func(ctx context.Context, tok fnapi.ResolvedToken) (string, error) {
		if api != "" {
			return "https://" + api, nil
		}

		return endpoint.ResolveRegionalEndpoint(ctx, tok)
	}
}

func newComputeClient(ctx context.Context, resolver fnapi.ResolveFunc) (computeapi.Client, error) {
	token, err := fnapi.FetchToken(ctx)
	if err != nil {
		return computeapi.Client{}, err
	}

	reg, err := token.PreferredRegion(ctx)
	if err != nil {
		return computeapi.Client{}, err
	}

	ep, err := resolver(ctx, fnapi.ResolvedToken{PreferredRegion: reg})
	if err != nil {
		return computeapi.Client{}, err
	}

	return computeapi.NewClientWithEndpoint(ctx, ep, token)
}

func StartContainers(ctx context.Context, instanceID, apiEndpoint string, containers []*computev1beta.ContainerRequest) ([]*Container, error) {
	cli, err := newComputeClient(ctx, MaybeEndpoint(apiEndpoint))
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	resp, err := cli.Compute.StartContainers(ctx, &computev1beta.StartContainersRequest{
		InstanceId: instanceID,
		Containers: containers,
	})
	if err != nil {
		return nil, err
	}

	out := make([]*Container, len(resp.GetContainers()))
	for i, ctr := range resp.GetContainers() {
		ports := make([]*Container_ExportedContainerPort, len(ctr.GetExportedPort()))
		for j, p := range ctr.GetExportedPort() {
			proto := strings.ToLower(p.GetProto().String())
			if p.GetProto() == computev1beta.ContainerPort_PROTO_UNKNOWN {
				proto = "tcp"
			}

			var rules []*ContainerPort_HttpMatchRule
			for _, r := range p.GetHttpMatchRule() {
				rule := &ContainerPort_HttpMatchRule{
					DoesNotRequireAuth: r.GetDoesNotRequireAuth(),
				}
				if m := r.GetMatch(); m != nil {
					rule.Match = &ContainerPort_HttpMatch{
						Method: m.GetMethod(),
						Path:   m.GetPath(),
					}
				}
				rules = append(rules, rule)
			}

			ports[j] = &Container_ExportedContainerPort{
				Proto:         proto,
				ContainerPort: p.GetContainerPort(),
				ExportedPort:  p.GetExportedPort(),
				IngressFqdn:   p.GetFqdn(),
				HttpMatchRule: rules,
			}
		}

		out[i] = &Container{
			Id:           ctr.GetId(),
			Name:         ctr.GetName(),
			ExportedPort: ports,
		}
	}

	return out, nil
}

func WaitClusterReady(ctx context.Context, api API, clusterId string, waitFor time.Duration, opts WaitClusterOpts) (*CreateClusterResult, error) {
	ctx, done := context.WithTimeout(ctx, waitFor)
	defer done()

	var getResp GetKubernetesClusterResponse
	if err := tasks.Action("nscloud.cluster-wait").HumanReadable(opts.label()).Arg("cluster_id", clusterId).Run(ctx, func(ctx context.Context) error {
		var progress clusterCreateProgress
		progress.status.Store(instanceStatusHumanLabel(computev1beta.InstanceMetadata_PENDING, opts.WaitKind))
		tasks.Attachments(ctx).SetProgress(&progress)

		cli, err := newComputeClient(ctx, MaybeEndpoint(opts.ApiEndpoint))
		if err != nil {
			return err
		}
		defer cli.Close()

		lastStatus := "<none>"
		tries := 0
		for {
			doneWaiting, updatedID, permanent, err := waitInstanceOnce(ctx, cli, clusterId, opts, &progress, &lastStatus, &tries)
			if updatedID != "" {
				clusterId = updatedID
			}
			if doneWaiting {
				break
			}
			if err != nil {
				if permanent || isNonRetryableWaitError(err) {
					return err
				}

				tries++
				if tries >= 3 {
					return fnerrors.InvocationError("nscloud", "cluster never became ready (last status was %q, cluster id: %s): %w", lastStatus, clusterId, err)
				}
				fmt.Fprintf(console.Debug(ctx), "Failed to wait for cluster: %v\n", err)
			}

			if err := ctx.Err(); err != nil {
				return err
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}

		if err := api.GetKubernetesCluster.Do(ctx, GetKubernetesClusterRequest{
			ClusterId:     clusterId,
			ReturnPending: opts.WaitForService != "",
		}, MaybeEndpoint(opts.ApiEndpoint), fnapi.DecodeJSONResponse(&getResp)); err != nil {
			return err
		}

		if getResp.Cluster != nil {
			if getResp.Cluster.EndpointAddress != "" {
				tasks.Attachments(ctx).AddResult("cluster_address", getResp.Cluster.EndpointAddress)
			}

			tasks.Attachments(ctx).AddResult("deadline", getResp.Cluster.Deadline)
		}

		return nil
	}); err != nil {
		return nil, err
	}

	result := &CreateClusterResult{
		ClusterId:    clusterId,
		Cluster:      getResp.Cluster,
		BuildCluster: getResp.BuildCluster,
	}

	deadlineStr := getResp.Deadline
	if deadlineStr == "" && getResp.Cluster != nil {
		deadlineStr = getResp.Cluster.Deadline
	}
	if deadlineStr != "" {
		if t, err := time.Parse(time.RFC3339, deadlineStr); err == nil {
			result.Deadline = &t
		}
	}

	return result, nil
}

func waitInstanceOnce(ctx context.Context, cli computeapi.Client, clusterId string, opts WaitClusterOpts, progress *clusterCreateProgress, lastStatus *string, tries *int) (bool, string, bool, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := cli.Compute.WaitInstance(streamCtx, &computev1beta.WaitInstanceRequest{
		InstanceId: clusterId,
	})
	if err != nil {
		return false, clusterId, false, err
	}

	received := false
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			if received {
				return true, clusterId, false, nil
			}
			return false, clusterId, false, fnerrors.InvocationError("nscloud", "stream closed before cluster became ready")
		}
		if err != nil {
			return false, clusterId, false, err
		}

		received = true
		*tries = 0

		md := resp.GetMetadata()
		if md == nil {
			continue
		}

		progress.set(instanceStatusHumanLabel(md.GetStatus(), opts.WaitKind))
		*lastStatus = md.GetStatus().String()

		if md.GetInstanceId() != "" {
			clusterId = md.GetInstanceId()
		}

		if md.GetDestroyedAt() != nil || md.GetStatus() == computev1beta.InstanceMetadata_DESTROYED {
			return false, clusterId, true, fnerrors.InvocationError("nscloud", "cluster is destroyed (cluster id: %s)", clusterId)
		}

		if opts.WaitForService != "" && hasReadyService(md.GetServices(), opts.WaitForService) {
			return true, clusterId, false, nil
		}
	}
}

func hasReadyService(services []*computev1beta.InstanceMetadata_Service, name string) bool {
	for _, svc := range services {
		if svc.GetName() == name && svc.GetStatus() == computev1beta.InstanceMetadata_Service_READY {
			return true
		}
	}
	return false
}

func isNonRetryableWaitError(err error) bool {
	switch status.Code(err) {
	case codes.Canceled, codes.InvalidArgument, codes.NotFound, codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition:
		return true
	default:
		return false
	}
}

func instanceStatusHumanLabel(st computev1beta.InstanceMetadata_Status, kind string) string {
	switch st {
	case computev1beta.InstanceMetadata_PENDING:
		return "Waiting for resources"

	case computev1beta.InstanceMetadata_CREATING:
		switch kind {
		case "kubernetes":
			return "Waiting for Kubernetes"

		case "buildcluster":
			return "Waiting for build cluster"

		default:
			return "Starting isolated environment"
		}

	case computev1beta.InstanceMetadata_RUNNING:
		return "Ready"

	case computev1beta.InstanceMetadata_DESTROYING, computev1beta.InstanceMetadata_DESTROYED:
		return "Destroyed"

	case computev1beta.InstanceMetadata_ERROR:
		return "Error"
	}

	return st.String()
}

func ClusterService(cluster *KubernetesCluster, name string) *Cluster_ServiceState {
	if cluster == nil {
		return nil
	}

	for _, srv := range cluster.ServiceState {
		if srv.Name == name {
			return srv
		}
	}

	return nil
}

func DestroyCluster(ctx context.Context, api API, resolver fnapi.ResolveFunc, clusterId string) error {
	if resolver == nil {
		resolver = endpoint.ResolveRegionalEndpoint
	}

	return api.DestroyKubernetesCluster.Do(ctx, DestroyKubernetesClusterRequest{
		ClusterId: clusterId,
	}, resolver, nil)
}

func GetCluster(ctx context.Context, api API, clusterId string) (*GetKubernetesClusterResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.get").Arg("id", clusterId), func(ctx context.Context) (*GetKubernetesClusterResponse, error) {
		var response GetKubernetesClusterResponse
		if err := api.GetKubernetesCluster.Do(ctx, GetKubernetesClusterRequest{ClusterId: clusterId}, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

func EnsureCluster(ctx context.Context, api API, resolver fnapi.ResolveFunc, clusterId string) (*GetKubernetesClusterResponse, error) {
	if resolver == nil {
		resolver = endpoint.ResolveRegionalEndpoint
	}

	return tasks.Return(ctx, tasks.Action("nscloud.ensure").HumanReadable("Waiting for environment").Arg("id", clusterId), func(ctx context.Context) (*GetKubernetesClusterResponse, error) {
		var response GetKubernetesClusterResponse
		if err := api.EnsureKubernetesCluster.Do(ctx, EnsureKubernetesClusterRequest{ClusterId: clusterId}, resolver, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

func GetClusterSummary(ctx context.Context, api API, clusterId string, resources []string) (*GetKubernetesClusterSummaryResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.get-summary").LogLevel(1).Arg("id", clusterId), func(ctx context.Context) (*GetKubernetesClusterSummaryResponse, error) {
		var response GetKubernetesClusterSummaryResponse
		if err := api.GetKubernetesClusterSummary.Do(ctx, GetKubernetesClusterSummaryRequest{ClusterId: clusterId, Resource: resources}, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

func GetKubernetesConfig(ctx context.Context, api API, clusterId string) (*GetKubernetesConfigResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.get").Arg("id", clusterId), func(ctx context.Context) (*GetKubernetesConfigResponse, error) {
		var response GetKubernetesConfigResponse
		if err := api.GetKubernetesConfig.Do(ctx, GetKubernetesConfigRequest{ClusterId: clusterId}, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

func GetImageRegistry(ctx context.Context, api API) (*GetImageRegistryResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.get-image-registry"), func(ctx context.Context) (*GetImageRegistryResponse, error) {
		var response GetImageRegistryResponse
		if err := api.GetImageRegistry.Do(ctx, emptypb.Empty{}, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

type ListOpts struct {
	PreviousRuns bool
	NotOlderThan *time.Time
	Labels       map[string]string
	All          bool
	MaxEntries   int64
}

func ListClusters(ctx context.Context, api API, opts ListOpts) (*ListKubernetesClustersResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.cluster-list"), func(ctx context.Context) (*ListKubernetesClustersResponse, error) {
		req := ListKubernetesClustersRequest{
			IncludePreviousRuns: opts.PreviousRuns,
			NotOlderThan:        opts.NotOlderThan,
			KindFilter:          "MANUAL_ONLY",
			MaxEntries:          opts.MaxEntries,
		}

		if opts.All {
			req.KindFilter = "RETURN_ALL"
		}

		for key, value := range opts.Labels {
			req.LabelFilter = append(req.LabelFilter, &LabelFilterEntry{
				Name:  key,
				Value: value,
				Op:    "EQUAL",
			})
		}

		var list ListKubernetesClustersResponse
		if err := api.ListKubernetesClusters.Do(ctx, req, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&list)); err != nil {
			return nil, err
		}

		return &list, nil
	})
}

type LogsOpts struct {
	ClusterID   string
	StartTs     *time.Time
	EndTs       *time.Time
	Include     []*LogsSelector
	Exclude     []*LogsSelector
	ApiEndpoint string
}

var (
	streamResetError = regexp.MustCompile("^stream error:.*; received from peer$")
)

func TailClusterLogs(ctx context.Context, _ API, opts *LogsOpts, handle func(LogBlock) error) error {
	cli, err := newComputeClient(ctx, MaybeEndpoint(opts.ApiEndpoint))
	if err != nil {
		return err
	}
	defer cli.Close()

	stream, err := cli.Observability.StreamInstanceLogs(ctx, &computev1beta.StreamInstanceLogsRequest{
		InstanceId:          opts.ClusterID,
		Follow:              true,
		MatchContainerNames: extractMatchContainerNames(opts.Include),
	})
	if err != nil {
		return err
	}

	for {
		block, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if streamResetError.MatchString(err.Error()) {
				return fnerrors.Newf("Logs stream reset. We saw: %w\n\nThis can happen if no new logs arrived for a long time.\nIf you are still expecting new logs, please retry.", err)
			}

			return fnerrors.Newf("cluster log stream closed with error: %w", err)
		}

		if !matchesLogsSelectors(block.GetLabels(), opts.Include, opts.Exclude) {
			continue
		}

		if handle == nil {
			continue
		}

		lb := LogBlock{
			Labels: block.GetLabels(),
		}
		for _, line := range block.GetLines() {
			var ts time.Time
			if line.GetTimestamp() != nil {
				ts = line.GetTimestamp().AsTime()
			}
			lb.Line = append(lb.Line, LogLine{
				Timestamp: ts,
				Content:   line.GetContent(),
				Stream:    line.GetStream(),
			})
		}

		if err := handle(lb); err != nil {
			return err
		}
	}
}

func extractMatchContainerNames(include []*LogsSelector) *stdlib.StringMatcher {
	if len(include) == 0 {
		return nil
	}

	var names []string
	for _, sel := range include {
		if sel == nil || sel.ContainerName == "" || sel.Source == "containerd" {
			return nil
		}
		names = append(names, sel.ContainerName)
	}

	return &stdlib.StringMatcher{
		Op:     stdlib.StringMatcher_IS_ANY_OF,
		Values: names,
	}
}

func matchesLogsSelectors(labels map[string]string, include, exclude []*LogsSelector) bool {
	if len(include) > 0 {
		matched := false
		for _, sel := range include {
			if matchesLogsSelector(labels, sel) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	for _, sel := range exclude {
		if matchesLogsSelector(labels, sel) {
			return false
		}
	}

	return true
}

func matchesLogsSelector(labels map[string]string, sel *LogsSelector) bool {
	if sel == nil {
		return true
	}

	switch sel.Source {
	case "", "kubernetes":
		if sel.Namespace != "" && labels["kubernetes_pod_namespace"] != sel.Namespace {
			return false
		}
		if sel.PodName != "" && labels["kubernetes_pod_name"] != sel.PodName {
			return false
		}
		if sel.ContainerName != "" && labels["kubernetes_container_name"] != sel.ContainerName {
			return false
		}
		if sel.Source == "kubernetes" && sel.Namespace == "" && sel.PodName == "" && sel.ContainerName == "" {
			if labels["kubernetes_pod_name"] == "" && labels["kubernetes_pod_namespace"] == "" && labels["kubernetes_container_name"] == "" {
				return false
			}
		}
		return true

	case "containerd":
		if sel.Namespace != "" && labels["container_namespace"] != sel.Namespace && labels["namespace"] != sel.Namespace {
			return false
		}
		if sel.ContainerID != "" && labels["container_id"] != sel.ContainerID {
			return false
		}
		if sel.Namespace == "" && sel.ContainerID == "" {
			if labels["container_id"] == "" && labels["container_namespace"] == "" {
				return false
			}
		}
		return true

	default:
		return true
	}
}

func FetchClusterLogs(ctx context.Context, api API, req FetchLogsRequest) (*FetchLogsResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.fetch-cluster-logs"), func(ctx context.Context) (*FetchLogsResponse, error) {
		var response FetchLogsResponse
		if err := api.FetchClusterLogs.Do(ctx, req, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}

		return &response, nil
	})
}

func GetProfile(ctx context.Context, api API) (*GetProfileResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.get-profile"), func(ctx context.Context) (*GetProfileResponse, error) {
		var response GetProfileResponse
		if err := api.GetProfile.Do(ctx, emptypb.Empty{}, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

func RegisterIngress(ctx context.Context, api API, req RegisterIngressRequest, endpoint string) (*RegisterIngressResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.register-ingress"), func(ctx context.Context) (*RegisterIngressResponse, error) {
		var response RegisterIngressResponse
		if err := api.RegisterIngress.Do(ctx, req, MaybeEndpoint(endpoint), fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}
		return &response, nil
	})
}

func ListIngresses(ctx context.Context, api API, cluster *KubernetesCluster) (*ListIngressesResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.list-ingresses"), func(ctx context.Context) (*ListIngressesResponse, error) {
		var response ListIngressesResponse
		if err := api.ListIngresses.Do(ctx, ListIngressesRequest{ClusterId: cluster.ClusterId}, MaybeEndpoint(cluster.ApiEndpoint), fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}

		return &response, nil
	})
}

func DeleteIngress(ctx context.Context, api API, cluster *KubernetesCluster, ingressID string) error {
	return tasks.Return0(ctx, tasks.Action("nscloud.delete-ingress"), func(ctx context.Context) error {
		return api.DeleteIngress.Do(ctx, DeleteIngressRequest{ClusterId: cluster.ClusterId, IngressId: ingressID}, MaybeEndpoint(cluster.ApiEndpoint), nil)
	})
}

func ListVolumes(ctx context.Context, api API) (*ListVolumesResponse, error) {
	return tasks.Return(ctx, tasks.Action("nscloud.list-volumes"), func(ctx context.Context) (*ListVolumesResponse, error) {
		var response ListVolumesResponse
		if err := api.ListVolumes.Do(ctx, emptypb.Empty{}, endpoint.ResolveRegionalEndpoint, fnapi.DecodeJSONResponse(&response)); err != nil {
			return nil, err
		}

		return &response, nil
	})
}

func DestroyVolume(ctx context.Context, api API, id string) error {
	return tasks.Return0(ctx, tasks.Action("nscloud.destroy-single-volume"), func(ctx context.Context) error {
		return api.DestroyVolume.Do(ctx, DestroyVolumeRequest{Id: id}, endpoint.ResolveRegionalEndpoint, nil)
	})
}

func DestroyVolumeByTag(ctx context.Context, api API, tag string) error {
	return tasks.Return0(ctx, tasks.Action("nscloud.destroy-volumes"), func(ctx context.Context) error {
		return api.DestroyVolumeByTag.Do(ctx, DestroyVolumeByTagRequest{Tag: tag}, endpoint.ResolveRegionalEndpoint, nil)
	})
}

type clusterCreateProgress struct {
	status atomic.String
}

func (crp *clusterCreateProgress) set(status string)      { crp.status.Store(status) }
func (crp *clusterCreateProgress) FormatProgress() string { return crp.status.Load() }

func RefreshCluster(ctx context.Context, _ API, req RefreshKubernetesClusterRequest, endpoint string) (*RefreshKubernetesClusterResponse, error) {
	cli, err := newComputeClient(ctx, MaybeEndpoint(endpoint))
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	extendReq := &computev1beta.ExtendInstanceRequest{
		InstanceId: req.ClusterId,
	}
	if req.ExtendBySecs > 0 {
		extendReq.ExtendBy = durationpb.New(time.Duration(req.ExtendBySecs) * time.Second)
	}
	if req.EnsureMinimumSecs > 0 {
		extendReq.EnsureMinimum = durationpb.New(time.Duration(req.EnsureMinimumSecs) * time.Second)
	}

	resp, err := cli.Compute.ExtendInstance(ctx, extendReq)
	if err != nil {
		return nil, err
	}

	out := &RefreshKubernetesClusterResponse{}
	if resp.GetNewDeadline() != nil {
		out.NewDeadline = resp.GetNewDeadline().AsTime().Format(time.RFC3339)
	}
	return out, nil
}

func StartRefreshing(ctx context.Context, api API, cluster *KubernetesCluster, handle func(error) error) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	var lastRefresh time.Time
	for {
		if lastRefresh.IsZero() || time.Since(lastRefresh) > 5*time.Minute {
			if _, err := RefreshCluster(ctx, api, RefreshKubernetesClusterRequest{ClusterId: cluster.ClusterId}, cluster.ApiEndpoint); err != nil {
				if err := handle(err); err != nil {
					return err
				}
			} else {
				lastRefresh = time.Now()
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
