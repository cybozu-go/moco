package controllers

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestRequestsForCertificate(t *testing.T) {
	testCases := []struct {
		name            string
		watchNamespaces []string
		certNamespace   string
		certName        string
		want            []reconcile.Request
	}{
		{
			name:          "all namespaces",
			certNamespace: "moco-system",
			certName:      "moco-agent-app1.mysql",
			want:          []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "app1", Name: "mysql"}}},
		},
		{
			name:          "not in the system namespace",
			certNamespace: "app1",
			certName:      "moco-agent-app1.mysql",
		},
		{
			name:          "not an agent certificate",
			certNamespace: "moco-system",
			certName:      "other",
		},
		{
			name:            "watched namespace",
			watchNamespaces: []string{"app1", "app2"},
			certNamespace:   "moco-system",
			certName:        "moco-agent-app2.mysql",
			want:            []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "app2", Name: "mysql"}}},
		},
		{
			name:            "system namespace",
			watchNamespaces: []string{"app1"},
			certNamespace:   "moco-system",
			certName:        "moco-agent-moco-system.mysql",
			want:            []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "moco-system", Name: "mysql"}}},
		},
		{
			name:            "namespace not watched",
			watchNamespaces: []string{"app1"},
			certNamespace:   "moco-system",
			certName:        "moco-agent-app3.mysql",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &MySQLClusterReconciler{SystemNamespace: "moco-system", WatchNamespaces: tc.watchNamespaces}
			cert := certificateObj.DeepCopy()
			cert.SetNamespace(tc.certNamespace)
			cert.SetName(tc.certName)
			got := r.requestsForCertificate(context.Background(), cert)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("requestsForCertificate() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
