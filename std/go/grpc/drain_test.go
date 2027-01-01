// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package grpc

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestNamedShutdownFuncs(t *testing.T) {
	originalFuncs, originalStarted := shutdownFuncs, shutdown.started
	shutdownFuncs, shutdown.started = map[string]func(){}, false
	t.Cleanup(func() { shutdownFuncs, shutdown.started = originalFuncs, originalStarted })

	var first, second, late int
	SetNamedShutdownFunc("first", func() { first++ })
	SetNamedShutdownFunc("second", func() { second++ })
	funcs := BeginShutdown()
	SetNamedShutdownFunc("late", func() { late++ })
	if first != 0 || second != 0 || late != 1 {
		t.Fatal("only late registrations should run immediately")
	}
	for _, f := range funcs {
		f()
	}
	if first != 1 || second != 1 || late != 1 || len(BeginShutdown()) != 0 {
		t.Fatal("shutdown callbacks must run exactly once")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("accepted duplicate shutdown callback")
		}
	}()
	SetNamedShutdownFunc("first", func() {})
}

func TestLameduckRegistrationConcurrentWithStart(t *testing.T) {
	lameduck.mu.Lock()
	originalFuncs := LameduckFuncsByName
	originalStarted := lameduck.started
	LameduckFuncsByName = map[string]func(){}
	lameduck.started = false
	lameduck.mu.Unlock()

	t.Cleanup(func() {
		lameduck.mu.Lock()
		LameduckFuncsByName = originalFuncs
		lameduck.started = originalStarted
		lameduck.mu.Unlock()
	})

	var calls atomic.Int32
	start := make(chan struct{})
	var funcs map[string]func()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		SetNamedLameduckFunc("test", func() { calls.Add(1) })
	}()
	go func() {
		defer wg.Done()
		<-start
		funcs = BeginLameduck()
	}()

	close(start)
	wg.Wait()

	for _, f := range funcs {
		f()
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected lameduck function to run once, got %d", got)
	}
}
