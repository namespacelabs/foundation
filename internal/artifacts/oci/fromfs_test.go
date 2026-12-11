// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/foundation/internal/compute"
	"namespacelabs.dev/foundation/internal/fnfs/maketarfs"
	"namespacelabs.dev/foundation/std/tasks"
)

func TestLayerFromFSRepeatedReads(t *testing.T) {
	root := t.TempDir()
	contents := bytes.Repeat([]byte("layer contents\x00\xff"), 4097)
	if !assert.NoError(t, os.WriteFile(filepath.Join(root, "payload"), contents, 0600)) {
		return
	}
	ctx := tasks.WithSink(context.Background(), tasks.NullSink())
	assert.NoError(t, compute.Do(ctx, func(ctx context.Context) error {
		var original bytes.Buffer
		if err := maketarfs.TarFS(ctx, &original, os.DirFS(root), nil, nil); err != nil {
			return err
		}
		reference, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(original.Bytes())), nil
		})
		if err != nil {
			return err
		}
		layer, err := LayerFromFS(ctx, os.DirFS(root))
		if err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(root, "payload")); err != nil {
			return err
		}
		digest, err := layer.Digest()
		if err != nil {
			return err
		}
		diffID, err := layer.DiffID()
		if err != nil {
			return err
		}
		size, err := layer.Size()
		if err != nil {
			return err
		}
		expectedDigest, err := reference.Digest()
		if err != nil {
			return err
		}
		assert.Equal(t, expectedDigest, digest, "staging compressed bytes must preserve the layer digest")
		r, err := layer.Uncompressed()
		if err != nil {
			return err
		}
		uncompressed, err := io.ReadAll(r)
		assert.NoError(t, r.Close())
		if err != nil {
			return err
		}
		assert.Equal(t, original.Bytes(), uncompressed)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 2 {
					r, err := layer.Compressed()
					if !assert.NoError(t, err) {
						return
					}
					compressed, err := io.ReadAll(r)
					assert.NoError(t, r.Close())
					if !assert.NoError(t, err) {
						return
					}
					assert.Equal(t, size, int64(len(compressed)))
					assert.Equal(t, digest.String(), fmt.Sprintf("sha256:%x", sha256.Sum256(compressed)))
					gz, err := gzip.NewReader(bytes.NewReader(compressed))
					if !assert.NoError(t, err) {
						return
					}
					raw, err := io.ReadAll(gz)
					assert.NoError(t, gz.Close())
					if !assert.NoError(t, err) {
						return
					}
					assert.Equal(t, diffID.String(), fmt.Sprintf("sha256:%x", sha256.Sum256(raw)))
					archive := tar.NewReader(bytes.NewReader(raw))
					header, err := archive.Next()
					if !assert.NoError(t, err) {
						return
					}
					assert.Equal(t, "payload", header.Name)
					got, err := io.ReadAll(archive)
					assert.NoError(t, err)
					assert.Equal(t, contents, got)
					_, err = archive.Next()
					assert.ErrorIs(t, err, io.EOF)
				}
			})
		}
		wg.Wait()
		return nil
	}))
}
