// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package api

import (
	"context"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"google.golang.org/protobuf/types/known/durationpb"
	"namespacelabs.dev/foundation/internal/auth"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	integrationsapi "namespacelabs.dev/integrations/api"
	registryapi "namespacelabs.dev/integrations/api/registry"
	registryv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/registry/v1beta"
)

const registryCredentialDuration = time.Hour

func RegistryCreds(ctx context.Context) (*authn.Basic, error) {
	token, err := fnapi.FetchToken(ctx)
	if err != nil {
		return nil, err
	}

	client, err := registryapi.NewClient(ctx, minDurationTokenSource{token: token, minDuration: registryCredentialDuration})
	if err != nil {
		return nil, fnerrors.Newf("failed to create registry client: %w", err)
	}
	defer client.Close()

	resp, err := client.ContainerRegistry.IssueRegistryCredential(ctx, &registryv1beta.IssueRegistryCredentialRequest{
		AuthType: registryv1beta.RegistryAuthType_REGISTRY_AUTH_TYPE_BASIC,
		Duration: durationpb.New(registryCredentialDuration),
	})
	if err != nil {
		return nil, fnerrors.Newf("failed to issue registry credential: %w", err)
	}

	basic := resp.GetBasicAuth()
	if basic == nil {
		return nil, fnerrors.BadDataError("registry credential is missing basic auth")
	}

	return &authn.Basic{
		Username: basic.GetUsername(),
		Password: basic.GetPassword(),
	}, nil
}

// The server caps credentials issued to non-workload callers at the caller's own expiry,
// so ask for a caller token that outlives the requested credential.
type minDurationTokenSource struct {
	token       *auth.Token
	minDuration time.Duration
}

func (s minDurationTokenSource) IssueToken(ctx context.Context, minDuration time.Duration, force bool) (string, error) {
	return s.token.IssueToken(ctx, max(minDuration, s.minDuration), force)
}

func (s minDurationTokenSource) AuthenticateRequest(ctx context.Context, minDuration time.Duration, force bool, binding integrationsapi.RequestAuthBinding) (integrationsapi.RequestAuthHeaders, error) {
	return s.token.AuthenticateRequest(ctx, max(minDuration, s.minDuration), force, binding)
}
