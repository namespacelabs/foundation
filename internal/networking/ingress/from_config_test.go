// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ingress

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"namespacelabs.dev/foundation/framework/kubernetes/kubedef"
	"namespacelabs.dev/foundation/internal/protos"
	"namespacelabs.dev/foundation/internal/runtime/kubernetes/client"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/cfg"
)

func TestFromConfigUsesExternalIngress(t *testing.T) {
	got, err := FromConfig(client.Prepared{
		HostEnv: &client.HostEnv{Provider: "k3s-ssh"},
		ExternalIngress: &client.ExternalIngress{
			ServiceNamespace: "nscloud-sjc1-services-internal-7jr1k",
			ServiceName:      "envoy-public-https-amtdbo7v1jrj9jt9",
		},
	})
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}

	if got.Name() != "nsingress-external" {
		t.Fatalf("got Name() = %q, want nsingress-external", got.Name())
	}
	if got.Service() != nil {
		t.Fatalf("Service() = %+v, want nil", got.Service())
	}
	defs, err := got.Ensure(context.Background())
	if err != nil || len(defs) != 0 {
		t.Fatalf("Ensure() = (%v, %v), want empty", defs, err)
	}

	for _, tc := range []struct {
		name string
		cfg  client.Prepared
	}{
		{
			name: "empty service_name",
			cfg: client.Prepared{
				ExternalIngress: &client.ExternalIngress{ServiceNamespace: "ns"},
			},
		},
		{
			name: "whitespace service_namespace",
			cfg: client.Prepared{
				ExternalIngress: &client.ExternalIngress{ServiceNamespace: "  ", ServiceName: "svc"},
			},
		},
		{
			name: "incompatible host ingress class",
			cfg: client.Prepared{
				HostEnv: &client.HostEnv{IngressClass: "gclb"},
				ExternalIngress: &client.ExternalIngress{
					ServiceNamespace: "ns",
					ServiceName:      "svc",
				},
			},
		},
		{
			name: "unsupported cluster ingress classes",
			cfg: client.Prepared{
				Configuration: client.ClusterConfiguration{
					SupportedIngressClasses: []string{"nginx", "gclb"},
				},
				ExternalIngress: &client.ExternalIngress{
					ServiceNamespace: "ns",
					ServiceName:      "svc",
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := FromConfig(tc.cfg); err == nil {
				t.Fatalf("FromConfig(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestCheckGetExternalIngressValidation(t *testing.T) {
	env := &schema.Environment{Name: "nscloud-zrh-services", Purpose: schema.Environment_PRODUCTION}
	ws := cfg.MakeSyntheticWorkspace(&schema.Workspace{ModuleName: "example.com/test"}, nil)

	c := cfg.MakeConfigurationWith(env.Name, ws, cfg.ConfigurationSlice{
		Configuration: protos.WrapAnysOrDie(&client.HostEnv{Provider: "k3s-ssh"}),
	})
	ext, err := client.CheckGetExternalIngress(c)
	if err != nil || ext != nil {
		t.Fatalf("unset CheckGetExternalIngress = (%v, %v), want (nil, nil)", ext, err)
	}

	c = cfg.MakeConfigurationWith(env.Name, ws, cfg.ConfigurationSlice{
		Configuration: protos.WrapAnysOrDie(&client.ExternalIngress{
			ServiceNamespace: "nscloud-zrh-services-internal-7jr1k",
			ServiceName:      "envoy-public-https-amtdbo7v1jrj9jt9",
		}),
	})
	ext, err = client.CheckGetExternalIngress(c)
	if err != nil || ext == nil {
		t.Fatalf("valid CheckGetExternalIngress = (%v, %v), want populated value", ext, err)
	}
	if ext.ServiceNamespace != "nscloud-zrh-services-internal-7jr1k" || ext.ServiceName != "envoy-public-https-amtdbo7v1jrj9jt9" {
		t.Fatalf("unexpected external ingress: %+v", ext)
	}

	for _, invalid := range []*client.ExternalIngress{
		{ServiceNamespace: "ns"},
		{ServiceName: "envoy-public-https-amtdbo7v1jrj9jt9"},
		{ServiceNamespace: "   ", ServiceName: "envoy-public-https-amtdbo7v1jrj9jt9"},
	} {
		c = cfg.MakeConfigurationWith(env.Name, ws, cfg.ConfigurationSlice{
			Configuration: protos.WrapAnysOrDie(invalid),
		})
		if _, err := client.CheckGetExternalIngress(c); err == nil {
			t.Fatalf("expected error for invalid ExternalIngress %+v", invalid)
		}
	}
}

func TestExternalIngressSurvivesPreferDevhostConfiguration(t *testing.T) {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	cfg.SetupFlags(fs)
	if err := fs.Set("prefer_devhost_configuration", "true"); err != nil {
		t.Fatalf("set prefer_devhost_configuration: %v", err)
	}
	t.Cleanup(func() { _ = fs.Set("prefer_devhost_configuration", "false") })

	env := &schema.Environment{Name: "nscloud-zrh-services", Purpose: schema.Environment_PRODUCTION}
	ws := cfg.MakeSyntheticWorkspace(&schema.Workspace{
		ModuleName: "example.com/test",
		EnvSpec: []*schema.Workspace_EnvironmentSpec{{
			Name: env.Name,
			Configuration: protos.WrapAnysOrDie(
				&client.HostEnv{Provider: "workspace-provider"},
				&client.ExternalIngress{
					ServiceNamespace: "nscloud-zrh-services-internal-7jr1k",
					ServiceName:      "envoy-public-https-amtdbo7v1jrj9jt9",
				},
			),
		}},
	}, nil)

	devHost := &schema.DevHost{
		Configure: []*schema.DevHost_ConfigureEnvironment{{
			Name:          env.Name,
			Configuration: protos.WrapAnysOrDie(&client.HostEnv{Provider: "devhost-override"}),
		}},
	}

	conf, err := cfg.MakeConfigurationCompat(nil, ws, devHost, env)
	if err != nil {
		t.Fatalf("MakeConfigurationCompat: %v", err)
	}

	hostEnv, err := client.CheckGetHostEnv(conf)
	if err != nil {
		t.Fatalf("CheckGetHostEnv: %v", err)
	}
	if hostEnv.Provider != "devhost-override" {
		t.Fatalf("hostEnv.Provider = %q, want devhost-override", hostEnv.Provider)
	}

	ext, err := client.CheckGetExternalIngress(conf)
	if err != nil || ext == nil {
		t.Fatalf("CheckGetExternalIngress = (%v, %v), want preserved ExternalIngress", ext, err)
	}
	if ext.ServiceNamespace != "nscloud-zrh-services-internal-7jr1k" || ext.ServiceName != "envoy-public-https-amtdbo7v1jrj9jt9" {
		t.Fatalf("unexpected external ingress: %+v", ext)
	}
}

func TestResolveLoadBalancerStatusExternalIngress(t *testing.T) {
	for _, tc := range []struct {
		name           string
		svc            corev1.Service
		wantErrContain string
		wantIP         string
	}{
		{
			name: "returns external LoadBalancer IP",
			svc: corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: "svc-ns", Name: "envoy-public"},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{IP: "203.0.113.10"}},
					},
				},
			},
			wantIP: "203.0.113.10",
		},
		{
			name: "pending LoadBalancer returns empty instead of reading nginx Ingress",
			svc: corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: "svc-ns", Name: "envoy-public"},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
			},
		},
		{
			name: "non-LoadBalancer service fails immediately",
			svc: corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: "svc-ns", Name: "envoy-public"},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP},
			},
			wantErrContain: `expected "LoadBalancer"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ingressFetched bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/namespaces/svc-ns/services/envoy-public":
					_ = json.NewEncoder(w).Encode(tc.svc)
				default:
					if strings.Contains(r.URL.Path, "/ingresses") {
						ingressFetched = true
						_ = json.NewEncoder(w).Encode(netv1.Ingress{
							Status: netv1.IngressStatus{
								LoadBalancer: netv1.IngressLoadBalancerStatus{
									Ingress: []netv1.IngressLoadBalancerIngress{{IP: "198.51.100.99"}},
								},
							},
						})
						return
					}
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cli, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
			if err != nil {
				t.Fatalf("kubernetes.NewForConfig: %v", err)
			}

			lb, err := resolveLoadBalancerStatus(context.Background(), cli, &kubedef.OpMapAddress{
				Fdqn: "svc.nscloud-zrh-services.namespacelabs.nscloud.dev",
				IngressService: &kubedef.OpMapAddress_ServiceRef{
					Namespace:   "svc-ns",
					ServiceName: "envoy-public",
				},
			})

			if ingressFetched {
				t.Fatal("external ingress should never fetch Ingress.Status.LoadBalancer")
			}
			if tc.wantErrContain != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContain) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveLoadBalancerStatus: %v", err)
			}
			gotIP := ""
			if len(lb.Ingress) > 0 {
				gotIP = lb.Ingress[0].IP
			}
			if gotIP != tc.wantIP {
				t.Fatalf("resolved IP = %q, want %q", gotIP, tc.wantIP)
			}
		})
	}
}
