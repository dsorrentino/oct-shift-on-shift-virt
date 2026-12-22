package api

import (
	"testing"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Day-2 messages name what is installed: the community KubeVirt operator on
// OKD clusters, OpenShift Virtualization otherwise.
func TestEnableStorageMessageNamesTheVirtProduct(t *testing.T) {
	for _, c := range []struct {
		dist      string
		storageOK bool
		want      string
	}{
		{"", false, "Adding nested storage and OpenShift Virtualization"},
		{"", true, "Adding OpenShift Virtualization (nested storage is already in place)"},
		{"OKD", false, "Adding nested storage and KubeVirt (community HyperConverged)"},
		{"OKD", true, "Adding KubeVirt (community HyperConverged) (nested storage is already in place)"},
	} {
		nc := &crd.NestedCluster{}
		nc.Spec.Distribution = c.dist
		if c.storageOK {
			nc.Status.Conditions = []metav1.Condition{{Type: crd.ConditionStorageReady, Status: metav1.ConditionTrue}}
		}
		if got := enableStorageMessage(nc, crd.EnableStorageRequest{Virtualization: true}); got != c.want {
			t.Errorf("distribution %q, storage ready %v: got %q, want %q", c.dist, c.storageOK, got, c.want)
		}
	}
}
