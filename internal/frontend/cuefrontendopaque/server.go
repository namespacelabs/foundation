// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cuefrontendopaque

import (
	"context"
	"fmt"
	"strings"

	"golang.org/x/exp/slices"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/frontend/cuefrontend"
	"namespacelabs.dev/foundation/internal/frontend/cuefrontend/args"
	"namespacelabs.dev/foundation/internal/frontend/fncue"
	"namespacelabs.dev/foundation/internal/parsing"
	"namespacelabs.dev/foundation/internal/parsing/invariants"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/pkggraph"
	"namespacelabs.dev/foundation/std/resources"
)

var (
	extensionFields = []string{
		"args", "env", "services", "ports", "unstable_permissions", "permissions", "probe", "probes", "security",
		"sidecars", "mounts", "resources", "requires", "tolerations", "annotations",
		"resourceLimits", "resourceRequests", "terminationGracePeriodSeconds", "fsGroupChangePolicy",
		"startupGracePeriodSeconds",
		"extensions", "nodeSelector", "replicas", "priorityClass", "pod_anti_affinity", "update_strategy",
		"spread_constraints", "dns_options", "listeners",
		// This is needed for the "spec" in server templates. This can't be a private field, otherwise it can't be overridden.
		"spec",
	}

	serverFields = append(slices.Clone(extensionFields),
		"id", "name", "class", "integration", "image", "imageFrom", "unstable_naming", "spec",
	)
)

type cueServer struct {
	Name  string `json:"name"`
	Class string `json:"class"`
	ID    string `json:"id"`

	cueServerExtension
}

type cueServerExtension struct {
	Args *args.ArgsListOrMap `json:"args"`
	Env  *args.EnvMap        `json:"env"`

	Requests *schema.Container_ResourceLimits `json:"resourceRequests"`
	Limits   *schema.Container_ResourceLimits `json:"resourceLimits"`

	Services map[string]cueService          `json:"services"`
	Ports    map[string]cuefrontend.CuePort `json:"ports"`

	UnstablePermissions *cuePermissions `json:"unstable_permissions,omitempty"`
	Permissions         *cuePermissions `json:"permissions,omitempty"`

	ReadinessProbe      *cueProbe                       `json:"probe"`  // `probe: exec: "foo-cmd"`
	Probes              map[string]cueProbe             `json:"probes"` // `probes: readiness: exec: "foo-cmd"`
	Security            *cueServerSecurity              `json:"security,omitempty"`
	Tolerations         []*schema.Server_Toleration     `json:"tolerations,omitempty"`
	FSGroupChangePolicy string                          `json:"fsGroupChangePolicy,omitempty"`
	Annotations         map[string]args.ResolvableValue `json:"annotations,omitempty"`
	NodeSelector        map[string]string               `json:"nodeSelector,omitempty"`

	TerminationGracePeriodSeconds int64 `json:"terminationGracePeriodSeconds,omitempty"`
	StartupGracePeriodSeconds     int32 `json:"startupGracePeriodSeconds,omitempty"`

	Replicas      int32  `json:"replicas"`
	PriorityClass string `json:"priorityClass,omitempty"`

	PodAntiAffinity   *schema.PodAntiAffinity   `json:"pod_anti_affinity,omitempty"`
	UpdateStrategy    *schema.UpdateStrategy    `json:"update_strategy,omitempty"`
	SpreadConstraints *schema.SpreadConstraints `json:"spread_constraints,omitempty"`
	DNSOptions        []*schema.DNSOption       `json:"dns_options,omitempty"`

	Listeners map[string]cuefrontend.CueListenerConfiguration `json:"listeners,omitempty"`

	Extensions []string `json:"extensions,omitempty"`
}

type cuePermissions struct {
	ClusterRoles []string `json:"clusterRoles"`
}

type cueServerSecurity struct {
	Privileged       bool     `json:"privileged"`
	HostNetwork      bool     `json:"hostNetwork"`
	HostPID          bool     `json:"hostPID"`
	Capabilities     []string `json:"capabilities"`
	DropCapabilities []string `json:"dropCapabilities"`
}

// TODO: converge the relevant parts with parseCueContainer.
func parseCueServer(ctx context.Context, env *schema.Environment, pl parsing.EarlyPackageLoader, pkg *pkggraph.Package, v *fncue.CueV) (*schema.Server, error) {
	loc := pkg.Location

	if err := cuefrontend.ValidateNoExtraFields(loc, "server" /* messagePrefix */, v, serverFields); err != nil {
		return nil, err
	}

	var bits cueServer
	if err := v.Val.Decode(&bits); err != nil {
		return nil, err
	}

	fragment, err := parseServerExtension(ctx, env, pl, pkg, bits.cueServerExtension, v)
	if err != nil {
		return nil, err
	}

	out := &schema.Server{
		Name:         bits.Name,
		Framework:    schema.Framework_OPAQUE,
		RunByDefault: true,
		Id:           bits.ID,
		Self:         fragment,
	}

	switch bits.Class {
	case "stateless", "", string(schema.DeployableClass_STATELESS):
		out.DeployableClass = string(schema.DeployableClass_STATELESS)
	case "stateful", string(schema.DeployableClass_STATEFUL):
		out.DeployableClass = string(schema.DeployableClass_STATEFUL)
	case "daemonset", string(schema.DeployableClass_DAEMONSET):
		out.DeployableClass = string(schema.DeployableClass_DAEMONSET)
	default:
		return nil, fnerrors.NewWithLocation(loc, "%s: server class is not supported", bits.Class)
	}

	return out, nil
}

func parseCueServerExtension(ctx context.Context, env *schema.Environment, pl parsing.EarlyPackageLoader, pkg *pkggraph.Package, v *fncue.CueV) (*schema.ServerFragment, error) {
	loc := pkg.Location

	if err := cuefrontend.ValidateNoExtraFields(loc, "extension" /* messagePrefix */, v, extensionFields); err != nil {
		return nil, err
	}

	var bits cueServerExtension
	if err := v.Val.Decode(&bits); err != nil {
		return nil, err
	}

	return parseServerExtension(ctx, env, pl, pkg, bits, v)
}

func parseServerExtension(ctx context.Context, env *schema.Environment, pl parsing.EarlyPackageLoader, pkg *pkggraph.Package, bits cueServerExtension, v *fncue.CueV) (*schema.ServerFragment, error) {
	loc := pkg.Location

	out := &schema.ServerFragment{
		MainContainer: &schema.Container{},
	}

	// Field validation needs to be done separately, because after parsing to JSON extra fields are lost.
	if services := v.LookupPath("services"); services.Exists() {
		it, err := services.Val.Fields()
		if err != nil {
			return nil, err
		}

		for it.Next() {
			if err := cuefrontend.ValidateNoExtraFields(loc, fmt.Sprintf("service %q:", it.Label()) /* messagePrefix */, &fncue.CueV{Val: it.Value()}, serviceFields); err != nil {
				return nil, err
			}
		}
	}

	var serviceProbes []*schema.Probe
	for name, svc := range bits.Services {
		parsed, probes, err := parseService(ctx, pl, loc, name, svc)
		if err != nil {
			return nil, err
		}

		if parsed.EndpointType == schema.Endpoint_INTERNET_FACING {
			out.Ingress = append(out.Ingress, parsed)
		} else {
			out.Service = append(out.Service, parsed)
		}

		if parsed.EndpointType != schema.Endpoint_INTERNET_FACING && len(svc.Ingress.Details.HttpRoutes) > 0 {
			return nil, fnerrors.NewWithLocation(loc, "http routes are not supported for a private service %q", name)
		}

		serviceProbes = append(serviceProbes, probes...)
	}

	for name, port := range bits.Ports {
		p := &schema.Endpoint_Port{
			Name:          name,
			ContainerPort: port.ContainerPort,
			HostPort:      port.HostPort,
		}

		switch strings.ToLower(port.Protocol) {
		case "tcp", "":
			p.Protocol = schema.Endpoint_Port_TCP
		case "udp":
			p.Protocol = schema.Endpoint_Port_UDP
		default:
			return nil, fnerrors.Newf("unknown protocol %q", port.Protocol)
		}

		out.MainContainer.ContainerPort = append(out.MainContainer.ContainerPort, p)
	}

	slices.SortFunc(out.MainContainer.ContainerPort, func(a, b *schema.Endpoint_Port) int { return strings.Compare(a.Name, b.Name) })

	var err error
	out.Probe, err = parseProbes(loc, serviceProbes, bits)
	if err != nil {
		return nil, err
	}

	out.MainContainer.Args = bits.Args.Parsed()
	out.MainContainer.Env, err = bits.Env.Parsed(ctx, pl, loc)
	if err != nil {
		return nil, err
	}

	out.MainContainer.Limits = bits.Limits
	out.MainContainer.Requests = bits.Requests

	out.MainContainer.TerminationGracePeriodSeconds = bits.TerminationGracePeriodSeconds
	if bits.StartupGracePeriodSeconds < 0 {
		return nil, fnerrors.NewWithLocation(loc, "startupGracePeriodSeconds must not be negative")
	}
	out.MainContainer.StartupGracePeriodSeconds = bits.StartupGracePeriodSeconds

	if sidecars := v.LookupPath("sidecars"); sidecars.Exists() {
		it, err := sidecars.Val.Fields()
		if err != nil {
			return nil, err
		}

		for it.Next() {
			val := &fncue.CueV{Val: it.Value()}

			if err := cuefrontend.ValidateNoExtraFields(loc, fmt.Sprintf("sidecar %q:", it.Label()) /* messagePrefix */, val, sidecarFields); err != nil {
				return nil, err
			}

			parsedContainer, err := parseCueContainer(ctx, env, pl, pkg, it.Label(), loc, val)
			if err != nil {
				return nil, err
			}

			out.Volume = append(out.Volume, parsedContainer.volumes...)
			pkg.Binaries = append(pkg.Binaries, parsedContainer.inlineBinaries...)

			if v, _ := val.LookupPath("init").Val.Bool(); v {
				out.InitContainer = append(out.InitContainer, parsedContainer.container)
			} else {
				out.Sidecar = append(out.Sidecar, parsedContainer.container)
			}
		}
	}

	if mounts := v.LookupPath("mounts"); mounts.Exists() {
		parsedMounts, volumes, err := cuefrontend.ParseMounts(ctx, pl, loc, mounts)
		if err != nil {
			return nil, fnerrors.NewWithLocation(loc, "parsing volumes failed: %w", err)
		}

		out.Volume = append(out.Volume, volumes...)
		out.MainContainer.Mount = parsedMounts
	}

	// XXX Hm, if anything this should be other way around.
	out.Volume = append(out.Volume, pkg.Volumes...)

	if resources := v.LookupPath("resources"); resources.Exists() {
		resourceList, err := cuefrontend.ParseResourceList(resources)
		if err != nil {
			return nil, fnerrors.NewWithLocation(loc, "parsing resources failed: %w", err)
		}

		pack, err := resourceList.ToPack(ctx, env, pl, pkg)
		if err != nil {
			return nil, err
		}

		out.ResourcePack = pack
	}

	var availableServers schema.PackageList
	availableServers.Add(pkg.PackageName())

	if requires := v.LookupPath("requires"); requires.Exists() {
		declaredStack, err := parseRequires(ctx, pl, loc, requires)
		if err != nil {
			return nil, err
		}

		availableServers.AddMultiple(declaredStack...)

		if err := parsing.AddServersAsResources(ctx, pl, schema.MakePackageSingleRef(pkg.PackageName()), declaredStack, out); err != nil {
			return nil, err
		}
	}

	for _, env := range out.MainContainer.Env {
		var dep schema.PackageName
		var builtinName string

		if endpoint := env.GetValue().GetFromServiceEndpoint(); endpoint != nil {
			dep = endpoint.GetServerRef().AsPackageName()
			builtinName = `fromServiceEndpoint`
		}

		if ingress := env.GetValue().GetFromServiceIngress(); ingress != nil {
			dep = ingress.GetServerRef().AsPackageName()
			builtinName = `fromServiceIngress`
		}

		if builtinName != "" && !availableServers.Has(dep) {
			// TODO reconcider if we want to implicitly add the dependency NSL-357
			return nil, fnerrors.NewWithLocation(loc, "environment variable %s cannot be fulfilled:\nserver %q is referenced in %q but it is not in the server stack. Please explitly add this server to the `requires` list.\n", env.Name, dep, builtinName)
		}
	}

	permissions := bits.UnstablePermissions
	if bits.Permissions != nil {
		if err := parsing.RequireFeature(loc.Module, "experimental/kubernetes/permissions"); err != nil {
			return nil, fnerrors.AttachLocation(loc, err)
		}
		permissions = bits.Permissions
	}

	if permissions != nil {
		out.Permissions = &schema.ServerPermissions{}

		for _, clusterRole := range permissions.ClusterRoles {
			parsed, err := pkggraph.ParseAndLoadRef(ctx, pl, pkg.Location, clusterRole)
			if err != nil {
				return nil, err
			}

			out.Permissions.ClusterRole = append(out.Permissions.ClusterRole, &schema.ServerPermissions_ClusterRole{
				Label:      parsed.Canonical(),
				ResourceId: resources.ResourceID(parsed),
			})

			if out.ResourcePack == nil {
				out.ResourcePack = &schema.ResourcePack{}
			}
			out.ResourcePack.ResourceRef = append(out.ResourcePack.ResourceRef, parsed)
		}
	}

	if bits.Security != nil {
		if err := parsing.RequireFeature(loc.Module, "experimental/container/security"); err != nil {
			return nil, fnerrors.AttachLocation(loc, err)
		}

		out.MainContainer.Security = &schema.Container_Security{
			Privileged:       bits.Security.Privileged,
			HostNetwork:      bits.Security.HostNetwork,
			HostPid:          bits.Security.HostPID,
			Capabilities:     bits.Security.Capabilities,
			DropCapabilities: bits.Security.DropCapabilities,
		}
	}

	if len(bits.NodeSelector) > 0 {
		if err := parsing.RequireFeature(loc.Module, "experimental/container/nodeSelector"); err != nil {
			return nil, fnerrors.AttachLocation(loc, err)
		}

		for k, v := range bits.NodeSelector {
			out.NodeSelector = append(out.NodeSelector, &schema.NodeSelectorItem{
				Key:   k,
				Value: v,
			})
		}
	}

	if len(bits.Tolerations) > 0 {
		if err := parsing.RequireFeature(loc.Module, "experimental/container/tolerations"); err != nil {
			return nil, fnerrors.AttachLocation(loc, err)
		}

		out.Toleration = bits.Tolerations
	}

	if bits.FSGroupChangePolicy != "" {
		if err := parsing.RequireFeature(loc.Module, "experimental/container/fsGroupChangePolicy"); err != nil {
			return nil, fnerrors.AttachLocation(loc, err)
		}
		switch bits.FSGroupChangePolicy {
		case "Always":
			out.FsGroupChangePolicy = schema.ServerFragment_ALWAYS
		case "OnRootMismatch":
			out.FsGroupChangePolicy = schema.ServerFragment_ON_ROOT_MISMATCH
		default:
			return nil, fnerrors.NewWithLocation(loc, "unsupported fsGroupChangePolicy %q: expected Always or OnRootMismatch", bits.FSGroupChangePolicy)
		}
	}

	if len(bits.Annotations) > 0 {
		if err := parsing.RequireFeature(loc.Module, "experimental/container/annotations"); err != nil {
			return nil, fnerrors.AttachLocation(loc, err)
		}

		for k, v := range bits.Annotations {
			entry, err := v.ToProto(ctx, pl, pkg.Location)
			if err != nil {
				return nil, fnerrors.AttachLocation(loc, err)
			}

			out.Annotation = append(out.Annotation, &schema.NamedResolvable{Name: k, Value: entry})
		}

		slices.SortFunc(out.Annotation, func(a, b *schema.NamedResolvable) int {
			return strings.Compare(a.Name, b.Name)
		})
	}

	if sc := bits.SpreadConstraints; sc != nil {
		if sc.GetMaxSkew() == 0 || sc.GetTopologyKey() == "" || sc.GetLabelSelector() == nil {
			return nil, fnerrors.NewWithLocation(loc, "max_skew, topology_key and label_selector are required in spread_constraints")
		}
	}

	out.Replicas = bits.Replicas
	out.PriorityClass = bits.PriorityClass
	out.PodAntiAffinity = bits.PodAntiAffinity
	out.UpdateStrategy = bits.UpdateStrategy
	out.SpreadConstraints = bits.SpreadConstraints
	out.DnsOptions = bits.DNSOptions

	for name, lst := range bits.Listeners {
		pm, err := cuefrontend.ParsePort("server-port-"+name, lst.Port)
		if err != nil {
			return nil, err
		}

		l := &schema.Listener{
			Name:     name,
			Protocol: lst.Protocol,
			Port:     pm,
		}

		out.Listener = append(out.Listener, l)
	}

	for _, ext := range bits.Extensions {
		pkg := schema.PackageName(ext)
		if err := invariants.EnsurePackageLoaded(ctx, pl, loc.PackageName, pkg); err != nil {
			return nil, err
		}
		out.Extension = append(out.Extension, ext)
	}

	return out, nil
}

func ensureLoad(ctx context.Context, pl parsing.EarlyPackageLoader, parent *pkggraph.Package, ref *schema.PackageRef) (*pkggraph.Package, error) {
	pkg := ref.AsPackageName()
	if pkg != parent.PackageName() {
		return pl.LoadByName(ctx, pkg)
	}

	return parent, nil
}
