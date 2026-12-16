package orchestrator

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

// sshHelperImage is a tiny image (centos stream9 + openssh-clients) used to
// SSH into nested VMs from INSIDE the cluster namespace. The orchestrator pod
// itself cannot reach cUDN overlay IPs (cross-namespace overlay traffic is
// blocked), which is why this runs as a Job in the cluster namespace.
func sshHelperImage() string {
	if v := os.Getenv("SSH_HELPER_IMAGE"); v != "" {
		return v
	}
	// Pinned and public: community installs have no pull secret, so every
	// image a phase uses must pull anonymously (a private :latest only worked
	// on clusters that happened to carry a registry secret).
	return "quay.io/openshift-community-tools/sos-ssh-helper:1.0.0"
}

// configureNodes runs after PowerOn and before WaitBootstrap. It fixes two
// facts of life on OVN-K primary user-defined networks:
//
//  1. UDN DHCP hands every VM the HOST cluster's CoreDNS IP + host search
//     domains. The UDN is isolated from the host service network, so that
//     resolver is dead on arrival — and the OCP installer's checks (and the
//     assisted-agent's domain-resolution steps) then fail forever with
//     "api-int.<zone>: no such host". We pin NM to the nested DNS pod on the
//     UDN instead. The change lands in a persisted .nmconnection which
//     coreos-installer --copy-network carries into the installed OS.
//
//  2. The assisted-agent's next-step-runner container snapshots
//     /etc/resolv.conf at creation time, so the agent must be restarted
//     after the DNS change or domain-resolution keeps using stale config.
//
// It also discovers the real rendezvous node (assisted-service :8090) from
// inside the namespace and rewrites the installer state secret when it
// differs from the IP baked into the ISO — the wait-bootstrap job polls that
// IP and hangs forever if it's wrong.
func (s *StepExecutor) configureNodes(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("configure-nodes")
	clusterNs := nc.Spec.Namespace

	var nodeIPs []string
	for _, n := range nc.Status.Nodes {
		if n.IP != "" {
			nodeIPs = append(nodeIPs, n.IP)
		}
	}
	if len(nodeIPs) == 0 {
		return fmt.Errorf("no node IPs in status — CollectIPs must have run")
	}

	dnsIP := nc.Status.DNSIPCUDN
	if dnsIP == "" && !dnsVMMode() {
		ip, err := s.client.WaitForDeploymentCUDNIP(ctx, clusterNs, nc.Spec.ClusterName+"-dns", 2*time.Minute)
		if err != nil {
			return fmt.Errorf("DNS pod cUDN IP unavailable for node configuration: %w", err)
		}
		dnsIP = ip
		nc.Status.DNSIPCUDN = ip
	}
	// HAProxy lease is the authoritative api VIP (VM->pod MCS rides the OVN
	// pipeline, unfiltered); the relay VM is a fallback front only.
	apiIP := nc.Status.APIVIPCUDN
	if apiIP == "" {
		apiIP = nc.Status.MCSRelayIP
	}
	ingressIP := nc.Status.IngressVIPCUDN
	if apiIP == "" || ingressIP == "" {
		return fmt.Errorf("HAProxy cUDN IPs not in status (DeployHAProxy/DeployDNS must run first)")
	}
	clusterDomain := nc.Spec.ClusterName + "." + nc.Spec.BaseDomain

	// anyuid for the helper job (needs root only to chmod the SSH key to the
	// 0600 ssh demands — the SA/CRB are created early, in deployHAProxy, so
	// the SCC admission cache has long caught up by the time this Job lands).
	opsSA := nc.Spec.ClusterName + "-ops"
	ownerLabels := map[string]string{"oct-shift-on-shift-virt/cluster": nc.Spec.ClusterName}
	if err := s.ensureOpsSA(ctx, nc); err != nil {
		return err
	}

	cmName := nc.Spec.ClusterName + "-configure-script"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: clusterNs,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
				"oct-shift-on-shift-virt/component": "configure-nodes",
			},
		},
		Data: map[string]string{
			"configure-nodes.sh": configureNodesScript,
			"fix-node.sh":        fixNodeScript,
			"guard-loop.sh":      guardLoopScript,
			"guard-node.sh":      guardNodeScript,
		},
	}
	if _, err := s.client.Clientset.CoreV1().ConfigMaps(clusterNs).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("creating configure-nodes configmap: %w", err)
		}
		if _, uerr := s.client.Clientset.CoreV1().ConfigMaps(clusterNs).Update(ctx, cm, metav1.UpdateOptions{}); uerr != nil {
			return fmt.Errorf("updating configure-nodes configmap: %w", uerr)
		}
	}

	sshSecretName := sshSecretNameFor(nc)

	// Nothing to do on an already-installed cluster. ConfigureNodes exists to
	// fix the discovery-time resolver and find the rendezvous node, and both
	// of those live in the agent ISO: once the masters pivot, assisted-service
	// on :8090 is gone for good. A requeue would then sit in the rendezvous
	// wait for its full 15 minutes, fail, and retry up to backoffLimit times
	// — ~90 minutes of silence on a perfectly healthy cluster. (Seen for real
	// when a status-validation bug froze a CR at PowerOn and the engine
	// replayed the phases against an installed cluster.)
	//
	// The kubeconfig Secret is the unambiguous signal: only PostInstall
	// creates it. The engine skips this phase on an installed cluster
	// (installOnlyPhase), so a re-run no longer refreshes node-guard: the
	// Deployment made during the install keeps running (its repair loop keeps
	// the resolver pinned for the life of the cluster), and to change it
	// means editing that Deployment. This check stays as a second line, and
	// still ensures node-guard if this phase is ever called directly.
	installed, err := s.clusterInstalled(ctx, nc)
	if err != nil {
		return err
	}
	if installed {
		log.Info("cluster is already installed (kubeconfig secret present); skipping node configuration and ensuring node-guard only")
		setNodeLifecycle(nc, "Disk", "Installed")
		s.updateCRStatus(ctx, nc)
		if err := s.ensureNodeGuard(ctx, nc, nodeIPs, dnsIP, apiIP, clusterDomain, sshSecretNameFor(nc)); err != nil {
			log.Error("node-guard deployment failed (continuing)", "error", err.Error())
		}
		return nil
	}

	// Preflight the private key BEFORE creating the Job. The pod mounts
	// ssh-privatekey as a required secret key, so if it is missing the pod
	// never starts: no logs, no events the engine surfaces, and the job sits
	// until ActiveDeadlineSeconds. chris-sos-odf2 burned 40 minutes that way
	// and reported only "Job was active longer than specified deadline",
	// which says nothing about the real cause. CreateSecrets now always
	// provides a key, so this should be unreachable — but a bad
	// sshPrivateKeyRef must fail in seconds with an actionable message.
	if key, kerr := s.client.GetSecretData(ctx, clusterNs, sshSecretName, "ssh-privatekey"); kerr != nil || len(key) == 0 {
		return fmt.Errorf("secret %s/%s has no usable ssh-privatekey — ConfigureNodes and node-guard SSH into the nodes from this namespace and cannot run without it "+
			"(CreateSecrets generates one automatically when spec.sshPrivateKey/sshPrivateKeyRef are unset; this cluster predates that or its sshPrivateKeyRef is broken)",
			clusterNs, sshSecretName)
	}

	jobName := nc.Spec.ClusterName + "-configure-nodes"
	backoffLimit := int32(6) // absorbs an SCC cache-lag miss or a transient pull error
	deadlineSec := int64(2400)
	// A finished pod in a primary-UDN namespace keeps its default-network IP
	// in OVN-Kubernetes' udn-pod-default-ips-v4 set until the pod object is
	// deleted (OCPBUGS-153526); host traffic to a pod that later reuses the
	// IP is dropped. A successful run is deleted below once its logs are
	// read; this TTL only bounds a failed run kept for inspection (it was
	// one week).
	ttl := int32(3600)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: clusterNs,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
				"oct-shift-on-shift-virt/component": "configure-nodes",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			ActiveDeadlineSeconds:   &deadlineSec,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: ownerLabels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: opsSA,
					Containers: []corev1.Container{{
						Name:            "configure",
						Image:           sshHelperImage(),
						ImagePullPolicy: corev1.PullAlways,
						Command:         []string{"/bin/bash", "/scripts/configure-nodes.sh"},
						Env: []corev1.EnvVar{
							{Name: "NODE_IPS", Value: strings.Join(nodeIPs, " ")},
							{Name: "DNS_IP", Value: dnsIP},
							{Name: "API_IP", Value: apiIP},
							{Name: "INGRESS_IP", Value: ingressIP},
							{Name: "CLUSTER_DOMAIN", Value: clusterDomain},
							{Name: "SSH_USER", Value: "core"},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "scripts", MountPath: "/scripts", ReadOnly: true},
							{Name: "sshkey", MountPath: "/sshkey", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "scripts", VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: cmName},
							},
						}},
						{Name: "sshkey", VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName: sshSecretName,
								Items:      []corev1.KeyToPath{{Key: "ssh-privatekey", Path: "ssh-privatekey"}},
							},
						}},
					},
				},
			},
		},
	}

	// A stale Failed job (e.g. from before sshPrivateKey was supplied) must
	// not wedge retries: delete then recreate.
	if err := s.client.DeleteJob(ctx, clusterNs, jobName); err != nil {
		return err
	}
	if err := s.client.CreateJob(ctx, job); err != nil {
		return fmt.Errorf("creating configure-nodes job: %w", err)
	}

	log.Info("running in-namespace node configuration job",
		"job", jobName, "nodes", nodeIPs, "dns", dnsIP, "api", apiIP)
	if err := s.client.WaitForJobCompletion(ctx, clusterNs, jobName, 45*time.Minute); err != nil {
		return fmt.Errorf("configure-nodes failed: %w", err)
	}

	logs, err := s.client.JobPodLogs(ctx, clusterNs, jobName)
	if err != nil {
		log.Info("could not read configure-nodes job logs", "error", err.Error())
	}
	s.applyRendezvousFindings(ctx, nc, logs, log)
	// Everything the orchestrator needs from the run is in these logs (read
	// only here; nothing reads them later): keep the verdict lines in the
	// orchestrator log, then delete the Job and its Completed pod (see the
	// TTL above). Logs that could not be read are left to the TTL.
	if err == nil {
		for _, line := range configureNodesVerdicts(logs) {
			log.Info("configure-nodes result", "line", line)
		}
		if derr := s.client.DeleteJob(ctx, clusterNs, jobName); derr != nil {
			log.Info("could not delete the finished configure-nodes job (its TTL removes it)", "error", derr.Error())
		}
	}

	// The nodes answered SSH and the assisted agents are registered, so the
	// console can stop showing them as "Pending".
	setNodeLifecycle(nc, "ISO", "Discovering")
	s.updateCRStatus(ctx, nc)

	if err := s.ensureNodeGuard(ctx, nc, nodeIPs, dnsIP, apiIP, clusterDomain, sshSecretName); err != nil {
		// Non-fatal: the guard repairs post-pivot regressions (DNS revert,
		// bootstrap kubeconfig pointing at localhost:6443). Losing it is
		// painful but not install-fatal; the one-shot fixes above landed.
		log.Error("node-guard deployment failed (continuing)", "error", err.Error())
	}
	return nil
}

// ensureNodeGuard maintains <cluster>-node-guard: a long-lived in-namespace
// ssh loop that permanently repairs the two post-pivot regressions proven
// live on chris-sos-odf:
//  1. the pivot rewrites /etc/resolv.conf back to the (unreachable) host
//     cluster CoreDNS handed out by UDN DHCP — re-pin on whatever connection
//     owns the default route (ovs-if-br-ex post-pivot, not the OVS port conn);
//  2. master-1..n get /etc/kubernetes/kubeconfig with server:
//     https://localhost:6443, so kubelet talks to itself and NO node object
//     or CSR ever appears — rewrite to the API VIP and restart kubelet once.
func (s *StepExecutor) ensureNodeGuard(ctx context.Context, nc *crd.NestedCluster, nodeIPs []string, dnsIP, apiIP, clusterDomain, sshSecretName string) error {
	clusterNs := nc.Spec.Namespace
	name := nc.Spec.ClusterName + "-node-guard"
	labels := map[string]string{
		"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
		"oct-shift-on-shift-virt/component": "node-guard",
	}
	replicas := int32(1)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: clusterNs, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: nc.Spec.ClusterName + "-ops",
					SecurityContext:    &corev1.PodSecurityContext{RunAsUser: ptrInt64(0)},
					Containers: []corev1.Container{{
						Name:            "guard",
						Image:           sshHelperImage(),
						ImagePullPolicy: corev1.PullAlways,
						Command:         []string{"/bin/bash", "/scripts/guard-loop.sh"},
						Env: []corev1.EnvVar{
							{Name: "NODE_IPS", Value: strings.Join(nodeIPs, " ")},
							{Name: "DNS_IP", Value: dnsIP},
							{Name: "API_IP", Value: apiIP},
							{Name: "CLUSTER_DOMAIN", Value: clusterDomain},
							{Name: "SSH_USER", Value: "core"},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "scripts", MountPath: "/scripts", ReadOnly: true},
							{Name: "sshkey", MountPath: "/sshkey", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "scripts", VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: nc.Spec.ClusterName + "-configure-script"},
							},
						}},
						{Name: "sshkey", VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{SecretName: sshSecretName},
						}},
					},
				},
			},
		},
	}
	appsv1c := s.client.Clientset.AppsV1().Deployments(clusterNs)
	if _, err := appsv1c.Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return err
		}
		existing, gerr := appsv1c.Get(ctx, name, metav1.GetOptions{})
		if gerr != nil {
			return gerr
		}
		dep.ResourceVersion = existing.ResourceVersion
		if _, err := appsv1c.Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("configure-nodes").
		Info("node-guard deployment ensured", "deployment", name)
	return nil
}

func ptrInt64(v int64) *int64 { return &v }

// ensureOpsSA creates (idempotently) the helper-job ServiceAccount + anyuid
// ClusterRoleBinding. Called from deployHAProxy so the grant is old enough by
// the time the job pod is admitted.
func (s *StepExecutor) ensureOpsSA(ctx context.Context, nc *crd.NestedCluster) error {
	opsSA := nc.Spec.ClusterName + "-ops"
	ownerLabels := map[string]string{"oct-shift-on-shift-virt/cluster": nc.Spec.ClusterName}
	// Re-ensure the registry secret here too: ConfigureNodes is the last
	// gate before private-image pulls, and clusters created before this
	// phase existed never ran the copy in CreateSecrets.
	if err := s.client.CopySecret(ctx, "oct-shift-on-shift-virt", "quay-pull-secret", nc.Spec.Namespace, "quay-pull-secret"); err != nil &&
		!strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "not found") {
		return fmt.Errorf("copying quay-pull-secret: %w", err)
	}
	if err := s.client.CreateServiceAccount(ctx, nc.Spec.Namespace, opsSA, ownerLabels); err != nil {
		return fmt.Errorf("creating ops service account: %w", err)
	}
	if err := s.client.CreateClusterRoleBinding(ctx, "sos-ops-anyuid-"+nc.Spec.ClusterName, "system:openshift:scc:anyuid", opsSA, nc.Spec.Namespace, ownerLabels); err != nil {
		return fmt.Errorf("granting anyuid SCC to ops: %w", err)
	}
	// Private-registry pull: jobs (configure-nodes, node-guard) and wait-jobs
	// run under ops/default in the cluster namespace.
	for _, sa := range []string{opsSA, "default"} {
		if err := s.ensurePullSecretOnSA(ctx, nc.Spec.Namespace, sa); err != nil {
			s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("configure-nodes").
				Info("imagePullSecrets not attached", "sa", sa, "error", err.Error())
		}
	}
	return nil
}

func (s *StepExecutor) ensurePullSecretOnSA(ctx context.Context, namespace, saName string) error {
	sas := s.client.Clientset.CoreV1().ServiceAccounts(namespace)
	sa, err := sas.Get(ctx, saName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	for _, is := range sa.ImagePullSecrets {
		if is.Name == "quay-pull-secret" {
			return nil
		}
	}
	sa.ImagePullSecrets = append(sa.ImagePullSecrets, corev1.LocalObjectReference{Name: "quay-pull-secret"})
	_, err = sas.Update(ctx, sa, metav1.UpdateOptions{})
	return err
}

var rendezvousRe = regexp.MustCompile(`RENDEZVOUS_IP=(\S+)`)

// configureNodesVerdicts returns the configure-nodes log lines worth keeping
// once the Job is deleted: the rendezvous probe and installer-args verdicts.
func configureNodesVerdicts(logs string) []string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "RENDEZVOUS_IP=") || strings.HasPrefix(line, "INSTALLER_ARGS_RESULT:") ||
			strings.HasPrefix(line, "WARN: /etc/assisted/sos-installer-args.result absent") {
			out = append(out, line)
		}
	}
	return out
}

// applyRendezvousFindings extracts the discovered rendezvous IP from the job
// logs, records it on status, and repairs the installer-state secret when it
// disagrees with the IP baked into the ISO (nodes[0].IP at ISO time).
func (s *StepExecutor) applyRendezvousFindings(ctx context.Context, nc *crd.NestedCluster, logs string, log interface {
	Info(msg string, keysAndValues ...interface{})
	Error(msg string, keysAndValues ...interface{})
}) {
	matches := rendezvousRe.FindAllStringSubmatch(logs, -1)
	if len(matches) == 0 {
		log.Info("configure-nodes job reported no rendezvous IP; waiting job will use ISO-configured node")
		return
	}
	found := matches[len(matches)-1][1]
	if found == "" || found == "none" {
		log.Info("rendezvous probe found no node serving :8090 before its deadline")
		return
	}
	for _, n := range nc.Status.Nodes {
		if n.IP == found {
			nc.Status.RendezvousNode = n.Name
		}
	}

	// The ISO bakes nodes[0].IP as rendezvousIP (see installer package).
	// Capture the ISO's belief BEFORE recording reality (an earlier version
	// read status after writing it, so the mismatch repair was dead code).
	configured := ""
	if len(nc.Status.Nodes) > 0 {
		configured = nc.Status.Nodes[0].IP
	}
	nc.Status.RendezvousIP = found
	if configured == "" || configured == found {
		log.Info("rendezvous matches ISO configuration", "ip", found)
		return
	}

	// Rewrite the installer state: wait-for bootstrap-complete polls
	// <rendezvousIP>:8090 from this state file. Replace ONLY the rendezvous
	// fields, never every occurrence of the old IP (it legitimately appears as
	// a host entry's own IP).
	secretName := nc.Spec.ClusterName + "-installer-state"
	state, err := s.client.GetSecretData(ctx, nc.Spec.Namespace, secretName, ".openshift_install_state.json")
	if err != nil {
		log.Error("rendezvous mismatch but installer state unreadable", "configured", configured, "actual", found, "error", err.Error())
		return
	}
	patched := state
	reState := regexp.MustCompile(`("RendezvousIP"\s*:\s*")` + regexp.QuoteMeta(configured) + `(")`)
	patched = reState.ReplaceAll(patched, []byte("${1}"+found+"${2}"))
	reAgent := regexp.MustCompile(`("rendezvous_ip"\s*:\s*")` + regexp.QuoteMeta(configured) + `(")`)
	patched = reAgent.ReplaceAll(patched, []byte("${1}"+found+"${2}"))
	if string(patched) == string(state) {
		log.Error("rendezvous mismatch but no state field matched for rewrite", "configured", configured, "actual", found)
		return
	}
	if err := s.client.UpdateSecretData(ctx, nc.Spec.Namespace, secretName, ".openshift_install_state.json", patched); err != nil {
		log.Error("failed to rewrite installer state rendezvousIP", "error", err.Error())
		return
	}
	log.Info("rewrote installer-state rendezvousIP to match reality", "from", configured, "to", found)
}

// configureNodesScript runs in the helper Job pod (inside the cluster
// namespace, attached to the cUDN — this is the only vantage point that can
// reach the VMs' overlay IPs).
const configureNodesScript = `#!/bin/bash
# One-shot per-cluster node bring-up:
#
#   1. SSH into each nested VM to replace the bogus DHCP-provided resolver and
#      restart the assisted agent so its runner re-reads resolv.conf.
#   2. Verify that sos-installer-args.service (baked into the ISO ignition,
#      see generateISO) pinned the coreos-installer args on the rendezvous
#      node. That unit — not this job — owns setting them: the install
#      auto-starts within minutes of the agents registering, so an
#      out-of-band patch from here loses the race.
set -uo pipefail

if [ ! -f /sshkey/ssh-privatekey ]; then
    echo "FATAL: ssh private key not mounted at /sshkey/ssh-privatekey."
    echo "Set spec.sshPrivateKey on the NestedCluster CR (ConfigureNodes needs it)."
    exit 1
fi
install -m 600 /sshkey/ssh-privatekey /tmp/id_key

SSHOPT="-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=6 -o LogLevel=ERROR -i /tmp/id_key"
configured=0

rendezvous_wait() {
    for i in $(seq 1 90); do
        for ip in $NODE_IPS; do
            if (exec 3<>/dev/tcp/"$ip"/8090) 2>/dev/null; then
                exec 3>&- 3<&-
                echo "$ip"
                return 0
            fi
        done
        sleep 10
    done
    return 1
}

rdv=$(rendezvous_wait) || rdv=""
echo "RENDEZVOUS_IP=${rdv:-none}"
if [ -z "$rdv" ]; then
    echo "FATAL: no node served assisted-service :8090 within 15min"
    exit 1
fi

# ---------------------------------------------------------------- stage 1 ---
for ip in $NODE_IPS; do
    up=0
    for i in $(seq 1 18); do
        if ssh $SSHOPT "$SSH_USER@$ip" true 2>/dev/null; then up=1; break; fi
        sleep 10
    done
    if [ $up -ne 1 ]; then
        # Not fatal: a node stuck pre-sshd (e.g. ignition retry loop) is
        # still picked up by the node-guard Deployment, which re-runs the
        # same fix every 30s for the life of the install.
        echo "WARN $ip: ssh not up (3min) — leaving to node-guard"
        continue
    fi
    echo "OK $ip: ssh reachable"
    if ssh $SSHOPT "$SSH_USER@$ip" "bash -s -- $DNS_IP $API_IP $INGRESS_IP $CLUSTER_DOMAIN" < /scripts/fix-node.sh; then
        echo "OK $ip: dns configured"
        configured=$((configured+1))
    else
        echo "FAIL $ip: dns configuration"
    fi
done

if [ $configured -eq 0 ]; then
    echo "configure-nodes: no node could be configured over ssh"
    exit 1
fi
echo "configure-nodes: $configured node(s) configured now; stragglers owned by node-guard"

# ---------------------------------------------------------------- stage 2 ---
# sos-installer-args.service runs on the rendezvous node when
# start-cluster-installation is triggered, i.e. only once validations pass —
# which is what stage 1 above unblocks. So we read its verdict AFTER the DNS
# fix, never before (waiting first would deadlock).
MARK=/etc/assisted/sos-installer-args.result
res=""
for i in $(seq 1 50); do   # ~25min
    res=$(ssh $SSHOPT "$SSH_USER@$rdv" "sudo cat $MARK 2>/dev/null" 2>/dev/null)
    [ -n "$res" ] && break
    sleep 30
done
if [ -z "$res" ]; then
    # Can't conclude: the install may simply not have been triggered yet.
    # node-guard's /proc/cmdline check is the backstop.
    echo "WARN: $MARK absent after 25min — installer_args unverified"
    ssh $SSHOPT "$SSH_USER@$rdv" "sudo journalctl -u sos-installer-args --no-pager | tail -20" 2>/dev/null || true
else
    echo "INSTALLER_ARGS_RESULT: $res"
    if echo "$res" | grep -q "applied to 0/"; then
        echo "FATAL: sos-installer-args reached 0 hosts. The installed OS will"
        echo "deadlock in initramfs ignition-fetch against the DHCP resolver."
        ssh $SSHOPT "$SSH_USER@$rdv" "sudo journalctl -u sos-installer-args --no-pager | tail -30" 2>/dev/null || true
        exit 1
    fi
fi
`

// guardLoopScript runs in the node-guard Deployment pod (cluster namespace).
const guardLoopScript = `#!/bin/bash
set -uo pipefail
install -m 600 /sshkey/ssh-privatekey /tmp/id_key 2>/dev/null || { echo "no ssh key mounted; sleeping"; while true; do sleep 3600; done; }
SSHOPT="-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=6 -o LogLevel=ERROR -i /tmp/id_key"
echo "node-guard started: nodes=$NODE_IPS dns=$DNS_IP api=$API_IP domain=$CLUSTER_DOMAIN"
while true; do
    for ip in $NODE_IPS; do
        out=$(ssh $SSHOPT "$SSH_USER@$ip" "bash -s -- $DNS_IP $API_IP $CLUSTER_DOMAIN" < /scripts/guard-node.sh 2>&1)
        rc=$?
        if [ $rc -ne 0 ]; then
            echo "$ip guard rc=$rc: $(echo "$out" | tail -3 | tr '\n' ';') 2>/dev/null"
        fi
        echo "$out" | grep -E '^(FIX|WARN)' | sed "s/^/$ip /"
    done
    sleep 60
done
`

// guardNodeScript runs ON each nested VM; args: DNS_IP API_IP DOMAIN.
// Deliberately cheap and idempotent — runs every 60s forever.
const guardNodeScript = `#!/bin/bash
set -uo pipefail
DNS_IP=$1; API_IP=$2; DOMAIN=$3

# 1. Resolver revert FIRST: pivot/MCO rewrites resolv.conf from DHCP (host
#    CoreDNS — unreachable on this UDN). Everything below resolves names.
if ! grep -q "nameserver $DNS_IP" /etc/resolv.conf 2>/dev/null; then
    DEV=$(ip route show default | awk '/default/ {print $5; exit}')
    CON=$(nmcli -g NAME,DEVICE connection show --active 2>/dev/null | awk -F: -v d="$DEV" '$2==d {print $1; exit}')
    if [ -n "$CON" ]; then
        if sudo nmcli connection modify "$CON" ipv4.ignore-auto-dns yes ipv4.dns "$DNS_IP" ipv4.dns-search "$DOMAIN" ipv4.dns-priority 10 >/dev/null 2>&1            && sudo nmcli connection up "$CON" >/dev/null 2>&1; then
            echo "FIX dns re-pinned via conn $CON"
        else
            echo "WARN dns re-pin failed via conn $CON"
        fi
    else
        echo "WARN no NM connection owns default dev $DEV yet"
    fi
    # Some RHCOS builds (especially the live agent ISO) do not honour
    # ipv4.dns on activation — the profile updates but resolv.conf keeps
    # the stale servers. Writing the file directly is sticky: NM leaves a
    # hand-managed resolv.conf alone on this image.
    if ! grep -q "nameserver $DNS_IP" /etc/resolv.conf 2>/dev/null; then
        printf 'search %s\nnameserver %s\n' "$DOMAIN" "$DNS_IP" | sudo tee /etc/resolv.conf >/dev/null
        echo "FIX resolv.conf written directly (nmcli ineffective)"
    fi
    # During install the agent's next-step-runner snapshots resolv.conf at
    # container creation; restart recreates it.
    systemctl cat agent.service >/dev/null 2>&1 && sudo systemctl restart agent.service
fi

# 2. Post-pivot kubeconfig bug: kubelet must reach the API through the
#    api-int NAME, never "localhost:6443" (on non-bootstrap masters that
#    points at nothing and the node silently never registers). The NAME
#    (not the HAProxy cUDN IP) is deliberate: haproxy pod rolls change the
#    cUDN lease, DNS absorbs that. Only once per change.
#
#    NEVER on the rendezvous/bootstrap node. There "localhost:6443" is
#    CORRECT: the bootstrap control-plane static pods (cluster-version-
#    operator, cloud-credential-operator, ...) mount this very file, and
#    the api-int path presents a serving cert their CA bundle does not
#    trust. Run 14 proved the damage: one rewrite here crash-looped the
#    bootstrap CVO with "x509: certificate signed by unknown authority"
#    (ATTEMPT 23), so the openshift-config/-managed namespaces were never
#    created, cluster-bootstrap could not apply the release manifests, CNO
#    never deployed, and the two masters that HAD joined sat NotReady until
#    assisted-service timed them out. /etc/assisted/node0 is the platform's
#    own node-zero marker (apply-host-config.service gates on it) and it
#    disappears once the node pivots off the live ISO, so the guard resumes
#    normal duty afterwards.
if [ -e /etc/assisted/node0 ] || [ -d /etc/kubernetes/bootstrap-secrets ]; then
    BOOTSTRAP_NODE=1
else
    BOOTSTRAP_NODE=0
fi
if [ "$BOOTSTRAP_NODE" = 0 ] && [ -f /etc/kubernetes/kubeconfig ] && sudo grep -q "server: https://localhost:6443" /etc/kubernetes/kubeconfig 2>/dev/null; then
    sudo sed -i "s#server: https://localhost:6443#server: https://api-int.$DOMAIN:6443#" /etc/kubernetes/kubeconfig
    sudo systemctl restart kubelet
    echo "FIX kubeconfig server -> https://api-int.$DOMAIN:6443 (kubelet restarted)"
fi

# 3. Evidence line, not a repair: the live ISO carries nameserver= because we
#    patch the ISO kargs, and the INSTALLED system carries it because of the
#    assisted-service installer_args --append-karg. Seeing this WARN after a
#    pivot means that channel did not apply, which is the signature of the
#    initramfs ignition-fetch deadlock (the node only reaches sshd when the
#    fetch succeeded, so a WARN here is about future boots).
if ! grep -q "nameserver=$DNS_IP" /proc/cmdline 2>/dev/null; then
    echo "WARN karg nameserver=$DNS_IP absent from /proc/cmdline"
fi
exit 0
`

// fixNodeScript runs ON each nested VM (RHCOS, as core with sudo).
const fixNodeScript = `#!/bin/bash
# args: DNS_IP API_IP INGRESS_IP CLUSTER_DOMAIN
set -uo pipefail
DNS_IP=$1; API_IP=$2; INGRESS_IP=$3; DOMAIN=$4

CON=$(nmcli -g NAME,DEVICE connection show --active | awk -F: '$2=="enp1s0"{print $1}')
if [ -z "$CON" ]; then
    echo "FAIL: no NetworkManager connection on enp1s0"
    exit 1
fi

resolve_ok() {
    # api/api-int must hit the API VIP, wildcard apps must hit the ingress
    # VIP. (Do NOT add a "does the server answer at all" probe via getent:
    # getent exits rc=2 for a *correct* NXDOMAIN, which once failed this
    # gate for a perfectly healthy DNS server.)
    getent hosts "api.$DOMAIN" 2>/dev/null | grep -q "$API_IP" && \
    getent hosts "api-int.$DOMAIN" 2>/dev/null | grep -q "$API_IP" && \
    getent hosts "anything.apps.$DOMAIN" 2>/dev/null | grep -q "$INGRESS_IP"
}

ALREADY_OK=0
if grep -q "nameserver $DNS_IP" /etc/resolv.conf 2>/dev/null && resolve_ok; then
    ALREADY_OK=1
fi

# ALWAYS write the pin into the PERSISTED connection — even when
# resolv.conf already looks right (run 6 lesson: the old early-SKIP meant
# the pin never landed, and after the pivot the installed OS re-ran the
# ignition fetch against the DHCP resolver and deadlocked in initramfs).
# coreos-installer --copy-network carries .nmconnection files into the
# installed system, so what we write here is the second DNS layer after
# the installed-OS grub karg.
sudo nmcli connection modify "$CON" \
    ipv4.ignore-auto-dns yes \
    ipv4.dns "$DNS_IP" \
    ipv4.dns-search "$DOMAIN" \
    ipv4.dns-priority 10

# Evidence for the run record: the on-disk keyfile must carry the pin.
if grep -qs "dns=$DNS_IP" /etc/NetworkManager/system-connections/*.nmconnection; then
    echo "PERSIST: keyfile carries dns pin"
else
    echo "WARN PERSIST: no keyfile with the pin (NM kept it volatile?)"
fi

if [ "$ALREADY_OK" -eq 1 ]; then
    echo "OK: resolv.conf already correct; persisted pin ensured"
    exit 0
fi

sudo nmcli connection up "$CON" >/dev/null

# nmcli activation silently keeps stale servers on some RHCOS builds (live
# agent ISO): if resolv.conf didn't follow, write it directly. Sticky — NM
# leaves a hand-managed resolv.conf alone on this image.
if ! grep -q "nameserver $DNS_IP" /etc/resolv.conf 2>/dev/null; then
    printf 'search %s\nnameserver %s\n' "$DOMAIN" "$DNS_IP" | sudo tee /etc/resolv.conf >/dev/null
    echo "resolv.conf written directly (nmcli ineffective)"
fi

# next-step-runner caches /etc/resolv.conf for its whole life — restarting
# the agent recreates it with the new resolver. (Never 'podman kill
# next-step-runner': its exit code triggers a 1-hour agent backoff.)
sudo systemctl restart agent.service

for i in $(seq 1 36); do
    if resolve_ok; then echo "OK: resolution via $DNS_IP verified"; exit 0; fi
    sleep 5
    # runner may still hold the old resolv.conf if agent restart raced
    if [ "$i" -eq 18 ]; then sudo systemctl restart agent.service; fi
done

echo "FAIL: api.$DOMAIN never resolved to $API_IP via $DNS_IP"
getent hosts "api.$DOMAIN" || true
exit 1
`

// sshSecretNameFor is the cluster's SSH key Secret in its namespace, which
// CreateSecrets always writes. spec.sshKeyRef is not used: the cluster
// namespace is new, so it can name no Secret there, and what CreateSecrets
// sets in memory is lost on an orchestrator restart.
func sshSecretNameFor(nc *crd.NestedCluster) string {
	return nc.Spec.ClusterName + "-ssh-key"
}

// clusterInstalled reports whether this cluster is installed: its kubeconfig
// Secret exists. Only PostInstall creates it, so a requeue or a re-run phase
// does not reset it. Phases that must never run on a live cluster skip on
// it, so it fails closed: a read error other than NotFound (retried for about
// 30 seconds, installedCheckBackoff) is returned, not taken for "not
// installed", and so is a Secret with an empty kubeconfig key. A Secret older
// than the NestedCluster was left by an earlier cluster in this namespace; it
// is an error too, instead of skipping phases of a cluster that is not installed,
// unless this cluster's PostInstall recorded it (status.kubeconfigSecretRef:
// it then overwrote the leftover, which keeps its creation time).
func (s *StepExecutor) clusterInstalled(ctx context.Context, nc *crd.NestedCluster) (bool, error) {
	name := nc.Spec.ClusterName + "-kubeconfig"
	var sec *corev1.Secret
	var err error
	werr := wait.ExponentialBackoffWithContext(ctx, installedCheckBackoff, func(ctx context.Context) (bool, error) {
		sec, err = s.client.Clientset.CoreV1().Secrets(nc.Spec.Namespace).Get(ctx, name, metav1.GetOptions{})
		return err == nil || apierrors.IsNotFound(err), nil
	})
	if err == nil && werr != nil { // cancelled before the first read
		err = werr
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking whether the cluster is installed (Secret %s/%s): %w", nc.Spec.Namespace, name, err)
	}
	if len(sec.Data["kubeconfig"]) == 0 {
		return false, fmt.Errorf("the kubeconfig Secret %s/%s has no kubeconfig, so it is unknown whether the cluster is installed: if it is, re-run PostInstall (it rewrites the Secret); if not, delete the Secret, then re-run the phase", nc.Spec.Namespace, name)
	}
	if sec.CreationTimestamp.Before(&nc.CreationTimestamp) && nc.Status.KubeconfigRef != name {
		return false, fmt.Errorf("the kubeconfig Secret %s/%s is older than this NestedCluster and this cluster never stored it, so an earlier cluster left it: delete it, then re-run the phase", nc.Spec.Namespace, name)
	}
	return true, nil
}

// installedCheckBackoff is how long clusterInstalled retries a failed read:
// 8 attempts, 0.25 s doubling, about 30 s in all, so a short API outage does
// not fail an install phase (it runs before six of them). Tests shorten it.
var installedCheckBackoff = wait.Backoff{Duration: 250 * time.Millisecond, Factor: 2, Steps: 8}

// configureNodesGuardDoc records the signal the skip is keyed on, so a test
// can assert it stays the kubeconfig Secret (created only by PostInstall)
// rather than something a requeue would reset.
const configureNodesGuardDoc = "skip when the kubeconfig secret exists; still ensure node-guard"
