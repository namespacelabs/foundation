// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package grpc

import (
	"maps"
	"sync"

	"namespacelabs.dev/foundation/std/go/core"
)

var (
	DrainFunc        func()
	DrainFuncsByName = map[string]func(){}

	shutdown      = hookPhase{name: "shutdown"}
	shutdownFuncs = map[string]func(){}
	lameduck      = hookPhase{name: "lameduck"}

	// LameduckFuncsByName are invoked after MarkShutdownStarted and before any
	// drain function. Their purpose is to signal to clients that the server is
	// going away (e.g. by sending HTTP/2 GOAWAY frames) without waiting for
	// in-flight work to drain. Lameduck functions should return quickly; any
	// long-running drain logic belongs in DrainFunc/DrainFuncsByName.
	LameduckFuncsByName = map[string]func(){}
)

func SetDrainFunc(f func()) {
	core.AssertNotRunning("grpc.SetDrainFunc")

	if DrainFunc != nil {
		panic("drain func was already set")
	}

	DrainFunc = f
}

func SetNamedDrainFunc(name string, f func()) {
	core.AssertNotRunning("grpc.SetDrainFunc")

	if _, ok := DrainFuncsByName[name]; ok {
		panic("drain func was already set")
	}

	DrainFuncsByName[name] = f
}

// SetNamedShutdownFunc registers a callback to stop admitting background work
// when readiness fails, before propagation. Callbacks must return promptly and
// leave listeners open. Late registrations run immediately.
func SetNamedShutdownFunc(name string, f func()) {
	shutdown.register(shutdownFuncs, name, f)
}

// BeginShutdown returns the shutdown callbacks once, before readiness propagation.
func BeginShutdown() map[string]func() {
	return shutdown.begin(shutdownFuncs)
}

// SetNamedLameduckFunc registers a lameduck function that runs after
// readiness propagation and before any drain function. Lameduck functions
// signal to clients that the server is going away (typically by triggering
// HTTP/2 GOAWAY) and should return quickly.
//
// SetNamedLameduckFunc may be called both during initialization and during
// Listen (e.g. by the foundation framework itself once the http server has
// been constructed).
func SetNamedLameduckFunc(name string, f func()) {
	lameduck.register(LameduckFuncsByName, name, f)
}

// BeginLameduck returns the lameduck callbacks once, after readiness propagation.
func BeginLameduck() map[string]func() {
	return lameduck.begin(LameduckFuncsByName)
}

type hookPhase struct {
	name    string
	mu      sync.Mutex
	started bool
}

func (p *hookPhase) register(funcs map[string]func(), name string, f func()) {
	p.mu.Lock()
	if _, ok := funcs[name]; ok {
		p.mu.Unlock()
		panic(p.name + " func was already set")
	}

	funcs[name] = f
	runNow := p.started
	p.mu.Unlock()

	// Registrations racing the snapshot either appear in it or run here.
	if runNow {
		core.ZLog.Info().Str("name", name).Msgf("running late %s func", p.name)
		f()
	}
}

func (p *hookPhase) begin(funcs map[string]func()) map[string]func() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.started {
		return nil
	}

	p.started = true
	return maps.Clone(funcs)
}
