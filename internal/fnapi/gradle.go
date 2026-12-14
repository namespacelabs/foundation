// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package fnapi

import (
	"context"

	"connectrpc.com/connect"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/proto/namespace/cloud/integrations/gradle/v1beta/gradlev1betaconnect"
)

func NewGradleCacheServiceClient(ctx context.Context) (gradlev1betaconnect.GradleCacheServiceClient, error) {
	tok, err := FetchToken(ctx)
	if err != nil {
		return nil, err
	}

	return NewGradleCacheServiceClientWithToken(tok), nil
}

func NewGradleCacheServiceClientWithToken(tok api.TokenSource) gradlev1betaconnect.GradleCacheServiceClient {
	return gradlev1betaconnect.NewGradleCacheServiceClient(
		newAuthenticatedHTTPClient(tok),
		GlobalEndpoint(),
		connect.WithInterceptors(newNamespaceHeadersInterceptor()),
	)
}
