// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package fnapi

import (
	"context"
	"net/http"
	"time"

	"namespacelabs.dev/integrations/nsc/login"
)

type IssueTenantTokenFromSessionRequest struct {
	SessionToken      string `json:"session_token,omitempty"`
	TokenDurationSecs int64  `json:"token_duration_secs,omitempty"`
}

type IssueTenantTokenFromSessionResponse struct {
	TenantToken string `json:"tenant_token,omitempty"`
}

type IssueSessionClientCertFromSessionRequest struct {
	PublicKeyPem string `json:"public_key_pem,omitempty"`
}

type IssueSessionClientCertFromSessionResponse struct {
	ClientCertificatePem string `json:"client_certificate_pem,omitempty"`
}

func StartLogin(ctx context.Context, tenantID string, sessionDuration time.Duration) (*login.Login, error) {
	endpoint, err := ResolveIAMEndpoint(ctx, ResolvedToken{})
	if err != nil {
		return nil, err
	}
	client := login.Client{Endpoint: endpoint, Headers: http.Header{}}
	AddNamespaceHeaders(client.Headers)
	return client.Start(ctx, tenantID, sessionDuration)
}
