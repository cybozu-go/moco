package cmd

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

func TestNormalizeNamespaces(t *testing.T) {
	testCases := []struct {
		name  string
		input []string
		want  []string
	}{
		{name: "nil", input: nil, want: nil},
		{name: "only empty values", input: []string{"", " "}, want: nil},
		{name: "trim, dedupe and sort", input: []string{" app2", "app1", "", "app2 "}, want: []string{"app1", "app2"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, normalizeNamespaces(tc.input)); diff != "" {
				t.Errorf("normalizeNamespaces() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCacheOptions(t *testing.T) {
	testCases := []struct {
		name            string
		watchNamespaces []string
		want            map[string]cache.Config
	}{
		{
			name:            "all namespaces",
			watchNamespaces: nil,
			want:            nil,
		},
		{
			name:            "some namespaces",
			watchNamespaces: []string{"app1", "app2"},
			want: map[string]cache.Config{
				"app1":        {},
				"app2":        {},
				"moco-system": {},
			},
		},
		{
			name:            "system namespace listed",
			watchNamespaces: []string{"app1", "moco-system"},
			want: map[string]cache.Config{
				"app1":        {},
				"moco-system": {},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := cacheOptions(tc.watchNamespaces, "moco-system")
			if diff := cmp.Diff(tc.want, got.DefaultNamespaces); diff != "" {
				t.Errorf("DefaultNamespaces mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
