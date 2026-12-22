package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"testing"

	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
)

// labVM is a node VM of cluster lab; withISO puts the agent ISO on its
// template. labVMI is its running instance.
func labVM(name, role string, withISO bool) *unstructured.Unstructured {
	vols := []interface{}{map[string]interface{}{"name": "rootdisk"}}
	if withISO {
		vols = append(vols, map[string]interface{}{"name": "iso"})
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]interface{}{"name": name, "namespace": labNs, "labels": map[string]interface{}{
			"oct-shift-on-shift-virt/cluster": "lab", "oct-shift-on-shift-virt/role": role}},
		"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{"volumes": vols}}},
	}}
}

func labVMI(name string, withISO bool) *unstructured.Unstructured {
	vols := []interface{}{map[string]interface{}{"name": "rootdisk"}}
	status := []interface{}{map[string]interface{}{"name": "rootdisk"}}
	if withISO {
		vols = append(vols, map[string]interface{}{"name": "iso"})
		status = append(status, map[string]interface{}{"name": "iso"})
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]interface{}{"name": name, "namespace": labNs},
		"spec":     map[string]interface{}{"volumes": vols},
		"status":   map[string]interface{}{"volumeStatus": status},
	}}
}

func addDyn(t *testing.T, e *Engine, objs ...*unstructured.Unstructured) {
	t.Helper()
	tr := e.client.DynamicClient.(*dynamicfake.FakeDynamicClient).Tracker()
	for _, o := range objs {
		if err := tr.Add(o); err != nil {
			t.Fatal(err)
		}
	}
}

func installPDB(cs *kubefake.Clientset) (*policyv1.PodDisruptionBudget, error) {
	return cs.PolicyV1().PodDisruptionBudgets(labNs).Get(context.Background(), "lab-install-no-evict", metav1.GetOptions{})
}

func TestInstallPDBPhase(t *testing.T) {
	nc := labAt(crd.PhaseEmpty)
	for _, p := range crd.PhaseOrder {
		want := p != crd.PhaseCreateNamespace && p != crd.PhaseCreateNetwork && p != crd.PhaseCreateSecrets
		if got := installPDBPhase(nc, p); got != want {
			t.Errorf("%s: %v, want %v", p, got, want)
		}
	}
	for _, p := range []crd.ClusterPhase{crd.PhaseEnableStorage, crd.PhaseMakeMaster, crd.PhaseCloneVMs, crd.PhaseFailed} {
		if installPDBPhase(nc, p) {
			t.Errorf("%s: not an install phase, want false", p)
		}
	}
	clone := labAt(crd.PhaseEmpty)
	clone.Spec.Source = &crd.ClusterSource{Master: "gold"}
	for _, p := range crd.ClonePhaseOrder {
		if installPDBPhase(clone, p) {
			t.Errorf("clone, %s: a clone has no ISO, want false", p)
		}
	}
}

// A full install: the PDB is in place for every phase from CreateVMs on,
// absent before, and deleted at the end once no node VM (template and running
// instance) has the ISO; the cluster is Ready without a caveat.
func TestInstallPDBLifecycle(t *testing.T) {
	e, cs, _ := phaseEngine()
	addDyn(t, e, labVM("lab-master-0", "master", false), labVMI("lab-master-0", false),
		labVM("lab-master-1", "master", false), labVMI("lab-master-1", false),
		labVM("lab-bastion", "bastion", false)) // not a node VM
	present := map[crd.ClusterPhase]bool{}
	e.executeFn = func(_ context.Context, _ *crd.NestedCluster, p crd.ClusterPhase) error {
		pdb, err := installPDB(cs)
		present[p] = err == nil
		if err == nil && (pdb.Spec.MaxUnavailable != nil || pdb.Spec.MinAvailable == nil ||
			pdb.Spec.MinAvailable.IntValue() != k8s.InstallPDBMinAvailable ||
			*pdb.Spec.UnhealthyPodEvictionPolicy != policyv1.IfHealthyBudget ||
			pdb.Spec.Selector.MatchLabels["oct-shift-on-shift-virt/cluster"] != "lab" ||
			!strings.Contains(pdb.Annotations[k8s.InstallPDBAnnotation], "ask whoever is deploying")) {
			t.Errorf("%s: unexpected PDB %+v", p, pdb)
		}
		return nil
	}
	nc := labAt(crd.PhaseEmpty)
	nc.Spec.OCPVersion = "4.22"
	nc.Status.Phase = crd.PhaseCreateNamespace // past the new-cluster checks
	e.reconcile(context.Background(), nc)
	for _, p := range crd.PhaseOrder {
		if present[p] != installPDBPhase(nc, p) {
			t.Errorf("%s: PDB present=%v, want %v", p, present[p], !present[p])
		}
	}
	if nc.Status.Phase != crd.PhaseReady || nc.Status.Message != "Cluster is ready" {
		t.Errorf("ended %s: %q, want Ready without caveat", nc.Status.Phase, nc.Status.Message)
	}
	if _, err := installPDB(cs); !apierrors.IsNotFound(err) {
		t.Errorf("PDB after Ready: err=%v, want NotFound", err)
	}
}

// The race the PDB exists for: the template no longer has the ISO, but the
// running instance still does (no restart happened). The PDB stays and the
// Ready message names the node.
func TestInstallPDBKeptWhileRunningInstanceHoldsISO(t *testing.T) {
	for name, objs := range map[string][]*unstructured.Unstructured{
		"vmi still has the ISO":      {labVM("lab-master-0", "master", false), labVMI("lab-master-0", true)},
		"template still has the ISO": {labVM("lab-master-0", "master", true)},
	} {
		t.Run(name, func(t *testing.T) {
			e, cs, _ := phaseEngine()
			addDyn(t, e, objs...)
			nc := labAt(crd.PhaseConfigureVirtualization)
			e.reconcile(context.Background(), nc)
			if nc.Status.Phase != crd.PhaseReady || !strings.Contains(nc.Status.Message, "lab-install-no-evict kept") ||
				!strings.Contains(nc.Status.Message, "lab-master-0") {
				t.Errorf("got %s: %q", nc.Status.Phase, nc.Status.Message)
			}
			if _, err := installPDB(cs); err != nil {
				t.Errorf("PDB must stay: %v", err)
			}
		})
	}
}

// A stopped node VM (no instance) whose template is clean starts without the
// ISO: it does not keep the PDB.
func TestInstallPDBStoppedVMCountsAsEjected(t *testing.T) {
	e, cs, _ := phaseEngine()
	addDyn(t, e, labVM("lab-master-0", "master", false))
	nc := labAt(crd.PhaseReady)
	e.reconcile(context.Background(), nc)
	if _, err := installPDB(cs); !apierrors.IsNotFound(err) || nc.Status.Message != "Cluster is ready" {
		t.Errorf("err=%v message=%q", err, nc.Status.Message)
	}
}

// A failed install deletes the PDB (a Failed cluster can sit for days); a
// retry from the failed phase creates it again.
func TestInstallPDBDeletedOnFailureAndBackOnRetry(t *testing.T) {
	e, cs, _ := phaseEngine()
	addDyn(t, e, labVM("lab-master-0", "master", true), labVMI("lab-master-0", true))
	e.executeFn = func(_ context.Context, _ *crd.NestedCluster, p crd.ClusterPhase) error {
		if p == crd.PhaseWaitInstall {
			return fmt.Errorf("injected")
		}
		return nil
	}
	nc := labAt(crd.PhaseCreateVMs)
	e.reconcile(context.Background(), nc)
	if nc.Status.Phase != crd.PhaseFailed {
		t.Fatalf("got %s: %s", nc.Status.Phase, nc.Status.Message)
	}
	if _, err := installPDB(cs); !apierrors.IsNotFound(err) {
		t.Errorf("PDB after Failed: err=%v, want NotFound", err)
	}
	var seen bool
	e.executeFn = func(_ context.Context, _ *crd.NestedCluster, p crd.ClusterPhase) error {
		if p == crd.PhaseWaitInstall {
			_, err := installPDB(cs)
			seen = err == nil
		}
		return nil
	}
	nc.Status.Phase = crd.PhaseWaitInstall
	e.reconcile(context.Background(), nc)
	if !seen {
		t.Error("retry: PDB not in place while WaitInstall ran")
	}
}

// Someone loosened or replaced the PDB mid-install: the next phase restores it.
// A same-named PDB that is not the cluster's is never touched.
func TestEnsureInstallPDBRestoresAndRefusesForeign(t *testing.T) {
	ctx := context.Background()
	loose := k8s.InstallPDB(labNs, "lab")
	one := intstr.FromInt32(1)
	loose.Spec.MinAvailable = nil
	loose.Spec.MaxUnavailable = &one // and a maxUnavailable budget does not hold for VMI pods
	cs := kubefake.NewSimpleClientset(loose)
	c := &k8s.Client{Clientset: cs}
	if err := c.EnsureInstallPDB(ctx, labNs, "lab"); err != nil {
		t.Fatal(err)
	}
	got, _ := installPDB(cs)
	if got.Spec.MaxUnavailable != nil || got.Spec.MinAvailable.IntValue() != k8s.InstallPDBMinAvailable {
		t.Errorf("spec %+v, want restored to minAvailable %d", got.Spec, k8s.InstallPDBMinAvailable)
	}

	foreign := k8s.InstallPDB(labNs, "lab")
	foreign.Labels = map[string]string{"app": "other"}
	cs = kubefake.NewSimpleClientset(foreign)
	c = &k8s.Client{Clientset: cs}
	if err := c.EnsureInstallPDB(ctx, labNs, "lab"); err == nil || !strings.Contains(err.Error(), "not this cluster's") {
		t.Errorf("ensure over a foreign PDB: %v", err)
	}
	if err := c.DeleteInstallPDB(ctx, labNs, "lab"); err != nil {
		t.Fatal(err)
	}
	if _, err := installPDB(cs); err != nil {
		t.Errorf("foreign PDB deleted: %v", err)
	}
}

type fakeISOStater map[string]interface{}

func (f fakeISOStater) ISOState(_ context.Context, _, name string) (k8s.ISOAttachment, error) {
	switch v := f[name].(type) {
	case error:
		return k8s.ISOAttachment{}, v
	case k8s.ISOAttachment:
		return v, nil
	}
	return k8s.ISOAttachment{}, nil
}

// An unreadable node counts as holding the ISO (fail closed: keep the PDB).
func TestNodesHoldingISOFailsClosed(t *testing.T) {
	f := fakeISOStater{
		"a": k8s.ISOAttachment{Running: true},
		"b": fmt.Errorf("boom"),
		"c": k8s.ISOAttachment{Running: true, VMIHasISO: true},
		"d": k8s.ISOAttachment{TemplateHasISO: true},
	}
	got := strings.Join(nodesHoldingISO(context.Background(), f, labNs, []string{"a", "b", "c", "d"}), "|")
	if got != "b (unknown: boom)|c (running instance; restart the VM)|d (VM template)" {
		t.Errorf("got %q", got)
	}
}

// The ISO restart reuses the virtualization restart: Prepare removes the ISO
// from the template, a node is done once its instance runs without it, and a
// retry after a failure restarts only the nodes still holding it.
func TestEjectISORestartRetry(t *testing.T) {
	f := newFakeCluster("m0", "m1", "m2") // vmiFlag false = instance still has the ISO
	f.failOn = "ready:m1"
	var msgs []string
	run := func() error {
		return restartNodes([]string{"m0", "m1", "m2"}, false, f, goalEjectISO,
			func(m string) { msgs = append(msgs, m) }, nopLog{})
	}
	if err := run(); err == nil {
		t.Fatal("expected the injected failure")
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if f.starts["m0"] != 1 || f.starts["m1"] != 1 || f.starts["m2"] != 1 {
		t.Errorf("starts %v, want one per node", f.starts)
	}
	if len(msgs) == 0 || !strings.HasSuffix(msgs[0], "to eject the agent ISO") {
		t.Errorf("progress %q", msgs)
	}
}
