// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"testing"

	"github.com/stretchr/testify/assert"
	gradlev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/integrations/gradle/v1beta"
)

func TestGradleInitCredentials(t *testing.T) {
	setup := gradleSetup{Endpoint: "https://gradle.cache.iad.namespaceapis.com/builds", Username: "token", Password: "test-password"}
	direct, err := toGradleInitScript(setup)
	assert.NoError(t, err)
	assert.Contains(t, string(direct), setup.Password)

	setup.RunLocalProxy = &gradlev1beta.EnsureGradleCacheResponse_RunLocalProxy{}
	proxied, err := toGradleInitScript(setup)
	assert.NoError(t, err)
	assert.NotContains(t, string(proxied), setup.Password)
	for _, endpoint := range []string{
		"http://gradle.cache.iad.namespaceapis.com/builds",
		"https://gradle.cache.iad.namespaceapis.com.example.org/builds",
		"https://gradle.cache.iad.namespaceapis.com/builds/../other",
	} {
		setup.Endpoint = endpoint
		_, err := toGradleInitScript(setup)
		assert.Error(t, err, endpoint)
	}
}
