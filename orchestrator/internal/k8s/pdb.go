package k8s

import (
	"context"
	"fmt"

	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// InstallPDBName is the PodDisruptionBudget that keeps a cluster's pods from
// being evicted while it installs.
func InstallPDBName(cluster string) string { return cluster + "-install-no-evict" }

// InstallPDBAnnotation explains the PDB to whoever finds it blocking a drain.
const InstallPDBAnnotation = "oct-shift-on-shift-virt/why"

const installPDBWhy = "Shift-on-Shift is installing this nested cluster. Its node VMs run from the agent ISO " +
	"(a ReadWriteOnce volume), so they cannot live-migrate: an eviction (node drain, descheduler) would " +
	"restart them and break the install. This PodDisruptionBudget blocks evictions until the ISO is ejected " +
	"from every running node VM, then Shift-on-Shift deletes it. If it blocks a drain, ask whoever is " +
	"deploying this cluster."

// InstallPDBMinAvailable is more pods than a cluster namespace ever has, so
// the budget never allows a disruption. An integer minAvailable is the only
// form that works for these pods: maxUnavailable (also 0) and percentages
// make the disruption controller look up each pod's controller scale, and
// VirtualMachineInstances (virt-launcher pods) and Jobs have none, so the
// budget did not hold (seen live: a descheduler still evicted a phase Job).
const InstallPDBMinAvailable = 1000000

// InstallPDB returns the PodDisruptionBudget for a cluster: no eviction of
// any pod labelled for the cluster (node VMs, the bastion, phase Jobs),
// including pods that are not Ready (a node VM that is rebooting).
func InstallPDB(namespace, cluster string) *policyv1.PodDisruptionBudget {
	minAvailable := intstr.FromInt32(InstallPDBMinAvailable)
	ifHealthy := policyv1.IfHealthyBudget
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      InstallPDBName(cluster),
			Namespace: namespace,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   cluster,
				"oct-shift-on-shift-virt/component": "install-no-evict",
			},
			Annotations: map[string]string{InstallPDBAnnotation: installPDBWhy},
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable:               &minAvailable,
			UnhealthyPodEvictionPolicy: &ifHealthy,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
				"oct-shift-on-shift-virt/cluster": cluster,
			}},
		},
	}
}

// EnsureInstallPDB creates the cluster's install PodDisruptionBudget, or
// restores its spec if someone changed it. Safe to repeat.
func (c *Client) EnsureInstallPDB(ctx context.Context, namespace, cluster string) error {
	want := InstallPDB(namespace, cluster)
	pdbs := c.Clientset.PolicyV1().PodDisruptionBudgets(namespace)
	cur, err := pdbs.Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := pdbs.Create(ctx, want, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating PodDisruptionBudget %s/%s: %w", namespace, want.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading PodDisruptionBudget %s/%s: %w", namespace, want.Name, err)
	}
	if cur.Labels["oct-shift-on-shift-virt/cluster"] != cluster {
		return fmt.Errorf("PodDisruptionBudget %s/%s exists but is not this cluster's", namespace, want.Name)
	}
	if pdbSpecMatches(cur, want) {
		return nil
	}
	cur.Spec = want.Spec
	if _, err := pdbs.Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("restoring PodDisruptionBudget %s/%s: %w", namespace, want.Name, err)
	}
	return nil
}

func pdbSpecMatches(cur, want *policyv1.PodDisruptionBudget) bool {
	if cur.Spec.MinAvailable == nil || cur.Spec.MinAvailable.String() != want.Spec.MinAvailable.String() ||
		cur.Spec.MaxUnavailable != nil || cur.Spec.UnhealthyPodEvictionPolicy == nil ||
		*cur.Spec.UnhealthyPodEvictionPolicy != *want.Spec.UnhealthyPodEvictionPolicy ||
		cur.Spec.Selector == nil || len(cur.Spec.Selector.MatchExpressions) != 0 ||
		len(cur.Spec.Selector.MatchLabels) != len(want.Spec.Selector.MatchLabels) {
		return false
	}
	for k, v := range want.Spec.Selector.MatchLabels {
		if cur.Spec.Selector.MatchLabels[k] != v {
			return false
		}
	}
	return true
}

// DeleteInstallPDB deletes the cluster's install PodDisruptionBudget (only
// if it is the cluster's). A missing one is fine.
func (c *Client) DeleteInstallPDB(ctx context.Context, namespace, cluster string) error {
	pdbs := c.Clientset.PolicyV1().PodDisruptionBudgets(namespace)
	name := InstallPDBName(cluster)
	cur, err := pdbs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading PodDisruptionBudget %s/%s: %w", namespace, name, err)
	}
	if cur.Labels["oct-shift-on-shift-virt/cluster"] != cluster {
		return nil
	}
	err = pdbs.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &cur.UID}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting PodDisruptionBudget %s/%s: %w", namespace, name, err)
	}
	return nil
}
