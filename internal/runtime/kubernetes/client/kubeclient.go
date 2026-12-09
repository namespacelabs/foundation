// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package client

import (
	"context"
	"net/url"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"namespacelabs.dev/foundation/framework/kubernetes/kubeclient"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/workspace/dirs"
	fnschema "namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/cfg"
	"namespacelabs.dev/foundation/std/tasks"
)

var (
	hostEnvConfigType         = cfg.DefineConfigType[*HostEnv]()
	externalIngressConfigType = cfg.DefineConfigType[*ExternalIngress]()
)

type ClusterConfiguration struct {
	Config                  clientcmdapi.Config
	TokenProvider           TokenProviderFunc
	Ephemeral               bool // Set to true if thie target cluster is ephemeral.
	ProviderSpecific        any  // Up to an implementation to attach state if needed.
	Labels                  []*fnschema.Label
	SupportedIngressClasses []string
}

type DeferredProvider struct{}

type TokenProviderFunc func(context.Context) (string, error)

type ProviderFunc func(context.Context, cfg.Configuration) (ClusterConfiguration, error)

var (
	providers = map[string]ProviderFunc{}
)

type Prepared struct {
	Clientset       *k8s.Clientset
	RESTConfig      *rest.Config
	ClientConfig    clientcmd.ClientConfig
	HostEnv         *HostEnv
	ExternalIngress *ExternalIngress
	Configuration   ClusterConfiguration
}

func RegisterConfigurationProvider(name string, p ProviderFunc) {
	providers[name] = p
}

type configResult struct {
	ClientConfig        clientcmd.ClientConfig
	ConfigurationSource string // If set, kubeconfig was loaded from this file.
	ClusterConfiguration
}

func (conf ClusterConfiguration) AsResult() *configResult {
	return &configResult{
		ClientConfig:         clientcmd.NewDefaultClientConfig(conf.Config, nil),
		ClusterConfiguration: conf,
	}
}

func computeConfig(ctx context.Context, c *HostEnv, config cfg.Configuration) (*configResult, error) {
	if c.Incluster {
		return nil, nil
	}

	if c.Provider != "" {
		provider := providers[c.Provider]
		if provider == nil {
			return nil, fnerrors.BadInputError("%s: no such kubernetes configuration provider", c.Provider)
		}

		result, err := provider(ctx, config)
		if err != nil {
			return nil, err
		}

		return result.AsResult(), nil
	}

	if c.StaticConfig != nil {
		return &configResult{
			ClientConfig: clientcmd.NewDefaultClientConfig(*kubeclient.MakeApiConfig(c.StaticConfig), nil),
		}, nil
	}

	if c.GetKubeconfig() == "" {
		return nil, fnerrors.Newf("hostEnv.Kubeconfig is required")
	}

	existing, err := LoadExistingConfiguration(c.GetKubeconfig(), c.GetContext())
	if err != nil {
		return nil, err
	}

	return &configResult{ClientConfig: existing, ConfigurationSource: c.GetKubeconfig()}, nil
}

func LoadExistingConfiguration(kubeConfig, contextName string) (clientcmd.ClientConfig, error) {
	kubeconfig, err := dirs.ExpandHome(kubeConfig)
	if err != nil {
		return nil, err
	}

	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: contextName}), nil
}

func obtainRESTConfig(ctx context.Context, hostEnv *HostEnv, computed *configResult) (*rest.Config, error) {
	if hostEnv != nil && hostEnv.Incluster {
		config, err := rest.InClusterConfig()
		return config, err
	}

	restcfg, err := computed.ClientConfig.ClientConfig()
	if err != nil {
		if computed.ConfigurationSource != "" {
			return nil, fnerrors.Newf("failed to load existing configuration from %q: %w", computed.ConfigurationSource, err)
		}

		return nil, fnerrors.Newf("failed to load kubernetes configuration: %w", err)
	}

	if computed.TokenProvider != nil {
		token, err := computed.TokenProvider(ctx)
		if err != nil {
			return nil, err
		}

		restcfg.BearerToken = token
	}

	return restcfg, nil
}

func NewClient(ctx context.Context, cfg cfg.Configuration) (*Prepared, error) {
	tasks.TraceCaller(ctx, console.Debug, "kubernetes.NewClient")

	hostEnv, err := CheckGetHostEnv(cfg)
	if err != nil {
		return nil, err
	}

	externalIngress, err := CheckGetExternalIngress(cfg)
	if err != nil {
		return nil, err
	}

	computed, err := computeConfig(ctx, hostEnv, cfg)
	if err != nil {
		return nil, err
	}

	prepared, err := NewClientFromResult(ctx, hostEnv, computed)
	if err != nil {
		return nil, err
	}
	prepared.ExternalIngress = externalIngress
	return prepared, nil
}

func NewClientFromResult(ctx context.Context, hostEnv *HostEnv, computed *configResult) (*Prepared, error) {
	restcfg, err := obtainRESTConfig(ctx, hostEnv, computed)
	if err != nil {
		return nil, err
	}

	// Deployment plans issue bursts of readiness, provider-log, and cleanup requests.
	// client-go's 5 QPS default serializes these even against an idle API server.
	restcfg.QPS = 50
	restcfg.Burst = 100

	clientset, err := k8s.NewForConfig(restcfg)
	if err != nil {
		return nil, err
	}

	c := &Prepared{
		Clientset:  clientset,
		RESTConfig: restcfg,
		HostEnv:    hostEnv,
	}

	if computed != nil {
		c.Configuration = computed.ClusterConfiguration
		c.ClientConfig = computed.ClientConfig
	}

	return c, nil
}

func MakeGroupVersionBasedClientAndConfig(ctx context.Context, original *rest.Config, gv schema.GroupVersion) (*rest.Config, rest.Interface, error) {
	config := copyAndSetDefaults(*original, gv)
	client, err := rest.RESTClientFor(config)
	return config, client, err
}

func MakeGroupVersionBasedClient(ctx context.Context, original *rest.Config, gv schema.GroupVersion) (rest.Interface, error) {
	_, cli, err := MakeGroupVersionBasedClientAndConfig(ctx, original, gv)
	return cli, err
}

func copyAndSetDefaults(config rest.Config, gv schema.GroupVersion) *rest.Config {
	config.GroupVersion = &gv
	if gv.Group == "" {
		config.APIPath = "/api"
	} else {
		config.APIPath = "/apis"
	}
	config.NegotiatedSerializer = scheme.Codecs.WithoutConversion()

	if config.UserAgent == "" {
		config.UserAgent = rest.DefaultKubernetesUserAgent()
	}

	return &config
}

func CheckGetHostEnv(cfg cfg.Configuration) (*HostEnv, error) {
	hostEnv, ok := hostEnvConfigType.CheckGet(cfg)
	if !ok {
		return nil, fnerrors.UsageError("Try running one `ns prepare local` or `ns prepare eks`", "%s: no kubernetes configuration available", cfg.EnvKey())
	}
	return hostEnv, nil
}

func CheckGetExternalIngress(cfg cfg.Configuration) (*ExternalIngress, error) {
	ext, ok := externalIngressConfigType.CheckGet(cfg)
	if !ok {
		return nil, nil
	}
	if strings.TrimSpace(ext.ServiceNamespace) == "" || strings.TrimSpace(ext.ServiceName) == "" {
		return nil, fnerrors.BadInputError("%s: external ingress requires both service_namespace and service_name", cfg.EnvKey())
	}
	return ext, nil
}

func IsInclusterClient(c *k8s.Clientset) bool {
	config, err := rest.InClusterConfig()
	if err != nil {
		return false
	}

	url, err := url.Parse(config.Host)
	if err != nil {
		return false
	}

	// TODO is there a cleaner way?
	return url.Host == c.RESTClient().Get().URL().Host
}
