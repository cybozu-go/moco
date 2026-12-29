package cmd

import (
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// normalizeNamespaces trims the namespaces given by --watch-namespaces,
// drops the empty ones and duplicates, and sorts them.
func normalizeNamespaces(namespaces []string) []string {
	var result []string
	for _, ns := range namespaces {
		ns = strings.TrimSpace(ns)
		if ns != "" && !slices.Contains(result, ns) {
			result = append(result, ns)
		}
	}
	slices.Sort(result)
	return result
}

// cacheOptions returns the cache options of the manager.
//
// When watchNamespaces is empty, the cache covers all namespaces.
// Otherwise, it covers only the given namespaces and systemNamespace,
// the namespace of moco-controller, where MOCO keeps the controller
// copies of the cluster secrets and certificates.
func cacheOptions(watchNamespaces []string, systemNamespace string) cache.Options {
	if len(watchNamespaces) == 0 {
		return cache.Options{}
	}
	namespaces := map[string]cache.Config{systemNamespace: {}}
	for _, ns := range watchNamespaces {
		namespaces[ns] = cache.Config{}
	}
	return cache.Options{DefaultNamespaces: namespaces}
}
