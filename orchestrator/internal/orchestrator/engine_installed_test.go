package orchestrator

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"
)

// phaseEngine runs reconciles of cluster lab whose phases only record that
// they ran. The cluster is installed when its kubeconfig Secret is in objs.
func phaseEngine(objs ...runtime.Object) (*Engine, *kubefake.Clientset, *[]crd.ClusterPhase) {
	cs := kubefake.NewSimpleClientset(objs...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nestedClusterGVR: "NestedClusterList", testVMGVR: "VirtualMachineList"})
	client := &k8s.Client{Clientset: cs, DynamicClient: dyn}
	ran := &[]crd.ClusterPhase{}
	e := &Engine{
		client: client, logger: logging.New(), steps: NewStepExecutor(client, logging.New()),
		running: map[string]*reconcileRun{}, deleting: map[string]bool{},
		executeFn: func(_ context.Context, _ *crd.NestedCluster, p crd.ClusterPhase) error {
			*ran = append(*ran, p)
			return nil
		},
	}
	return e, cs, ran
}

func labAt(phase crd.ClusterPhase) *crd.NestedCluster {
	nc := &crd.NestedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "lab", Namespace: "oct-shift-on-shift-virt", Finalizers: []string{cleanupFinalizer}},
		Spec:       crd.NestedClusterSpec{ClusterName: "lab", Namespace: labNs},
	}
	nc.Status.Phase = phase
	return nc
}

// status.phase patched to GenerateISO or MountISO on an installed cluster:
// both did nothing, but the engine then ran PowerOn, ConfigureNodes and the
// install waits against the live cluster. It now skips every install phase
// and goes on at PostInstall, the first phase with work on a live cluster,
// up to Ready. A cluster that is not installed runs the install as before.
func TestInstallPhaseRerunOnInstalledClusterGoesOnAtPostInstall(t *testing.T) {
	afterInstall := []crd.ClusterPhase{crd.PhasePostInstall, crd.PhasePublishRoutes,
		crd.PhaseConfigureStorage, crd.PhaseConfigureVirtualization, crd.PhaseReady}
	for _, start := range []crd.ClusterPhase{crd.PhaseGenerateISO, crd.PhaseMountISO} {
		e, _, ran := phaseEngine(kubeconfig(isoSnapCreated))
		nc := labAt(start)
		e.reconcile(context.Background(), nc)
		if !reflect.DeepEqual(*ran, afterInstall) {
			t.Errorf("installed, from %s: ran %v, want %v", start, *ran, afterInstall)
		}
		if nc.Status.Phase != crd.PhaseReady {
			t.Errorf("installed, from %s: ended at %s (%s), want Ready", start, nc.Status.Phase, nc.Status.Message)
		}
	}

	e, _, ran := phaseEngine()
	e.reconcile(context.Background(), labAt(crd.PhaseMountISO))
	var want []crd.ClusterPhase
	for i, p := range crd.PhaseOrder {
		if p == crd.PhaseMountISO {
			want = crd.PhaseOrder[i:]
		}
	}
	if !reflect.DeepEqual(*ran, want) {
		t.Errorf("not installed, from MountISO: ran %v, want %v", *ran, want)
	}
}

// Whether the cluster is installed must be known before an install phase
// runs: an unreadable kubeconfig Secret fails the phase and runs nothing.
func TestInstallPhaseSkipFailsClosed(t *testing.T) {
	quickInstalledCheck(t)
	e, cs, ran := phaseEngine()
	cs.PrependReactor("get", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(context.DeadlineExceeded)
	})
	nc := labAt(crd.PhaseMountISO)
	e.reconcile(context.Background(), nc)
	if len(*ran) != 0 {
		t.Errorf("ran %v, want nothing", *ran)
	}
	if nc.Status.Phase != crd.PhaseFailed || !strings.Contains(nc.Status.Message, "Phase MountISO failed: checking whether the cluster is installed") {
		t.Errorf("got %s: %s", nc.Status.Phase, nc.Status.Message)
	}
}

// quickInstalledCheck shortens clusterInstalled's retries for one test.
func quickInstalledCheck(t *testing.T) {
	old := installedCheckBackoff
	installedCheckBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: 3}
	t.Cleanup(func() { installedCheckBackoff = old })
}

// The installed check runs before six install phases; a failed read is
// retried for about 30 seconds (it was 0.3 s) before it fails the phase.
func TestInstalledCheckRetriesAboutThirtySeconds(t *testing.T) {
	b, total := installedCheckBackoff, time.Duration(0)
	for b.Steps > 1 {
		total += b.Step()
	}
	if total < 25*time.Second || total > 40*time.Second {
		t.Errorf("retries for %v, want about 30s", total)
	}
}

// A master patched to an install, post-install or day-2 phase stays a
// master: nothing runs and it returns to phase Master, by which the API
// finds masters and keeps one with clones from being deleted. The master
// phases still run (here RefreshMaster, which fails on this bare fixture).
func TestMasterRefusesOtherPhases(t *testing.T) {
	for _, p := range []crd.ClusterPhase{crd.PhaseMountISO, crd.PhasePostInstall, crd.PhaseEnableStorage} {
		e, _, ran := phaseEngine(kubeconfig(isoSnapCreated))
		nc := labAt(p)
		nc.Status.Master = &crd.MasterStatus{}
		e.reconcile(context.Background(), nc)
		if len(*ran) != 0 || nc.Status.Phase != crd.PhaseMaster {
			t.Errorf("master patched to %s: ran %v, ended at %s (%s); want nothing run and Master", p, *ran, nc.Status.Phase, nc.Status.Message)
		}
	}
	e, _, _ := phaseEngine()
	nc := labAt(crd.PhaseRefreshMaster)
	nc.Status.Master = &crd.MasterStatus{}
	e.reconcile(context.Background(), nc)
	if !strings.Contains(nc.Status.Message, "Refresh master failed") {
		t.Errorf("RefreshMaster must still run on a master: %s: %s", nc.Status.Phase, nc.Status.Message)
	}
}
