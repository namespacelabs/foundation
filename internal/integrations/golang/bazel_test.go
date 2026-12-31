// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package golang

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	specs "github.com/opencontainers/image-spec/specs-go/v1"
	"gotest.tools/assert"
	"namespacelabs.dev/foundation/internal/compute"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/pkggraph"
	"namespacelabs.dev/foundation/std/tasks"
)

func TestBazelBinaryLayerSharing(t *testing.T) {
	ctx := tasks.WithSink(t.Context(), tasks.NullSink())
	output := func(contents string) compute.Computable[string] {
		path := filepath.Join(t.TempDir(), "tool")
		assert.NilError(t, os.WriteFile(path, []byte(contents), 0755))
		return compute.Inline(tasks.Action("output"), func(context.Context) (string, error) { return path, nil })
	}
	first, second := output("first"), output("second")
	bin := GoBinary{BinaryName: "tool"}
	assert.NilError(t, compute.Do(ctx, func(ctx context.Context) error {
		layers, err := compute.GetValue(ctx, compute.Collect(tasks.Action("layers"),
			bazelBinaryLayer(bin, "//:tool", first).Layer(),
			bazelBinaryLayer(bin, "//:tool", first).Layer(),
			bazelBinaryLayer(GoBinary{BinaryName: "alias"}, "//:tool", first).Layer(),
			bazelBinaryLayer(bin, "//:tool", second).Layer()))
		if err != nil {
			return err
		}
		assert.Check(t, layers[0].Value == layers[1].Value, "packaged the same output twice")
		for i, want := range []struct{ name, contents string }{{"tool", "first"}, {"tool", "first"}, {"alias", "first"}, {"tool", "second"}} {
			r, err := layers[i].Value.Uncompressed()
			if err != nil {
				return err
			}
			defer r.Close()
			tr := tar.NewReader(r)
			h, err := tr.Next()
			if err != nil {
				return err
			}
			assert.Check(t, h.Name == want.name)
			data, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			assert.Check(t, string(data) == want.contents)
		}
		return nil
	}))
}

func TestBazelTarget(t *testing.T) {
	target, err := bazelTarget(GoBinary{BazelPackagePath: "global/server/iam"})
	if err != nil {
		t.Fatal(err)
	}
	if target != "//global/server/iam:iam" {
		t.Fatalf("target = %q", target)
	}

	target, err = bazelTarget(GoBinary{BazelPackagePath: ".", GoModule: "example.com/acme/tool"})
	if err != nil {
		t.Fatal(err)
	}
	if target != "//:tool" {
		t.Fatalf("root target = %q", target)
	}
}

func TestRulesGoPlatform(t *testing.T) {
	label, err := rulesGoPlatform(specs.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if label != "@rules_go//go/toolchain:linux_amd64" {
		t.Fatalf("label = %q", label)
	}

	if _, err := rulesGoPlatform(specs.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}); err == nil {
		t.Fatal("expected variant to be rejected")
	}
}

func TestGoModuleVersion(t *testing.T) {
	mod := pkggraph.NewModule(&schema.Workspace{ModuleName: "example.com/acme"}, nil, "0123456789ab")
	assert.Equal(t, "0123456789ab", goModuleVersion(mod, "example.com/acme"))
	assert.Equal(t, goModuleVersion(mod, "example.com/acme/nested"), "")
}
