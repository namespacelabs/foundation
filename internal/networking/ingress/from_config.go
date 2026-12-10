// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ingress

import (
	"strings"

	"golang.org/x/exp/slices"
	"namespacelabs.dev/foundation/framework/kubernetes/kubedef"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/nsingress"
	"namespacelabs.dev/foundation/internal/runtime/kubernetes/client"
)

var classes = map[string]kubedef.IngressClass{}

func RegisterIngressClass(class kubedef.IngressClass) {
	classes[class.Name()] = class
}

func Class(name string) (kubedef.IngressClass, error) {
	if class, ok := classes[name]; ok {
		return class, nil
	}

	return nil, fnerrors.BadInputError("ingress class %q is not registered", name)
}

func FromConfig(config client.Prepared) (kubedef.IngressClass, error) {
	requestedClass := ""
	if config.HostEnv != nil {
		requestedClass = config.HostEnv.IngressClass
	}
	if requestedClass == "" {
		requestedClass = "nsingress-nginx"
	}

	acceptedClasses := config.Configuration.SupportedIngressClasses
	if acceptedClasses == nil {
		acceptedClasses = []string{"nginx", "nsingress-nginx"}
	}

	if !slices.Contains(acceptedClasses, requestedClass) {
		return nil, fnerrors.BadInputError("ingress class %q is not supported by this cluster type (support: %s)", requestedClass, strings.Join(acceptedClasses, ", "))
	}

	if ext := config.ExternalIngress; ext != nil {
		if strings.TrimSpace(ext.ServiceNamespace) == "" || strings.TrimSpace(ext.ServiceName) == "" {
			return nil, fnerrors.BadInputError("external ingress requires both service_namespace and service_name")
		}
		if requestedClass != "nginx" && requestedClass != "nsingress-nginx" {
			return nil, fnerrors.BadInputError("external ingress is incompatible with ingress class %q", requestedClass)
		}
		return nsingress.ExternalIngressClass(ext.ServiceNamespace, ext.ServiceName), nil
	}

	return Class(requestedClass)
}
