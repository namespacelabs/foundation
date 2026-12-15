// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kubeclient

import (
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
)

func TestTailscaleProxyConfigDoesNotPromptForCredentials(t *testing.T) {
	cfg := MakeApiConfig(&StaticConfig{
		EndpointAddress: "https://kubernetes.example.ts.net",
		Authentication:  StaticConfig_TAILSCALE_PROXY,
	})

	// An interactive config reads a username from the prompt when the user
	// entry carries no credential.
	prompt := strings.NewReader("prompted\nprompted\n")
	restcfg, err := clientcmd.NewInteractiveClientConfig(*cfg, cfg.CurrentContext, nil, prompt, nil).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}

	if restcfg.Host != "https://kubernetes.example.ts.net" {
		t.Errorf("unexpected host %q", restcfg.Host)
	}

	if restcfg.Username != "" || restcfg.BearerToken == "" {
		t.Errorf("expected a bearer token and no username, got username=%q token=%q", restcfg.Username, restcfg.BearerToken)
	}
}

func TestCertificateConfigCarriesNoToken(t *testing.T) {
	cfg := MakeApiConfig(&StaticConfig{
		EndpointAddress:       "https://kubernetes.example.com",
		ClientCertificateData: []byte("cert"),
		ClientKeyData:         []byte("key"),
	})

	if token := cfg.AuthInfos[cfg.CurrentContext].Token; token != "" {
		t.Errorf("unexpected token %q", token)
	}
}
