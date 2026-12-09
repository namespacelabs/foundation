// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package protos_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"namespacelabs.dev/foundation/internal/codegen/protos"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/pkggraph"
)

func TestParseAtLocationSharesDescriptors(t *testing.T) {
	root, external := t.TempDir(), t.TempDir()
	dependency := `syntax = "proto3";
package fixture;
message Dependency {
  // A useful field comment.
  string value = 1;
}`
	if !assert.NoError(t, os.WriteFile(filepath.Join(external, "dep.proto"), []byte(dependency), 0600)) {
		return
	}
	if !assert.NoError(t, os.WriteFile(filepath.Join(root, "main.proto"), []byte(`syntax = "proto3";
package fixture;
import "external/dep.proto";
message Main { Dependency dependency = 1; }`), 0600)) {
		return
	}
	loc := pkggraph.NewModule(&schema.Workspace{ModuleName: "fixture"}, &schema.Workspace_LoadedFrom{AbsPath: root}, "").RootLocation()
	pool := &protos.DescriptorPool{}
	local, err := (protos.ParseOpts{Descriptors: pool}).ParseAtLocation(os.DirFS(external), loc, []string{"dep.proto"})
	if !assert.NoError(t, err) {
		return
	}
	localSnapshot := proto.Clone(local)
	opts := protos.ParseOpts{
		Descriptors: pool,
		KnownModules: []struct {
			ModuleName string
			FS         fs.FS
		}{{ModuleName: "external", FS: os.DirFS(external)}},
	}
	var wg sync.WaitGroup
	results := make([]*protos.FileDescriptorSetAndDeps, 8)
	errs := make([]error, len(results))
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = opts.ParseAtLocation(os.DirFS(root), loc, []string{"main.proto"})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if !assert.NoError(t, err) {
			return
		}
	}
	for _, result := range results {
		assert.Same(t, results[0].File[0], result.File[0])
		assert.Same(t, results[0].Dependency[0], result.Dependency[0])
		_, md, err := protos.LoadMessageByName(result, "fixture.Dependency")
		if !assert.NoError(t, err) {
			return
		}
		field := md.Fields().ByName("value")
		if !assert.NotNil(t, field) {
			return
		}
		assert.Equal(t, protoreflect.StringKind, field.Kind())
		assert.Equal(t, "A useful field comment.", strings.TrimSpace(md.ParentFile().SourceLocations().ByDescriptor(field).LeadingComments))
		assert.Equal(t, "external/dep.proto", md.ParentFile().Path())
	}
	assert.True(t, proto.Equal(local, localSnapshot), "import rewriting must not change previously shared descriptors")
	previous := proto.Clone(results[0])
	changedSource := strings.ReplaceAll(strings.ReplaceAll(dependency, "string value", "int64 count"), "A useful field comment.", "Changed comment.")
	if !assert.NoError(t, os.WriteFile(filepath.Join(external, "dep.proto"), []byte(changedSource), 0600)) {
		return
	}
	changed, err := opts.ParseAtLocation(os.DirFS(root), loc, []string{"main.proto"})
	if !assert.NoError(t, err) {
		return
	}
	_, md, err := protos.LoadMessageByName(changed, "fixture.Dependency")
	if !assert.NoError(t, err) {
		return
	}
	field := md.Fields().ByName("count")
	if !assert.NotNil(t, field) {
		return
	}
	assert.Equal(t, protoreflect.Int64Kind, field.Kind())
	assert.Equal(t, "Changed comment.", strings.TrimSpace(md.ParentFile().SourceLocations().ByDescriptor(field).LeadingComments))
	assert.True(t, proto.Equal(results[0], previous), "editing an import must not change earlier parse results")
}
