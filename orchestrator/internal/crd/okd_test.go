package crd

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// OKD quick clusters need no pull secret (the orchestrator uses OKD's
// placeholder) and carry the distribution into the spec.
func TestBuildQuickSpecOKD(t *testing.T) {
	pool := &IPPool{Name: "lab", Spec: IPPoolSpec{NADName: "default/vlan-a", PrefixLength: 24, Gateway: "192.0.2.1",
		Addresses: []string{"192.0.2.10-192.0.2.13"}}}
	free := FreePoolAddresses(pool, nil)
	lab := LabSettings{BaseDomain: "example.test", OCPVersion: "5.0", Distribution: "OKD", IPPool: "lab"}
	s, problems := BuildQuickSpec("okd-1", lab, false, pool, free, nil)
	if len(problems) != 0 {
		t.Fatalf("an OKD quick cluster without a pull secret must be fine: %v", problems)
	}
	if s.Distribution != "OKD" || s.Dist() != "OKD" {
		t.Fatalf("distribution not carried into the spec: %q", s.Distribution)
	}
	// OpenShift still needs one, and an OKD release name under OpenShift is refused.
	lab.Distribution, lab.OCPVersion = "", "5.0.0-okd-scos.10"
	_, problems = BuildQuickSpec("ocp-1", lab, false, pool, free, nil)
	joined := strings.Join(problems, "; ")
	for _, want := range []string{"no pull secret", "OKD release"} {
		if !strings.Contains(joined, want) {
			t.Errorf("problems lack %q: %s", want, joined)
		}
	}
	if s2, _ := BuildQuickSpec("ocp-2", LabSettings{BaseDomain: "example.test", OCPVersion: "4.22", IPPool: "lab"}, true, pool, free, nil); s2.Distribution != "" {
		t.Errorf("OpenShift quick clusters keep distribution empty (the default), got %q", s2.Distribution)
	}
}

// An Express clone runs what its master runs.
func TestApplyMasterKeepsDistribution(t *testing.T) {
	m := &NestedCluster{Status: NestedClusterStatus{Phase: PhaseMaster, Master: &MasterStatus{}}}
	m.Name = "golden-okd"
	m.Spec = NestedClusterSpec{ClusterName: "golden-okd", BaseDomain: "x.test", OCPVersion: "5.0", Distribution: "OKD"}
	var spec NestedClusterSpec
	if err := ApplyMaster(&spec, m); err != nil {
		t.Fatal(err)
	}
	if spec.Distribution != "OKD" || spec.OCPVersion != "5.0" {
		t.Fatalf("clone got %q %q, want OKD 5.0", spec.Distribution, spec.OCPVersion)
	}
}

// A quick Express clone takes its master's distribution after the lab defaults
// were checked: the pull secret problem follows the clone, not the lab defaults.
func TestPullSecretProblemsFollowTheClone(t *testing.T) {
	okd := NestedClusterSpec{Distribution: "OKD"}
	if got := PullSecretProblems([]string{NoLabPullSecret, "other"}, okd, false); len(got) != 1 || got[0] != "other" {
		t.Errorf("OKD clone without a lab pull secret: %v", got)
	}
	if got := PullSecretProblems([]string{"other"}, NestedClusterSpec{}, false); len(got) != 2 || got[1] != NoLabPullSecret {
		t.Errorf("OpenShift clone of OKD lab defaults without a pull secret: %v", got)
	}
	if got := PullSecretProblems([]string{NoLabPullSecret}, NestedClusterSpec{}, true); len(got) != 0 {
		t.Errorf("with a pull secret nothing is missing: %v", got)
	}
}

func TestEnableStorageRefusalNamesTheVirtProduct(t *testing.T) {
	nc := &NestedCluster{}
	nc.Status.Phase = PhaseReady
	nc.Spec.Distribution = "OKD"
	nc.Spec.Storage.Enabled, nc.Spec.Virtualization.Enabled = true, true
	nc.Status.Conditions = []metav1.Condition{
		{Type: ConditionStorageReady, Status: metav1.ConditionTrue},
		{Type: ConditionVirtualizationReady, Status: metav1.ConditionTrue},
	}
	if got := nc.EnableStorageRefusal(EnableStorageRequest{Virtualization: true}); got != "KubeVirt (community HyperConverged) is already enabled on this cluster" {
		t.Errorf("OKD refusal = %q", got)
	}
}
