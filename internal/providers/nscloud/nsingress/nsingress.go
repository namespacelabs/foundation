// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package nsingress

import (
	"context"
	"fmt"

	"namespacelabs.dev/foundation/framework/kubernetes/kubedef"
	"namespacelabs.dev/foundation/internal/networking/ingress/nginx"
	"namespacelabs.dev/foundation/schema"
)

const (
	LocalBaseDomain = "nslocal.host"
	CloudBaseDomain = "nscloud.dev"
)

type Ingress struct {
	nginx.Ingress
	externalService *kubedef.OpMapAddress_ServiceRef
}

func IngressClass() kubedef.IngressClass {
	return Ingress{}
}

func ExternalIngressClass(namespace, serviceName string) kubedef.IngressClass {
	return Ingress{
		externalService: &kubedef.OpMapAddress_ServiceRef{
			Namespace:   namespace,
			ServiceName: serviceName,
		},
	}
}

func (n Ingress) Name() string {
	if n.externalService != nil {
		return "nsingress-external"
	}
	return "nsingress-nginx"
}

func (n Ingress) Ensure(ctx context.Context) ([]*schema.SerializedInvocation, error) {
	if n.externalService != nil {
		return nil, nil
	}
	return n.Ingress.Ensure(ctx)
}

func (n Ingress) Service() *kubedef.IngressSelector {
	if n.externalService != nil {
		return nil
	}
	return n.Ingress.Service()
}

func (Ingress) ComputeNaming(ctx context.Context, env *schema.Environment, source *schema.Naming) (*schema.ComputedNaming, error) {
	if env.Purpose != schema.Environment_PRODUCTION {
		return &schema.ComputedNaming{
			Source:     source,
			BaseDomain: LocalBaseDomain,
			Managed:    schema.Domain_LOCAL_MANAGED,
		}, nil
	}

	if !source.GetEnableNamespaceManaged() {
		return &schema.ComputedNaming{}, nil
	}

	org := source.GetWithOrg()
	if org == "" {
		return &schema.ComputedNaming{}, nil
	}

	return &schema.ComputedNaming{
		Source:     source,
		BaseDomain: fmt.Sprintf("%s.%s", org, CloudBaseDomain),
		Managed:    schema.Domain_CLOUD_MANAGED,
	}, nil
}

func (n Ingress) PrepareRoute(ctx context.Context, env *schema.Environment, srv *schema.Stack_Entry, domain *schema.Domain, ns, name string) (*kubedef.IngressAllocatedRoute, error) {
	var route kubedef.IngressAllocatedRoute

	if domain.Managed == schema.Domain_CLOUD_MANAGED || domain.Managed == schema.Domain_USER_SPECIFIED_TLS_MANAGED {
		cert, err := AllocateDomainCertificate(ctx, env, srv, domain)
		if err != nil {
			return nil, err
		}

		route.Certificates = MakeCertificateSecrets(ns, domain, cert)
	}

	if domain.Managed == schema.Domain_CLOUD_MANAGED {
		if n.externalService != nil {
			// Omit IngressNs/IngressName so OpMapAddress resolves exclusively from the external
			// LoadBalancer Service and never falls back to Ingress.Status.LoadBalancer.
			route.Map = []*kubedef.OpMapAddress{{
				Fdqn:           domain.Fqdn,
				IngressService: n.externalService,
			}}
		} else {
			route.Map = []*kubedef.OpMapAddress{{
				Fdqn:        domain.Fqdn,
				IngressNs:   ns,
				IngressName: name,
				IngressService: &kubedef.OpMapAddress_ServiceRef{
					Namespace:   n.Service().InClusterController.GetNamespace(),
					ServiceName: n.Service().LoadBalancerServiceName,
				},
			}}
		}
	}

	return &route, nil
}
