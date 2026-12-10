// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package auth

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"namespacelabs.dev/foundation/internal/auth"
	tokencmd "namespacelabs.dev/foundation/internal/cli/cmd/token"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
)

func NewExchangeOIDCTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "exchange-oidc-token",
		Short: "Generate a Namespace token from an OIDC token.",
		Args:  cobra.NoArgs,
	}

	token := cmd.Flags().String("token", "", "The OIDC token to use for authentication.")
	tokenFile := cmd.Flags().String("token_file", "", "Write token to this file in JSON format")
	tenantId := cmd.Flags().String("tenant_id", "", "What tenant to authenticate.")
	duration := fncobra.Duration(cmd.Flags(), "duration", 0, "How long the exchanged Namespace token should last (maximum 24h).")
	grants := cmd.Flags().StringArray("grant", nil, `Restrict token permissions to a subset of the trust's permissions (repeatable JSON). Format: {"resource_type":"...","resource_id":"...","actions":["..."]}. If omitted, preserves the trust's permissions or tenant defaults.`)

	return fncobra.Cmd(cmd).Do(func(ctx context.Context) error {
		if *token == "" {
			return fnerrors.Newf("--token is required")
		}

		if *tenantId == "" {
			return fnerrors.Newf("--tenant_id is required")
		}

		permissions, err := tokencmd.ParseGrants(*grants)
		if err != nil {
			return err
		}

		res, err := fnapi.ExchangeOIDCToken(ctx, *tenantId, *token, *duration, permissions)
		if err != nil {
			return err
		}

		if *tokenFile != "" {
			if err := tokencmd.WriteTokenToFile(*tokenFile, res.TenantToken); err != nil {
				return fnerrors.InvocationError("token", "failed to write token to file: %w", err)
			}
			fmt.Fprintf(console.Stdout(ctx), "Token written to %s\n", *tokenFile)
			return nil
		}

		if res.Tenant != nil {
			printLoginInfo(ctx, res.Tenant)
		}

		return auth.StoreTenantToken(res.TenantToken)
	})
}
