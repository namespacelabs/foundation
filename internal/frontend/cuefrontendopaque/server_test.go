// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cuefrontendopaque

import (
	"context"
	"testing"

	"cuelang.org/go/cue/cuecontext"
	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/foundation/internal/frontend/fncue"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/pkggraph"
)

func TestExtensionStartupGracePeriod(t *testing.T) {
	for _, tt := range []struct {
		name, fields string
		want         int32
		wantErr      string
	}{
		{name: "default"},
		{name: "configured", fields: `startupGracePeriodSeconds: 60`, want: 60},
		{name: "explicit zero", fields: `startupGracePeriodSeconds: 0`},
		{name: "negative", fields: `startupGracePeriodSeconds: -1`, wantErr: "startupGracePeriodSeconds must not be negative"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mod := pkggraph.NewModule(&schema.Workspace{ModuleName: "example.com"}, &schema.Workspace_LoadedFrom{AbsPath: t.TempDir()}, "")
			partial := &fncue.Partial{
				CueV:    fncue.CueV{Val: cuecontext.New().CompileString("extension: {" + tt.fields + "}")},
				Package: fncue.CuePackage{PackageContents: &fncue.PackageContents{}},
			}
			pkg, err := NewFrontend(nil, nil).ParsePackage(context.Background(), partial, mod.MakeLocation("storage"))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			if assert.NoError(t, err) {
				assert.Equal(t, tt.want, pkg.ServerFragment.MainContainer.StartupGracePeriodSeconds)
			}
		})
	}
}

func TestExtensionFSGroupChangePolicy(t *testing.T) {
	for _, tt := range []struct {
		name, fields string
		enabled      bool
		want         schema.ServerFragment_FSGroupChangePolicy
		wantErr      string
	}{
		{name: "default"},
		{name: "always", fields: `fsGroupChangePolicy: "Always"`, enabled: true, want: schema.ServerFragment_ALWAYS},
		{name: "root mismatch", fields: `fsGroupChangePolicy: "OnRootMismatch"`, enabled: true, want: schema.ServerFragment_ON_ROOT_MISMATCH},
		{name: "requires feature", fields: `fsGroupChangePolicy: "OnRootMismatch"`, wantErr: `feature "experimental/container/fsGroupChangePolicy" is not enabled`},
		{name: "invalid policy", fields: `fsGroupChangePolicy: "OnRootMismtach"`, enabled: true, wantErr: `unsupported fsGroupChangePolicy`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workspace := &schema.Workspace{ModuleName: "example.com"}
			if tt.enabled {
				workspace.EnabledFeatures = []string{"experimental/container/fsGroupChangePolicy"}
			}
			mod := pkggraph.NewModule(workspace, &schema.Workspace_LoadedFrom{AbsPath: t.TempDir()}, "")
			partial := &fncue.Partial{
				CueV:    fncue.CueV{Val: cuecontext.New().CompileString("extension: {" + tt.fields + "}")},
				Package: fncue.CuePackage{PackageContents: &fncue.PackageContents{}},
			}
			pkg, err := NewFrontend(nil, nil).ParsePackage(context.Background(), partial, mod.MakeLocation("storage"))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			if assert.NoError(t, err) {
				assert.Equal(t, tt.want, pkg.ServerFragment.FsGroupChangePolicy)
			}
		})
	}
}

func TestServerServiceEnabledLabel(t *testing.T) {
	for _, tt := range []struct {
		name     string
		services string
		features []string
		want     map[string]string
		wantErr  string
	}{
		{
			name: "plain and enabled-label headless services",
			services: `
				"ch3": {
					ports: [{port: 9000}, {port: 8123}, {port: 9009}]
					headless: true
				}
				"ch3-ingest": {
					ports: [{port: 9000}, {port: 8123}]
					headless: true
					enabledLabel: "operations.namespace.so/ch3-ingest-enabled"
				}
			`,
			want: map[string]string{
				"ch3":        "",
				"ch3-ingest": "operations.namespace.so/ch3-ingest-enabled",
			},
		},
		{
			name: "requires headless",
			services: `
				"ch3-ingest": {
					port: 9000
					enabledLabel: "operations.namespace.so/ch3-ingest-enabled"
				}
			`,
			wantErr: "enabledLabel requires headless: true",
		},
		{
			name: "rejects internet facing ingress",
			services: `
				"ch3-ingest": {
					port: 9000
					headless: true
					ingress: true
					enabledLabel: "operations.namespace.so/ch3-ingest-enabled"
				}
			`,
			wantErr: "enabledLabel is only supported on private headless services",
		},
		{
			name:     "rejects load balancer ingress",
			features: []string{"experimental/service/loadbalancer"},
			services: `
				"ch3-ingest": {
					port: 9000
					headless: true
					ingress: "LoadBalancer"
					enabledLabel: "operations.namespace.so/ch3-ingest-enabled"
				}
			`,
			wantErr: "enabledLabel is only supported on private headless services",
		},
		{
			name: "rejects invalid kubernetes label key",
			services: `
				"ch3-ingest": {
					port: 9000
					headless: true
					enabledLabel: "not a valid label!"
				}
			`,
			wantErr: "invalid enabledLabel",
		},
		{
			name: "rejects foundation managed label",
			services: `
				"ch3-ingest": {
					port: 9000
					headless: true
					enabledLabel: "k8s.namespacelabs.dev/server-id"
				}
			`,
			wantErr: "conflicts with a Foundation-managed label",
		},
		{
			name: "rejects managed-by label",
			services: `
				"ch3-ingest": {
					port: 9000
					headless: true
					enabledLabel: "app.kubernetes.io/managed-by"
				}
			`,
			wantErr: "conflicts with a Foundation-managed label",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workspace := &schema.Workspace{ModuleName: "example.com", EnabledFeatures: tt.features}
			mod := pkggraph.NewModule(workspace, &schema.Workspace_LoadedFrom{AbsPath: t.TempDir()}, "")
			partial := &fncue.Partial{
				CueV: fncue.CueV{Val: cuecontext.New().CompileString(`server: {
					name: "ch3"
					class: "stateful"
					image: "clickhouse/clickhouse-server:latest"
					services: {` + tt.services + `}
				}`)},
				Package: fncue.CuePackage{PackageContents: &fncue.PackageContents{}},
			}
			pkg, err := NewFrontend(nil, nil).ParsePackage(context.Background(), partial, mod.MakeLocation("ch3"))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			if !assert.NoError(t, err) {
				return
			}
			got := map[string]string{}
			for _, svc := range pkg.Server.Self.Service {
				got[svc.Name] = svc.EnabledLabel
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
