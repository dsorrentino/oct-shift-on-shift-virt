package orchestrator

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"
)

// teardownEnv is a fake host cluster holding one nested cluster "lab" in
// namespace "lab-ns", with every delete recorded in order across both clients.
type teardownEnv struct {
	s    *StepExecutor
	cs   *kubefake.Clientset
	dyn  *dynamicfake.FakeDynamicClient
	mu   sync.Mutex
	dels []string
}

func (e *teardownEnv) record(a k8stesting.Action) (bool, runtime.Object, error) {
	if d, ok := a.(k8stesting.DeleteAction); ok {
		e.mu.Lock()
		e.dels = append(e.dels, d.GetResource().Resource+"/"+d.GetName())
		e.mu.Unlock()
	}
	return false, nil, nil
}

// index returns the position of the first delete of res/name, or -1.
func (e *teardownEnv) index(item string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, d := range e.dels {
		if d == item {
			return i
		}
	}
	return -1
}

// lastOf returns the position of the last delete of any object of res.
func (e *teardownEnv) lastOf(res string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	last := -1
	for i, d := range e.dels {
		if strings.HasPrefix(d, res+"/") {
			last = i
		}
	}
	return last
}

func labPod(name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "lab-ns", Labels: labels}}
}

func labObj(apiVersion, kind, name string, labels map[string]interface{}) *unstructured.Unstructured {
	meta := map[string]interface{}{"name": name, "namespace": "lab-ns"}
	if labels != nil {
		meta["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kind, "metadata": meta}}
}

func newTeardownEnv(t *testing.T, nsOwner string, kubeObjs ...runtime.Object) *teardownEnv {
	t.Helper()
	nsLabels := map[string]string{}
	if nsOwner != "" {
		nsLabels[k8s.NamespaceOwnerLabel] = nsOwner
	}
	kubeObjs = append(kubeObjs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab-ns", Labels: nsLabels}})
	ours := map[string]interface{}{k8s.ClusterLabel: "lab"}
	cudn := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "k8s.ovn.org/v1", "kind": "ClusterUserDefinedNetwork",
		"metadata": map[string]interface{}{"name": "lab", "labels": ours},
	}}
	vsGVR := schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			testCUDNGVR: "ClusterUserDefinedNetworkList", hostRouteGVR: "RouteList",
			testVSCGVR: "VolumeSnapshotContentList", vsGVR: "VolumeSnapshotList",
			expressVMGVR: "VirtualMachineList", expressVMIGVR: "VirtualMachineInstanceList",
			expressDVGVR: "DataVolumeList", teardownDeployGVR: "DeploymentList",
			nestedClusterGVR: "NestedClusterList",
		},
		cudn,
		labObj("kubevirt.io/v1", "VirtualMachine", "lab-master-0", ours),
		labObj("kubevirt.io/v1", "VirtualMachine", "lab-bastion", nil),
		labObj("apps/v1", "Deployment", "lab-node-guard", ours),
	)
	cs := kubefake.NewSimpleClientset(kubeObjs...)
	e := &teardownEnv{cs: cs, dyn: dyn}
	cs.PrependReactor("*", "*", e.record)
	dyn.PrependReactor("*", "*", e.record)
	e.s = &StepExecutor{client: &k8s.Client{Clientset: cs, DynamicClient: dyn}, logger: logging.New()}
	return e
}

func labCluster() *crd.NestedCluster {
	return &crd.NestedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "lab", Namespace: "oct-shift-on-shift-virt"},
		Spec:       crd.NestedClusterSpec{ClusterName: "lab", Namespace: "lab-ns"},
	}
}

func fastDrain(t *testing.T, timeout time.Duration) {
	t.Helper()
	oldT, oldP := namespaceDrainTimeout, drainPollInterval
	namespaceDrainTimeout, drainPollInterval = timeout, time.Millisecond
	t.Cleanup(func() { namespaceDrainTimeout, drainPollInterval = oldT, oldP })
}

// OCPBUGS-153526 mitigation: workloads and pods go first, then the
// namespace, and the cUDN only once the namespace is gone. Deleting the cUDN
// and the namespace together, with pods still terminating, left their IPs in
// OVN-Kubernetes' udn-pod-default-ips-v4 set on every node.
func TestDeleteClusterOrderPodsNamespaceThenCUDN(t *testing.T) {
	fastDrain(t, time.Second)
	ours := map[string]string{k8s.ClusterLabel: "lab"}
	e := newTeardownEnv(t, "lab",
		labPod("virt-launcher-lab-master-0-abcde", map[string]string{"kubevirt.io": "virt-launcher"}),
		labPod("lab-configure-nodes-xyz", ours),
		labPod("hp-volume-12345", nil),
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "lab-configure-nodes", Namespace: "lab-ns", Labels: ours}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "lab-selftest", Namespace: "lab-ns"}},
	)
	if err := e.s.DeleteCluster(context.Background(), labCluster()); err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}

	nsDel := e.index("namespaces/lab-ns")
	cudnDel := e.index("clusteruserdefinednetworks/lab")
	if nsDel < 0 || cudnDel < 0 {
		t.Fatalf("namespace delete at %d, cUDN delete at %d; deletes: %v", nsDel, cudnDel, e.dels)
	}
	if cudnDel < nsDel {
		t.Errorf("cUDN deleted before the namespace: %v", e.dels)
	}
	for _, item := range []string{
		"virtualmachines/lab-master-0", "virtualmachines/lab-bastion", // unlabelled bastion too: owned namespace
		"deployments/lab-node-guard", "jobs/lab-configure-nodes", "jobs/lab-selftest",
		"pods/virt-launcher-lab-master-0-abcde", "pods/lab-configure-nodes-xyz", "pods/hp-volume-12345",
	} {
		if i := e.index(item); i < 0 || i > nsDel {
			t.Errorf("%s deleted at %d, want before the namespace (%d): %v", item, i, nsDel, e.dels)
		}
	}
	if last := e.lastOf("pods"); last > nsDel {
		t.Errorf("a pod was deleted after the namespace: %v", e.dels)
	}
	if _, err := e.dyn.Resource(testCUDNGVR).Get(context.Background(), "lab", metav1.GetOptions{}); err == nil {
		t.Error("cUDN still present")
	}
}

// A pod that does not go away within the timeout stops the teardown with an
// error naming it: the namespace and the cUDN stay, and the resync retries.
func TestDeleteClusterKeepsNamespaceAndCUDNWhilePodsRemain(t *testing.T) {
	fastDrain(t, 20*time.Millisecond)
	e := newTeardownEnv(t, "lab", labPod("virt-launcher-lab-master-0-stuck", nil))
	// The pod accepts the delete but stays (stuck in Terminating).
	e.cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})

	err := e.s.DeleteCluster(context.Background(), labCluster())
	if err == nil {
		t.Fatal("DeleteCluster succeeded with a pod still in the namespace")
	}
	for _, want := range []string{"1 pod(s) still in namespace lab-ns", "virt-launcher-lab-master-0-stuck", "OCPBUGS-153526"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if i := e.index("namespaces/lab-ns"); i >= 0 {
		t.Errorf("namespace deleted with a pod still in it: %v", e.dels)
	}
	if i := e.index("clusteruserdefinednetworks/lab"); i >= 0 {
		t.Errorf("cUDN deleted with a pod still on it: %v", e.dels)
	}
}

// A pod recreated while the teardown runs (a controller still going away,
// CDI) is deleted on a later poll and waited for too.
func TestDrainDeletesPodsRecreatedDuringTheWait(t *testing.T) {
	fastDrain(t, time.Second)
	e := newTeardownEnv(t, "lab", labPod("importer-lab-root-1", nil))
	var once sync.Once
	e.cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		once.Do(func() {
			if err := e.cs.Tracker().Add(labPod("importer-lab-root-2", nil)); err != nil {
				t.Errorf("adding recreated pod: %v", err)
			}
		})
		return false, nil, nil
	})

	if err := e.s.DeleteCluster(context.Background(), labCluster()); err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}
	if i := e.index("pods/importer-lab-root-2"); i < 0 || i > e.index("namespaces/lab-ns") {
		t.Errorf("recreated pod not deleted before the namespace: %v", e.dels)
	}
}

// In a namespace this cluster did not create, only its own labelled objects
// are stopped. Someone else's pod there is left alone, and so is the cUDN it
// still uses; without such pods the cUDN is deleted as before.
func TestDeleteClusterForeignNamespace(t *testing.T) {
	ours := map[string]string{k8s.ClusterLabel: "lab"}
	for _, tc := range []struct {
		desc        string
		foreignPod  bool
		wantCUDNDel bool
	}{
		{"foreign pod keeps the network", true, false},
		{"no foreign pod", false, true},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			fastDrain(t, time.Second)
			objs := []runtime.Object{labPod("lab-node-guard-abc", ours)}
			if tc.foreignPod {
				objs = append(objs, labPod("someone-elses-app", nil))
			}
			e := newTeardownEnv(t, "other", objs...)

			if err := e.s.DeleteCluster(context.Background(), labCluster()); err != nil {
				t.Fatalf("DeleteCluster: %v", err)
			}
			if e.index("pods/lab-node-guard-abc") < 0 {
				t.Errorf("own pod not deleted: %v", e.dels)
			}
			if e.index("pods/someone-elses-app") >= 0 || e.index("virtualmachines/lab-bastion") >= 0 {
				t.Errorf("deleted an object not labelled for this cluster: %v", e.dels)
			}
			if e.index("namespaces/lab-ns") >= 0 {
				t.Errorf("deleted a namespace this cluster did not create: %v", e.dels)
			}
			if got := e.index("clusteruserdefinednetworks/lab") >= 0; got != tc.wantCUDNDel {
				t.Errorf("cUDN deleted=%v, want %v: %v", got, tc.wantCUDNDel, e.dels)
			}
		})
	}
}

// The configure-nodes Job is deleted after its logs are read, so the lines
// worth keeping go to the orchestrator log first.
func TestConfigureNodesVerdicts(t *testing.T) {
	logs := strings.Join([]string{
		"+ ssh core@10.0.0.1 true",
		"OK 10.0.0.1: dns pinned",
		"RENDEZVOUS_IP=10.0.0.1",
		"INSTALLER_ARGS_RESULT: applied to 3/3 hosts",
		"configure-nodes: 3 node(s) configured now; stragglers owned by node-guard",
	}, "\n")
	got := configureNodesVerdicts(logs)
	want := []string{"RENDEZVOUS_IP=10.0.0.1", "INSTALLER_ARGS_RESULT: applied to 3/3 hosts"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
}
