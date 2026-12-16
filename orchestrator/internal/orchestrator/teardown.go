package orchestrator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"
)

// Teardown order for the cluster namespace and its cUDN:
//
//  1. stop the workloads in the namespace (VMs, VMIs, Jobs, Deployments,
//     DataVolumes) and delete the remaining pods;
//  2. wait until no pod is left in the namespace;
//  3. delete the namespace and wait until it is gone;
//  4. only then delete the cUDN.
//
// Why: OVN-Kubernetes keeps the default-network IPs of primary-UDN pods in
// the nftables set "inet ovn-kubernetes udn-pod-default-ips-v4" on every
// node and drops host traffic to them. When the cUDN and the namespace were
// deleted in the same second while pods were still terminating, the IPs of
// those pods were never removed from the set (OCPBUGS-153526). Once regular
// pods reused the addresses, the host could not reach them (kube-apiserver to
// openshift-apiserver/oauth, console login, upgrades) until ovnkube-node was
// restarted. This is a mitigation, not the fix: the pods' IPs must be
// released by OVN-Kubernetes while their network still exists, so the
// network goes last.

var (
	// namespaceDrainTimeout bounds the wait for pods to leave the namespace.
	// virt-launcher pods get the VMI's grace period (KubeVirt default 180 s)
	// plus 15 s; the rest is margin for hotplug and importer pods.
	namespaceDrainTimeout = 6 * time.Minute
	drainPollInterval     = 5 * time.Second
	drainLogInterval      = 30 * time.Second
)

var teardownDeployGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

// clusterSelector selects the objects labelled for this cluster.
func clusterSelector(nc *crd.NestedCluster) string {
	return k8s.ClusterLabel + "=" + nc.Spec.ClusterName
}

// drainClusterNamespace stops what runs in the cluster namespace and waits
// until its pods are gone. In a namespace this cluster created (owned)
// everything is stopped and every pod counts. In a namespace it did not
// create, only objects labelled for this cluster are touched and waited for:
// other pods there are not ours to delete.
//
// It returns an error, naming what is left, when the pods are still there
// after the timeout. The caller must then keep the namespace and the cUDN.
func (s *StepExecutor) drainClusterNamespace(ctx context.Context, nc *crd.NestedCluster, owned bool, log *logging.Logger) error {
	ns := nc.Spec.Namespace
	selector := ""
	if !owned {
		selector = clusterSelector(nc)
	}
	s.stopNamespaceWorkloads(ctx, ns, selector, log)
	return s.waitNamespacePodsGone(ctx, nc, ns, selector, namespaceDrainTimeout, log)
}

// stopNamespaceWorkloads deletes every pod owner in ns (filtered by selector
// when it is not empty), owners first so nothing recreates the pods. Failures
// are logged, not returned: the pod wait that follows is the real gate.
func (s *StepExecutor) stopNamespaceWorkloads(ctx context.Context, ns, selector string, log *logging.Logger) {
	bg := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{PropagationPolicy: &bg}
	list := metav1.ListOptions{LabelSelector: selector}

	// VMs first (a VM with runStrategy Always restarts its launcher pod),
	// then any VMI left without a VM, then the controllers that create pods.
	for _, gvr := range []schema.GroupVersionResource{expressVMGVR, expressVMIGVR, teardownDeployGVR, expressDVGVR} {
		items, err := s.client.DynamicClient.Resource(gvr).Namespace(ns).List(ctx, list)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				log.Info("teardown: could not list "+gvr.Resource+" (continuing)", "namespace", ns, "error", err.Error())
			}
			continue
		}
		for _, item := range items.Items {
			if item.GetDeletionTimestamp() != nil {
				continue
			}
			if err := s.client.DynamicClient.Resource(gvr).Namespace(ns).Delete(ctx, item.GetName(), opts); err != nil && !apierrors.IsNotFound(err) {
				log.Info("teardown: could not delete "+gvr.Resource+" (continuing)", "name", item.GetName(), "error", err.Error())
			}
		}
	}

	jobs, err := s.client.Clientset.BatchV1().Jobs(ns).List(ctx, list)
	if err != nil {
		log.Info("teardown: could not list jobs (continuing)", "namespace", ns, "error", err.Error())
	} else {
		for _, j := range jobs.Items {
			if j.DeletionTimestamp != nil {
				continue
			}
			if err := s.client.Clientset.BatchV1().Jobs(ns).Delete(ctx, j.Name, opts); err != nil && !apierrors.IsNotFound(err) {
				log.Info("teardown: could not delete job (continuing)", "name", j.Name, "error", err.Error())
			}
		}
	}

	s.deleteLivePods(ctx, ns, selector, log)
}

// deleteLivePods deletes the pods in ns that are not already terminating.
// Run again on every poll: a controller deleted in the background (or CDI)
// can create one more pod before it goes.
func (s *StepExecutor) deleteLivePods(ctx context.Context, ns, selector string, log *logging.Logger) {
	pods, err := s.client.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		log.Info("teardown: could not list pods (continuing)", "namespace", ns, "error", err.Error())
		return
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		if err := s.client.Clientset.CoreV1().Pods(ns).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			log.Info("teardown: could not delete pod (continuing)", "pod", p.Name, "error", err.Error())
		}
	}
}

// waitNamespacePodsGone polls until no pod (matching selector) is left in ns.
// Pods are never force-deleted: a pod object that disappears before its
// sandbox is torn down is exactly what leaves stale state behind.
func (s *StepExecutor) waitNamespacePodsGone(ctx context.Context, nc *crd.NestedCluster, ns, selector string, timeout time.Duration, log *logging.Logger) error {
	start := time.Now()
	deadline := start.Add(timeout)
	var lastLog time.Time
	announced := false
	for {
		pods, err := s.client.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("listing pods in %s before deleting its network: %w", ns, err)
		}
		if len(pods.Items) == 0 {
			if announced {
				log.Info("teardown: all pods in the cluster namespace are gone", "namespace", ns,
					"waited", time.Since(start).Round(time.Second).String())
			}
			return nil
		}
		names := podNames(pods.Items)
		if !announced {
			announced = true
			nc.Status.Message = fmt.Sprintf("Deleting: waiting for %d pod(s) in namespace %s to stop before the namespace and its network are deleted", len(names), ns)
			s.updateCRStatus(ctx, nc)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d pod(s) still in namespace %s after %v (%s); the namespace and its ClusterUserDefinedNetwork are kept "+
				"so OVN-Kubernetes can release the pods' addresses (OCPBUGS-153526); teardown is retried automatically",
				len(names), ns, timeout, summarizeNames(names, 5))
		}
		if time.Since(lastLog) >= drainLogInterval {
			lastLog = time.Now()
			log.Info("teardown: waiting for pods in the cluster namespace to stop", "namespace", ns,
				"remaining", len(names), "pods", summarizeNames(names, 5))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(drainPollInterval):
		}
		s.deleteLivePods(ctx, ns, selector, log)
	}
}

// namespaceHasPods reports whether any pod is left in ns (an unknown answer
// counts as yes).
func (s *StepExecutor) namespaceHasPods(ctx context.Context, ns string) (bool, error) {
	pods, err := s.client.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{Limit: 1})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	return len(pods.Items) > 0, nil
}

func podNames(pods []corev1.Pod) []string {
	out := make([]string, 0, len(pods))
	for _, p := range pods {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

func summarizeNames(names []string, max int) string {
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:max], ", ") + fmt.Sprintf(" and %d more", len(names)-max)
}
