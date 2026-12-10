// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kubernetes

import (
	"context"
	"encoding/json"
	"testing"

	netv1 "k8s.io/api/networking/v1"
	"namespacelabs.dev/foundation/framework/kubernetes/kubedef"
	"namespacelabs.dev/foundation/internal/networking/ingress/nginx"
	"namespacelabs.dev/foundation/internal/protos"
	"namespacelabs.dev/foundation/internal/providers/nscloud/nsingress"
	"namespacelabs.dev/foundation/internal/runtime/kubernetes/client"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/cfg"
)

func TestBindNamespaceSkipsIngressControllerForEphemeralNscloud(t *testing.T) {
	env := &schema.Environment{Name: "test", Ephemeral: true}
	workspace := cfg.MakeSyntheticWorkspace(&schema.Workspace{ModuleName: "example.com/test"}, nil)
	config := cfg.MakeConfigurationWith(env.Name, workspace, cfg.ConfigurationSlice{
		Configuration: protos.WrapAnysOrDie(&client.HostEnv{Provider: "nscloud"}),
	})

	bound := bindNamespace(cfg.MakeUnverifiedContext(config, env))
	if !bound.skipIngressControllerWait {
		t.Fatal("ephemeral nscloud namespace waits for an in-cluster ingress controller")
	}
}

func TestPlanIngressWaitsForControllerInEphemeralEnvironment(t *testing.T) {
	const packageName = "example.com/test/server"

	for _, tt := range []struct {
		name                      string
		skipIngressControllerWait bool
		wantReadiness             bool
	}{
		{name: "local", wantReadiness: true},
		{name: "nscloud", skipIngressControllerWait: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planIngress(context.Background(), nginx.IngressClass(), BoundNamespace{
				env:                       &schema.Environment{Name: "test", Ephemeral: true},
				namespace:                 "test",
				skipIngressControllerWait: tt.skipIngressControllerWait,
			}, &schema.Stack{Entry: []*schema.Stack_Entry{{
				Server: &schema.Server{PackageName: packageName, Id: "server"},
			}}}, []*schema.IngressFragment{{
				Name:   "server",
				Owner:  packageName,
				Domain: &schema.Domain{Fqdn: "server.example.com"},
				HttpPath: []*schema.IngressFragment_IngressHttpPath{{
					Path: "/", Service: "server", ServicePort: 8080,
				}},
			}})
			if err != nil {
				t.Fatalf("planIngress: %v", err)
			}

			var found bool
			for _, def := range plan.Definitions {
				if def.GetImpl().MessageIs(&kubedef.OpEnsureIngressController{}) {
					found = true
					break
				}
			}
			if found != tt.wantReadiness {
				t.Fatalf("controller readiness operation = %t, want %t", found, tt.wantReadiness)
			}
		})
	}
}

func TestPlanIngressSkipsControllerWaitForExternalIngress(t *testing.T) {
	const packageName = "example.com/test/server"

	ext := nsingress.ExternalIngressClass("nscloud-sjc1-services-internal-7jr1k", "envoy-public-https-amtdbo7v1jrj9jt9")
	if ext.Service() != nil {
		t.Fatalf("external ingress Service() = %+v, want nil", ext.Service())
	}
	defs, err := ext.Ensure(context.Background())
	if err != nil || len(defs) != 0 {
		t.Fatalf("external ingress Ensure() = (%v, %v), want empty", defs, err)
	}

	plan, err := planIngress(context.Background(), ext, BoundNamespace{
		env:       &schema.Environment{Name: "nscloud-sjc1-services", Purpose: schema.Environment_PRODUCTION},
		namespace: "nscloud-sjc1-services-internal-7jr1k",
	}, &schema.Stack{Entry: []*schema.Stack_Entry{{
		Server: &schema.Server{PackageName: packageName, Id: "server"},
	}}}, []*schema.IngressFragment{{
		Name:   "server",
		Owner:  packageName,
		Domain: &schema.Domain{Fqdn: "server.example.com", Managed: schema.Domain_USER_SPECIFIED},
		HttpPath: []*schema.IngressFragment_IngressHttpPath{{
			Path: "/", Service: "server", ServicePort: 8080,
		}},
	}})
	if err != nil {
		t.Fatalf("planIngress: %v", err)
	}

	if len(plan.Definitions) == 0 {
		t.Fatal("expected non-empty ingress deployment plan")
	}

	var foundIngress bool
	for _, def := range plan.Definitions {
		if def.GetImpl().MessageIs(&kubedef.OpEnsureIngressController{}) {
			t.Fatal("external ingress should not emit OpEnsureIngressController")
		}
		var apply kubedef.OpApply
		if def.GetImpl().MessageIs(&apply) {
			if err := def.GetImpl().UnmarshalTo(&apply); err != nil {
				t.Fatalf("unmarshal OpApply: %v", err)
			}
			var ing netv1.Ingress
			if err := json.Unmarshal([]byte(apply.BodyJson), &ing); err != nil {
				t.Fatalf("unmarshal Ingress: %v", err)
			}
			if ing.Kind == "Ingress" {
				foundIngress = true
				if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "nginx" {
					t.Fatalf("ingressClassName = %v, want nginx", ing.Spec.IngressClassName)
				}
			}
		}
	}
	if !foundIngress {
		t.Fatal("expected an Ingress OpApply definition in plan")
	}
}
