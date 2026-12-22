package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
)

// Install PodDisruptionBudget (k8s.InstallPDB).
//
// The node VMs boot from the agent ISO, a ReadWriteOnce volume, so they are
// not live-migratable while it is attached: evictionStrategy
// LiveMigrateIfPossible then behaves like None, and every eviction (a node
// drain, a descheduler such as KubeVirtRelieveAndMigrate) restarts the VM.
// A restart mid-install breaks it: a bootstrap host restarted mid-bootstrap,
// masters restarted mid-disk-write. Evicted phase Jobs (backoffLimit 1) fail
// their phase too. So from CreateVMs until the ISO is gone from every running
// node VM, a PodDisruptionBudget that allows no eviction covers every pod
// labelled for the cluster.
//
// Lifecycle:
//   - ensured before every install phase from CreateVMs on, so an
//     orchestrator restart, a retry after Failed, or a deleted PDB gets it
//     back;
//   - PostInstall removes the ISO from the templates and restarts the node
//     VMs (rolling, like the day-2 virtualization restart), so the running
//     instances drop it;
//   - deleted only after every node VM's template and running instance are
//     verified free of the ISO, before the cluster is marked Ready. If a node
//     still holds it, the PDB stays and the Ready message says so;
//   - deleted before the cluster is marked Failed (a failed install must not
//     block drains), and by teardown.
//
// Blocking drains during an install is intended: whoever drains a host and
// sees this PDB has to coordinate with whoever is deploying the cluster.

// installPDBPhase reports whether the install PDB must be in place while
// phase runs: the install order (not a clone, whose disks come from
// snapshots without an ISO), from CreateVMs on.
func installPDBPhase(nc *crd.NestedCluster, phase crd.ClusterPhase) bool {
	if nc.IsClone() {
		return false
	}
	from := -1
	for i, p := range crd.PhaseOrder {
		if p == crd.PhaseCreateVMs {
			from = i
		}
		if p == phase {
			return from >= 0
		}
	}
	return false
}

func (s *StepExecutor) ensureInstallPDB(ctx context.Context, nc *crd.NestedCluster) error {
	return s.client.EnsureInstallPDB(ctx, nc.Spec.Namespace, nc.Spec.ClusterName)
}

// deleteInstallPDB is the best-effort removal for failure and teardown.
func (s *StepExecutor) deleteInstallPDB(ctx context.Context, nc *crd.NestedCluster) {
	if nc.Spec.Namespace == "" || nc.Spec.ClusterName == "" {
		return
	}
	if err := s.client.DeleteInstallPDB(ctx, nc.Spec.Namespace, nc.Spec.ClusterName); err != nil {
		s.logger.WithCluster(nc.Spec.ClusterName).Error("could not delete the install PodDisruptionBudget", "error", err.Error())
	}
}

// isoStater reads where a node VM still has the agent ISO (an interface for tests).
type isoStater interface {
	ISOState(ctx context.Context, namespace, name string) (k8s.ISOAttachment, error)
}

// nodesHoldingISO returns the node VMs whose template or running instance
// still has the agent ISO. A read error counts as holding it (fail closed:
// the PDB stays rather than leave a VM exposed).
func nodesHoldingISO(ctx context.Context, c isoStater, namespace string, nodes []string) []string {
	var held []string
	for _, n := range nodes {
		st, err := c.ISOState(ctx, namespace, n)
		switch {
		case err != nil:
			held = append(held, n+" (unknown: "+err.Error()+")")
		case st.TemplateHasISO:
			held = append(held, n+" (VM template)")
		case st.VMIHasISO:
			held = append(held, n+" (running instance; restart the VM)")
		}
	}
	return held
}

func (s *StepExecutor) nodeVMNames(ctx context.Context, nc *crd.NestedCluster) ([]string, error) {
	vms, err := s.client.ListVMs(ctx, nc.Spec.Namespace, nc.Spec.ClusterName)
	if err != nil {
		return nil, err
	}
	var nodes []string
	for _, vm := range nodeVMs(vms) {
		nodes = append(nodes, vm.GetName())
	}
	return nodes, nil
}

// releaseInstallPDB deletes the install PDB once the ISO is gone from every
// node VM. It returns "" when the PDB is gone, else why it was kept.
func (s *StepExecutor) releaseInstallPDB(ctx context.Context, nc *crd.NestedCluster) string {
	log := s.logger.WithCluster(nc.Spec.ClusterName)
	pdb := k8s.InstallPDBName(nc.Spec.ClusterName)
	nodes, err := s.nodeVMNames(ctx, nc)
	if err != nil {
		log.Error("install PodDisruptionBudget kept: cannot list the node VMs", "error", err.Error())
		return fmt.Sprintf("PodDisruptionBudget %s kept (cannot list the node VMs: %v)", pdb, err)
	}
	if held := nodesHoldingISO(ctx, s.client, nc.Spec.Namespace, nodes); len(held) > 0 {
		log.Error("install PodDisruptionBudget kept: the agent ISO is still attached", "nodes", strings.Join(held, ", "))
		return fmt.Sprintf("PodDisruptionBudget %s kept: the agent ISO is still attached to %s; re-run PostInstall to restart them",
			pdb, strings.Join(held, ", "))
	}
	if err := s.client.DeleteInstallPDB(ctx, nc.Spec.Namespace, nc.Spec.ClusterName); err != nil {
		log.Error("install PodDisruptionBudget kept: delete failed", "error", err.Error())
		return fmt.Sprintf("PodDisruptionBudget %s kept (delete failed: %v)", pdb, err)
	}
	log.Info("agent ISO ejected from every node VM; install PodDisruptionBudget deleted", "pdb", pdb)
	return ""
}

// ejectISOFromRunningVMs restarts the node VMs whose running instance still
// has the agent ISO (PostInstall already removed it from the templates), so
// they boot without it and become live-migratable. Same restart as the day-2
// virtualization one: one node at a time with a drain in the nested cluster
// (all together for a single node or with the simultaneous restart mode),
// decided per node from the running instance, so a retry restarts only the
// nodes still holding the ISO.
func (s *StepExecutor) ejectISOFromRunningVMs(ctx context.Context, nc *crd.NestedCluster) error {
	nodes, err := s.nodeVMNames(ctx, nc)
	if err != nil {
		return err
	}
	if err := s.ensureStorageScripts(ctx, nc); err != nil {
		return err
	}
	r := &clusterRestarter{s: s, ctx: ctx, nc: nc, goal: goalEjectISO}
	simultaneous := nc.Spec.NodeCount() == 1 || nc.RestartModeOf() == crd.RestartSimultaneous
	return restartNodes(nodes, simultaneous, r, goalEjectISO,
		func(msg string) { s.setProgress(ctx, nc, msg) },
		s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("post-install"))
}
