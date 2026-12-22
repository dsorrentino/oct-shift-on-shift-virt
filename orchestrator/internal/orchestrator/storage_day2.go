package orchestrator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// EnableStorage runs a day-2 request (phase EnableStorage, set by the API on a
// Ready cluster): the storage step, then, when virtualization was requested,
// the svm/vmx CPU flag on every node VM with a rolling restart, then the
// virtualization step. Like at install, each part is non-fatal: the outcome is
// in StorageReady / VirtualizationReady and the cluster returns to Ready.
// Safe to repeat (an orchestrator restart resumes the phase from the start):
// the steps are idempotent and nodes that already have the flag are skipped.
func (s *StepExecutor) EnableStorage(ctx context.Context, nc *crd.NestedCluster) error {
	if !nc.ConditionTrue(crd.ConditionStorageReady) {
		s.setProgress(ctx, nc, "Configuring nested storage")
	}
	if err := s.configureStorage(ctx, nc); err != nil {
		return err
	}
	if !nc.Spec.Virtualization.Enabled {
		return nil
	}
	// configureVirtualization skips (with a reason) when storage is not ready;
	// don't restart the nodes for nothing.
	if c := meta.FindStatusCondition(nc.Status.Conditions, conditionStorageReady); c != nil && c.Status == metav1.ConditionTrue {
		if err := s.enableNestedVirtCPU(ctx, nc); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("virtualization").
				Error("rolling restart for hardware virtualization failed (cluster still healthy)", "error", err.Error())
			setCondition(nc, conditionVirtualizationReady, metav1.ConditionFalse, "NodeRestartFailed", err.Error())
			s.updateCRStatus(ctx, nc)
			return nil
		}
	}
	if c := meta.FindStatusCondition(nc.Status.Conditions, conditionStorageReady); c != nil && c.Status == metav1.ConditionTrue {
		s.setProgress(ctx, nc, "Installing "+virtProduct(nc)+" in the nested cluster")
	}
	return s.configureVirtualization(ctx, nc)
}

// nodeVMs returns the cluster's node VMs (not the bastion), workers and infra
// first and masters last, each group by name, so the control plane restarts
// after the nodes that carry the workloads.
func nodeVMs(vms []unstructured.Unstructured) []unstructured.Unstructured {
	rank := map[string]int{"worker": 0, "infra": 1, "master": 2}
	var out []unstructured.Unstructured
	for _, vm := range vms {
		if _, ok := rank[vm.GetLabels()["oct-shift-on-shift-virt/role"]]; ok {
			out = append(out, vm)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank[out[i].GetLabels()["oct-shift-on-shift-virt/role"]], rank[out[j].GetLabels()["oct-shift-on-shift-virt/role"]]
		if ri != rj {
			return ri < rj
		}
		return out[i].GetName() < out[j].GetName()
	})
	return out
}

// enableNestedVirtCPU gives every node VM the svm/vmx CPU flag that new
// clusters get when virtualization is chosen at install (k8s.vmCPU), so the
// nested nodes get /dev/kvm. The flag only takes effect at a VM start, so the
// nodes are restarted: one at a time by default (drain in the nested cluster,
// stop and start the VM, wait for a new boot ID and Ready, uncordon, wait for
// etcd and kube-apiserver to settle), or all together with
// RestartSimultaneous or a single node.
//
// Whether a node still needs its restart is decided from its running
// instance (VMI), not from the VM template: the flag is written to the
// template before the restart, so after a failure or an orchestrator restart
// the template alone would claim a node is done while it still runs without
// /dev/kvm. A retry therefore restarts exactly the nodes whose VMI lacks the
// flag, and starts (without draining) node VMs left stopped by a failed
// stop/start; nodes already restarted are never restarted twice.
func (s *StepExecutor) enableNestedVirtCPU(ctx context.Context, nc *crd.NestedCluster) error {
	cluster, ns := nc.Spec.ClusterName, nc.Spec.Namespace
	vms, err := s.client.ListVMs(ctx, ns, cluster)
	if err != nil {
		return err
	}
	var nodes []string
	for _, vm := range nodeVMs(vms) {
		nodes = append(nodes, vm.GetName())
	}
	if err := s.ensureStorageScripts(ctx, nc); err != nil {
		return err
	}
	r := &clusterRestarter{s: s, ctx: ctx, nc: nc, goal: goalNestedVirt}
	simultaneous := nc.Spec.NodeCount() == 1 || nc.RestartModeOf() == crd.RestartSimultaneous
	return restartNodes(nodes, simultaneous, r, goalNestedVirt,
		func(msg string) { s.setProgress(ctx, nc, msg) },
		s.logger.WithCluster(cluster).WithComponent("virtualization"))
}

// restartGoal is why the node VMs are restarted: a change to the VM template
// that only takes effect when the VM starts again. The texts go into progress
// messages, logs and errors.
type restartGoal struct {
	purpose string // "enable hardware virtualization": "Restarting node 1 of 3 (m0) to <purpose>"
	prepare string // what Prepare does: "<prepare> VM m0: <error>"
	done    string // a node that is done runs "<done>"
}

var (
	goalNestedVirt = restartGoal{
		purpose: "enable hardware virtualization",
		prepare: "adding the svm/vmx CPU flag to",
		done:    "with hardware virtualization",
	}
	goalEjectISO = restartGoal{
		purpose: "eject the agent ISO",
		prepare: "removing the agent ISO from",
		done:    "without the agent ISO",
	}
)

// nodeState is a node VM's running instance as the restart sees it. Running
// means a VMI exists (false when the VM is stopped); Done means that instance
// already has what the restart is for, which only changes at a VM start.
type nodeState struct {
	Running bool
	Done    bool
}

// nodeRestarter is what the restart needs from the host cluster (an interface
// so the retry behaviour can be tested without KubeVirt).
type nodeRestarter interface {
	// State reports the node VM's running instance.
	State(node string) (nodeState, error)
	// Prepare makes the template change the restart is for (idempotent).
	Prepare(node string) error
	// Power stops or starts the VM and waits for it.
	Power(node string, on bool) error
	// Job runs roll-node.sh in the given mode and returns its output.
	Job(node, mode string, env ...corev1.EnvVar) (string, error)
}

type infoLogger interface {
	Info(msg string, keysAndValues ...interface{})
}

// noBootID stands for "any boot ID" when a node's VM is not running (its node
// is down, so whatever boots next is new).
const noBootID = "none"

// restartNodes restarts every node VM whose running instance is not done yet
// (see nodeState), after Prepare wrote the template change: one at a time
// (drain in the nested cluster, stop, start, wait for a new boot ID and
// Ready, uncordon, let etcd and kube-apiserver settle) or all together.
// Decided from the running instances, so a retry after any failure restarts
// exactly the nodes still not done, and never a node twice.
func restartNodes(nodes []string, simultaneous bool, r nodeRestarter, goal restartGoal, progress func(string), log infoLogger) error {
	type pending struct {
		name    string
		running bool // false: VM stopped (a failed earlier stop/start)
	}
	var todo []pending
	for _, n := range nodes {
		st, err := r.State(n)
		if err != nil {
			return err
		}
		if st.Running && st.Done {
			continue
		}
		todo = append(todo, pending{name: n, running: st.Running})
	}
	// Every run ends by uncordoning the nodes a restart cordoned (marked at
	// drain time; nodes cordoned by someone else stay cordoned). This covers a
	// node whose VM already restarted with the flag when the orchestrator was
	// interrupted before the ready step uncordoned it: on resume that node is
	// done (skipped above), but still cordoned.
	finish := func() error {
		if _, err := r.Job("", "uncordonmarked", corev1.EnvVar{Name: "API_WAIT", Value: "2400"}); err != nil {
			return fmt.Errorf("uncordoning nodes left cordoned by an interrupted restart: %w", err)
		}
		return nil
	}
	if len(todo) == 0 {
		log.Info("every node VM already runs " + goal.done + "; no restart needed")
		return finish()
	}

	if simultaneous {
		progress(fmt.Sprintf("Restarting all %d node(s) at once to %s", len(todo), goal.purpose))
		for _, p := range todo {
			if err := r.Prepare(p.name); err != nil {
				return fmt.Errorf("%s VM %s: %w", goal.prepare, p.name, err)
			}
		}
		// Start VMs left stopped by an earlier failure first: with them down
		// the nested API may be unreachable (a single node, or no etcd
		// quorum), and nothing below must depend on it before they run.
		pairs := map[string]string{}
		var running []pending
		for _, p := range todo {
			if p.running {
				running = append(running, p)
				continue
			}
			if err := r.Power(p.name, true); err != nil {
				return fmt.Errorf("starting VM %s: %w (it is stopped; a retry starts it)", p.name, err)
			}
			pairs[p.name] = noBootID
		}
		if len(running) > 0 {
			out, err := r.Job("", "bootids", corev1.EnvVar{Name: "API_WAIT", Value: "2400"})
			if err != nil {
				return fmt.Errorf("reading the nodes' boot IDs: %w", err)
			}
			boots := bootIDs(out)
			for _, p := range running {
				if pairs[p.name] = boots[p.name]; pairs[p.name] == "" {
					return fmt.Errorf("node %s: could not read its boot ID", p.name)
				}
			}
			for _, p := range running {
				if err := r.Power(p.name, false); err != nil {
					return fmt.Errorf("stopping VM %s: %w (a retry restarts the nodes not yet running %s)", p.name, err, goal.done)
				}
			}
			for _, p := range running {
				if err := r.Power(p.name, true); err != nil {
					return fmt.Errorf("starting VM %s: %w (it is stopped; a retry starts it)", p.name, err)
				}
			}
		}
		var list []string
		for _, p := range todo {
			list = append(list, p.name+"="+pairs[p.name])
		}
		if _, err := r.Job("", "allready", corev1.EnvVar{Name: "BOOT_IDS", Value: strings.Join(list, " ")},
			corev1.EnvVar{Name: "API_WAIT", Value: "2400"}); err != nil {
			return fmt.Errorf("after restarting all nodes: %w", err)
		}
		log.Info("all nodes restarted "+goal.done, "nodes", len(todo))
		return finish()
	}

	for i, p := range todo {
		node := p.name
		progress(fmt.Sprintf("Restarting node %d of %d (%s) to %s", i+1, len(todo), node, goal.purpose))
		left := len(todo) - i
		// After the drain the node is cordoned: every failure from there on
		// uncordons it, and says so if that fails too.
		failCordoned := func(err error) error {
			if _, uerr := r.Job(node, "uncordon"); uerr != nil {
				return fmt.Errorf("node %s: %w; it is still cordoned (uncordon failed: %v); %d node(s) not restarted", node, err, uerr, left)
			}
			return fmt.Errorf("node %s: %w (node uncordoned; %d node(s) not restarted)", node, err, left)
		}
		if err := r.Prepare(node); err != nil {
			return fmt.Errorf("%s VM %s: %w", goal.prepare, node, err)
		}
		boot := noBootID
		if p.running {
			out, err := r.Job(node, "drain")
			if err != nil {
				return failCordoned(err)
			}
			if boot = keyValue(out, "BOOTID"); boot == "" {
				return failCordoned(fmt.Errorf("could not read its boot ID"))
			}
			if err := r.Power(node, false); err != nil {
				return failCordoned(fmt.Errorf("stopping its VM: %w", err))
			}
		}
		if err := r.Power(node, true); err != nil {
			return failCordoned(fmt.Errorf("starting its VM: %w (the VM is stopped; a retry starts it)", err))
		}
		if _, err := r.Job(node, "ready", corev1.EnvVar{Name: "BOOT_ID", Value: boot}, corev1.EnvVar{Name: "API_WAIT", Value: "2400"}); err != nil {
			return failCordoned(fmt.Errorf("after its restart: %w", err))
		}
		log.Info("node restarted "+goal.done, "node", node, "done", i+1, "of", len(todo))
	}
	return finish()
}

// clusterRestarter implements nodeRestarter against the host cluster.
type clusterRestarter struct {
	s    *StepExecutor
	ctx  context.Context
	nc   *crd.NestedCluster
	goal restartGoal
}

func (c *clusterRestarter) State(node string) (nodeState, error) {
	if c.goal == goalEjectISO {
		st, err := c.s.client.ISOState(c.ctx, c.nc.Spec.Namespace, node)
		return nodeState{Running: st.Running, Done: !st.VMIHasISO}, err
	}
	st, err := c.s.client.NestedVirtState(c.ctx, c.nc.Spec.Namespace, node)
	return nodeState{Running: st.Running, Done: st.HasFlag}, err
}
func (c *clusterRestarter) Prepare(node string) error {
	if c.goal == goalEjectISO {
		return c.s.client.RemoveISOFromVM(c.ctx, c.nc.Spec.Namespace, node)
	}
	return c.s.client.EnableNestedVirtCPU(c.ctx, c.nc.Spec.Namespace, node)
}
func (c *clusterRestarter) Power(node string, on bool) error {
	return c.s.client.SetVMPower(c.ctx, c.nc.Spec.Namespace, node, on, 10*time.Minute)
}
func (c *clusterRestarter) Job(node, mode string, extra ...corev1.EnvVar) (string, error) {
	env := append([]corev1.EnvVar{{Name: "NODE", Value: node}, {Name: "MODE", Value: mode}}, extra...)
	return c.s.runStorageJob(c.ctx, c.nc, c.nc.Spec.ClusterName+"-roll-node", "roll-node.sh", env, 75*time.Minute)
}

// bootIDs parses "BOOTID <node> <id>" lines.
func bootIDs(logs string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(logs, "\n") {
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == "BOOTID" {
			out[f[1]] = f[2]
		}
	}
	return out
}

// setProgress updates the status message while the phase runs.
func (s *StepExecutor) setProgress(ctx context.Context, nc *crd.NestedCluster, msg string) {
	nc.Status.Message = msg
	s.updateCRStatus(ctx, nc)
}

// keyValue returns the value of the last "KEY=value" line in logs.
func keyValue(logs, key string) string {
	v := ""
	for _, l := range strings.Split(logs, "\n") {
		if strings.HasPrefix(l, key+"=") {
			v = strings.TrimSpace(strings.TrimPrefix(l, key+"="))
		}
	}
	return v
}

// enableStorageSummary is the Ready message after a day-2 request.
func enableStorageSummary(nc *crd.NestedCluster) string {
	part := func(t, name string) string {
		c := meta.FindStatusCondition(nc.Status.Conditions, t)
		switch {
		case c == nil:
			return name + " not configured"
		case c.Status == metav1.ConditionTrue:
			return name + " ready"
		default:
			return name + " failed: " + c.Message
		}
	}
	msg := "Ready; " + part(conditionStorageReady, "nested storage")
	if nc.Spec.Virtualization.Enabled {
		msg += "; " + part(conditionVirtualizationReady, virtProduct(nc))
	}
	return msg
}
