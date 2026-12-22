package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/cni"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/installer"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/release"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
)

type StepExecutor struct {
	client *k8s.Client
	logger *logging.Logger
}

func NewStepExecutor(client *k8s.Client, logger *logging.Logger) *StepExecutor {
	return &StepExecutor{client: client, logger: logger}
}

func (s *StepExecutor) updateCRStatus(ctx context.Context, nc *crd.NestedCluster) {
	gvr := schema.GroupVersionResource{Group: crd.Group, Version: crd.Version, Resource: crd.Resource}
	statusBytes, err := json.Marshal(nc.Status)
	if err != nil {
		s.logger.Error("failed to marshal status", "error", err.Error())
		return
	}
	var statusMap map[string]interface{}
	if err := json.Unmarshal(statusBytes, &statusMap); err != nil {
		s.logger.Error("failed to unmarshal status", "error", err.Error())
		return
	}
	existing, err := s.client.DynamicClient.Resource(gvr).Namespace(nc.Namespace).Get(ctx, nc.Name, metav1.GetOptions{})
	if err != nil {
		s.logger.Error("failed to get CR for status update", "error", err.Error(), "cluster", nc.Name)
		return
	}
	existing.Object["status"] = statusMap
	if _, err := s.client.DynamicClient.Resource(gvr).Namespace(nc.Namespace).UpdateStatus(ctx, existing, metav1.UpdateOptions{}); err != nil {
		s.logger.Error("failed to update CR status", "error", err.Error(), "cluster", nc.Name)
	}
}

func (s *StepExecutor) Execute(ctx context.Context, nc *crd.NestedCluster, phase crd.ClusterPhase) error {
	switch phase {
	case crd.PhaseCreateNamespace:
		return s.createNamespace(ctx, nc)
	case crd.PhaseCreateNetwork:
		return s.createNetwork(ctx, nc)
	case crd.PhaseCreateSecrets:
		return s.createSecrets(ctx, nc)
	case crd.PhaseCreateVMs:
		return s.createVMs(ctx, nc)
	case crd.PhaseCollectIPs:
		return s.collectIPs(ctx, nc)
	case crd.PhaseDeployHAProxy:
		if useBastionLB(nc) {
			return s.useBastionAsLoadBalancer(ctx, nc)
		}
		return s.deployHAProxy(ctx, nc)
	case crd.PhaseDeployDNS:
		// One bastion VM now carries nested DNS, the MCS relay and the
		// operator jumpbox (see bastion.go). DNS mode "pod" keeps the old
		// in-namespace Deployment for environments without KubeVirt.
		if dnsVMMode() {
			return s.configureBastionDNS(ctx, nc)
		}
		return s.deployDNS(ctx, nc)
	case crd.PhaseGenerateISO:
		return s.generateISO(ctx, nc)
	case crd.PhaseMountISO:
		return s.mountISO(ctx, nc)
	case crd.PhasePowerOn:
		return s.powerOn(ctx, nc)
	case crd.PhaseConfigureNodes:
		return s.configureNodes(ctx, nc)
	case crd.PhaseMCSRelay:
		// Creates the single bastion VM. It must exist BEFORE DeployHAProxy:
		// an IPAMClaim does not remove an address from OVN's dynamic pool,
		// so the VM has to occupy base+12 or a haproxy pod will take it.
		return s.deployBastionEarly(ctx, nc)
	case crd.PhaseWaitBootstrap:
		return s.waitBootstrap(ctx, nc)
	case crd.PhaseWaitInstall:
		return s.waitInstall(ctx, nc)
	case crd.PhasePostInstall:
		return s.postInstall(ctx, nc)
	case crd.PhasePublishRoutes:
		return s.publishRoutes(ctx, nc)
	case crd.PhaseCloneVMs:
		return s.cloneVMs(ctx, nc)
	case crd.PhaseWaitCloneAPI:
		return s.waitCloneAPI(ctx, nc)
	case crd.PhaseSanitize:
		return s.sanitize(ctx, nc)
	case crd.PhaseCloneCreds:
		return s.cloneCredentials(ctx, nc)
	case crd.PhaseFinishIsolate:
		return s.finishIsolation(ctx, nc)
	case crd.PhaseConfigureStorage:
		return s.configureStorage(ctx, nc)
	case crd.PhaseConfigureVirtualization:
		return s.configureVirtualization(ctx, nc)
	case crd.PhaseReady:
		// terminal state — never executed as a step. It is listed in
		// PhaseOrder (so phase lookups resolve), but running it through
		// Execute used to hit the default branch and mark a successfully
		// installed cluster Failed ("unknown phase: Ready").
		return nil
	default:
		return fmt.Errorf("unknown phase: %s", phase)
	}
}

func (s *StepExecutor) createNamespace(ctx context.Context, nc *crd.NestedCluster) error {
	labels := k8s.CUDNNamespaceLabels(nc.Spec.ClusterName)
	return s.client.CreateNamespace(ctx, nc.Spec.Namespace, labels)
}

func (s *StepExecutor) createNetwork(ctx context.Context, nc *crd.NestedCluster) error {
	return s.client.CreateCUDN(ctx, nc.Spec.ClusterName, nc.Spec.Namespace,
		nc.Spec.Network.CUDNSubnet, nc.Spec.Network.APIVIP, nc.Spec.Network.IngressVIP)
}

// labCredentials returns the lab defaults' pull secret and SSH public key
// (empty when unset or unreadable; the caller falls back to older paths).
func (s *StepExecutor) labCredentials(ctx context.Context, crNs string) (string, string) {
	sec, err := s.client.Clientset.CoreV1().Secrets(crNs).Get(ctx, crd.LabDefaultsSecret, metav1.GetOptions{})
	if err != nil {
		return "", ""
	}
	pull := strings.TrimSpace(string(sec.Data[crd.LabDefaultsPullSecret]))
	if pull != "" && crd.ValidatePullSecret(pull) != nil {
		pull = ""
	}
	ssh := strings.TrimSpace(string(sec.Data[crd.LabDefaultsSSHKey]))
	if ssh != "" && crd.ValidateSSHPublicKey(ssh) != nil {
		ssh = ""
	}
	return pull, ssh
}

// clearSpecPullSecret removes spec.pullSecret from the stored object once it
// has been copied into the cluster's Secret.
func (s *StepExecutor) clearSpecPullSecret(ctx context.Context, nc *crd.NestedCluster) {
	if s.clearSpecField(ctx, nc, "pullSecret") {
		nc.Spec.PullSecret = ""
	}
}

// clearSpecSSHPrivateKey does the same for spec.sshPrivateKey once it is in
// the cluster's SSH key Secret.
func (s *StepExecutor) clearSpecSSHPrivateKey(ctx context.Context, nc *crd.NestedCluster) {
	if s.clearSpecField(ctx, nc, "sshPrivateKey") {
		nc.Spec.SSHPrivateKey = ""
	}
}

func (s *StepExecutor) clearSpecField(ctx context.Context, nc *crd.NestedCluster, field string) bool {
	if _, err := s.client.DynamicClient.Resource(nestedClusterGVR).Namespace(nc.Namespace).
		Patch(ctx, nc.Name, types.MergePatchType, clearSpecPatch(map[string]interface{}{field: nil}), metav1.PatchOptions{}); err != nil {
		s.logger.WithCluster(nc.Spec.ClusterName).Error("could not clear spec."+field, "error", err.Error())
		return false
	}
	return true
}

// clearSpecPatch is a merge patch that sets the given spec fields and removes
// the last-applied annotation: a cluster created with `oc apply` holds the
// same secrets there.
func clearSpecPatch(spec map[string]interface{}) []byte {
	b, _ := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": map[string]interface{}{crd.LastAppliedAnnotation: nil}},
		"spec":     spec,
	})
	return b
}

// pullSecretNameFor is the cluster's pull secret in its own namespace, which
// CreateSecrets always writes. Later phases read it by this name: nothing
// CreateSecrets sets in memory survives an orchestrator restart.
func pullSecretNameFor(nc *crd.NestedCluster) string {
	return nc.Spec.ClusterName + "-pull-secret"
}

func (s *StepExecutor) createSecrets(ctx context.Context, nc *crd.NestedCluster) error {
	ns := nc.Spec.Namespace
	crNs := "oct-shift-on-shift-virt"

	labPull, labSSH := s.labCredentials(ctx, crNs)
	// Whatever the source, the pull secret ends up in pullSecretNameFor(nc);
	// spec.pullSecretRef keeps naming the source in the operator namespace.
	switch {
	case nc.Spec.PullSecret != "":
		if err := s.client.CreatePullSecret(ctx, ns, pullSecretNameFor(nc), nc.Spec.PullSecret); err != nil {
			return fmt.Errorf("creating pull secret: %w", err)
		}
		// The pull secret is now in a Secret; it must not stay readable in
		// the NestedCluster object (anyone who can read clusters could read
		// it). Later phases read the Secret, not the spec.
		s.clearSpecPullSecret(ctx, nc)
	case nc.Spec.PullSecretRef.Name == "" && nc.Spec.Dist() == release.OKD:
		// OKD's release images are public. The installer still wants a pull
		// secret, so OKD clusters without an explicit one get OKD's documented
		// placeholder. Never the lab default: that is the Red Hat pull secret
		// kept for OpenShift clusters, and Red Hat registry credentials have
		// no place in a community cluster.
		if err := s.client.CreatePullSecret(ctx, ns, pullSecretNameFor(nc), crd.OKDPlaceholderPullSecret); err != nil {
			return fmt.Errorf("creating the OKD placeholder pull secret: %w", err)
		}
		s.logger.WithCluster(nc.Spec.ClusterName).Info("OKD cluster without an explicit pull secret: using the OKD placeholder")
	case nc.Spec.PullSecretRef.Name == "" && labPull != "":
		// Lab defaults: the pull secret admins stored once.
		if err := s.client.CreatePullSecret(ctx, ns, pullSecretNameFor(nc), labPull); err != nil {
			return fmt.Errorf("creating pull secret from lab defaults: %w", err)
		}
		s.logger.WithCluster(nc.Spec.ClusterName).Info("pull secret taken from the lab defaults")
	default:
		srcName := nc.Spec.PullSecretRef.Name
		if srcName == "" {
			srcName = "pull-secret"
		}
		if err := s.client.CopySecret(ctx, crNs, srcName, ns, pullSecretNameFor(nc)); err != nil {
			return fmt.Errorf("copying pull secret to cluster namespace: %w", err)
		}
	}

	// Registry credentials for our private helper images (sos-ssh-helper,
	// sos-installer-helper variants). Best-effort: installs work against
	// public registries without it.
	if err := s.client.CopySecret(ctx, crNs, "quay-pull-secret", ns, "quay-pull-secret"); err != nil &&
		!strings.Contains(err.Error(), "not found") {
		return fmt.Errorf("copying quay-pull-secret into cluster namespace: %w", err)
	}

	sshSecretName := sshSecretNameFor(nc)
	privateKeyGiven := nc.Spec.SSHPrivateKey != "" || nc.Spec.SSHPrivateKeyRef.Name != ""
	if strings.TrimSpace(nc.Spec.SSHKey) == "" && labSSH != "" && !privateKeyGiven {
		// Lab defaults: the operator's public key, authorised on every node.
		// Not with a private key of the cluster's own: storePrivateKey below
		// stores its matching public half instead (the lab key would sit next
		// to a private key it does not match, and ConfigureNodes could not log
		// in).
		nc.Spec.SSHKey = labSSH
		s.logger.WithCluster(nc.Spec.ClusterName).Info("SSH public key taken from the lab defaults",
			"fingerprint", crd.SSHKeyFingerprint(labSSH))
	}
	if nc.Spec.SSHKey != "" {
		if err := s.client.CreateSSHKeySecret(ctx, ns, sshSecretName, nc.Spec.SSHKey); err != nil {
			return fmt.Errorf("creating SSH key secret: %w", err)
		}
	}

	// Private half (ConfigureNodes + node-guard SSH into the nested VMs from
	// a Job inside the cluster namespace; the key must live here, not only
	// on the operator's laptop).
	// A private key given without any public key: the Secret was not
	// created above. Create it with the matching public key, so the nodes
	// authorise the key ConfigureNodes will use.
	storePrivateKey := func(priv []byte) error {
		if nc.Spec.SSHKey == "" {
			pub, err := k8s.AuthorizedKeyFromPrivate(priv)
			if err != nil {
				return err
			}
			if err := s.client.CreateSSHKeySecret(ctx, ns, sshSecretName, pub); err != nil {
				return err
			}
			nc.Spec.SSHKey = pub
		}
		return s.client.UpdateSecretData(ctx, ns, sshSecretName, "ssh-privatekey", priv)
	}
	switch {
	case nc.Spec.SSHPrivateKey != "":
		if err := storePrivateKey([]byte(nc.Spec.SSHPrivateKey)); err != nil {
			return fmt.Errorf("storing SSH private key: %w", err)
		}
		// Like the pull secret: now in a Secret, it must not stay readable
		// in the NestedCluster object.
		s.clearSpecSSHPrivateKey(ctx, nc)
	case nc.Spec.SSHPrivateKeyRef.Name != "":
		val, err := s.client.GetSecretData(ctx, crNs, nc.Spec.SSHPrivateKeyRef.Name, "ssh-privatekey")
		if err != nil {
			return fmt.Errorf("reading sshPrivateKeyRef %s: %w", nc.Spec.SSHPrivateKeyRef.Name, err)
		}
		if err := storePrivateKey(val); err != nil {
			return fmt.Errorf("storing SSH private key from ref: %w", err)
		}
	default:
		// The console wizard collects only the PUBLIC half — there is no
		// private-key field, and asking anyone to paste a private key into a
		// web form would be worse. Without a private key ConfigureNodes and
		// node-guard cannot SSH to any node, and the run dies at
		// ConfigureNodes with "ssh private key not mounted". So generate a
		// dedicated automation keypair here.
		//
		// The key the user pasted in the wizard IS kept and stays
		// authorised — the generated key is ADDED alongside it. Both land in
		// install-config as a YAML block scalar (see installer.SSHKeyYAML):
		// the installer validates only the first key and passes the whole
		// string through as one ignition SSHAuthorizedKey entry, so
		// authorized_keys gets one key per line and sshd honours both.
		priv, pub, gerr := k8s.GenerateSSHKeyPair("sos-" + nc.Spec.ClusterName)
		if gerr != nil {
			return fmt.Errorf("generating SSH keypair: %w", gerr)
		}
		authorized := string(pub)
		userKey := strings.TrimSpace(nc.Spec.SSHKey)
		if userKey != "" {
			authorized = userKey + "\n" + string(pub)
		}
		if err := s.client.CreateSSHKeySecret(ctx, ns, sshSecretName, authorized); err != nil {
			return fmt.Errorf("creating generated SSH key secret: %w", err)
		}
		if err := s.client.UpdateSecretData(ctx, ns, sshSecretName, "ssh-privatekey", priv); err != nil {
			return fmt.Errorf("storing generated SSH private key: %w", err)
		}
		s.logger.WithCluster(nc.Spec.ClusterName).Info(
			"no sshPrivateKey supplied (the console wizard cannot collect one): generated an automation keypair; your pasted key remains authorised alongside it",
			"secret", sshSecretName, "user_key_kept", userKey != "")
		nc.Spec.SSHKey = authorized
	}

	return nil
}

func (s *StepExecutor) createVMs(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName)
	nodes := s.buildNodeList(nc)

	// Deterministic IP plan, registered as preseeded IPAMClaims BEFORE any
	// VM (or infra VM) attaches to the cUDN. This is the fix for the
	// rendezvous/lease race: the IPs baked into agent-config, the nameserver
	// karg, and haproxy backends are all decided here instead of being
	// scraped from DHCP after a discovery boot.
	plan, err := computeIPPlan(nc.Spec.ClusterName, nc.Spec.Network.CUDNSubnet,
		len(nodes), nc.Spec.Network.APIVIP, nc.Spec.Network.IngressVIP)
	if err != nil {
		return fmt.Errorf("computing IP plan: %w", err)
	}
	p := func(ip net.IP) string { return fmt.Sprintf("%s/%d", ip.String(), plan.Prefix) }
	if err := s.client.PreseedIPAMClaim(ctx, nc.Spec.Namespace, bastionVMName(nc.Spec.ClusterName), plan.NetworkName, plan.Bastion.String(), plan.Prefix); err != nil {
		return fmt.Errorf("preseeding bastion IP: %w", err)
	}
	log.Info("IP plan preseeded", "network", plan.NetworkName,
		"bastion", p(plan.Bastion), "masters", fmt.Sprint(plan.Masters))

	for i, node := range nodes {
		nodeLog := log.WithNode(node.Name)
		sizing := s.sizingForRole(nc, node.Role)
		mac := k8s.GenerateMAC(nc.Spec.ClusterName, i)

		if err := s.client.PreseedIPAMClaim(ctx, nc.Spec.Namespace, node.Name, plan.NetworkName, plan.Masters[i].String(), plan.Prefix); err != nil {
			return fmt.Errorf("preseeding %s IP: %w", node.Name, err)
		}

		_, err := s.client.CreateVM(ctx, k8s.VMCreateParams{
			Name:             node.Name,
			Namespace:        nc.Spec.Namespace,
			ClusterName:      nc.Spec.ClusterName,
			Role:             node.Role,
			CPUCores:         sizing.CPUCores,
			MemoryGi:         sizing.MemoryGi,
			DiskGi:           sizing.DiskGi,
			StorageClassName: nc.Spec.StorageClassName,
			MACAddress:       mac,
			UDNName:          nc.Spec.ClusterName,
			NestedVirt:       nc.Spec.Virtualization.Enabled,
		})
		if err != nil {
			return fmt.Errorf("creating VM %s: %w", node.Name, err)
		}

		nodeLog.Info("VM created", "mac", mac, "reserved_ip", plan.Masters[i].String())

		nc.Status.Nodes = append(nc.Status.Nodes, crd.NodeStatus{
			Name:        node.Name,
			Role:        node.Role,
			VMStatus:    "Created",
			PowerState:  "Off",
			BootPhase:   "Unknown",
			AgentStatus: "Pending",
			MAC:         mac,
			IP:          plan.Masters[i].String(),
		})
	}

	return nil
}

func (s *StepExecutor) collectIPs(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("ip-collect")
	clusterNs := nc.Spec.Namespace

	log.Info("waiting for VMs to get their reserved IPs from cUDN DHCP")

	plan, err := computeIPPlan(nc.Spec.ClusterName, nc.Spec.Network.CUDNSubnet,
		len(nc.Status.Nodes), nc.Spec.Network.APIVIP, nc.Spec.Network.IngressVIP)
	if err != nil {
		return fmt.Errorf("computing IP plan: %w", err)
	}

	for i := range nc.Status.Nodes {
		node := &nc.Status.Nodes[i]
		// Blank-disk VMs take a while for SeaBIOS to fall through to a PXE
		// DISCOVER and get a lease snooped onto the VMI status (observed up
		// to ~8min under cluster load; 5min raced and false-failed once).
		ip, err := s.client.WaitForVMIReady(ctx, clusterNs, node.Name, 15*time.Minute)
		if err != nil {
			return fmt.Errorf("waiting for IP on %s: %w", node.Name, err)
		}
		// The preseeded IPAMClaim MUST have delivered the reserved address.
		// A mismatch means something outside the plan allocated the port
		// (claim ignored / hijacked) — better a loud phase failure here
		// than a rendezvousIP race further down.
		if plan.Masters[i].String() != ip {
			return fmt.Errorf("%s got DHCP IP %s but the reserved allocation is %s — refusing to continue (check IPAMClaim %s.default)",
				node.Name, ip, plan.Masters[i].String(), node.Name)
		}
		node.IP = ip
		node.VMStatus = "Running"
		node.PowerState = "On"
		log.WithNode(node.Name).Info("VM confirmed on reserved IP", "ip", ip)
	}

	log.Info("all VMs confirmed on reserved IPs, stopping VMs for ISO attachment")

	for i := range nc.Status.Nodes {
		node := &nc.Status.Nodes[i]
		if err := s.client.StopVM(ctx, clusterNs, node.Name); err != nil {
			return fmt.Errorf("stopping VM %s: %w", node.Name, err)
		}
		node.VMStatus = "Stopped"
		node.PowerState = "Off"
		log.WithNode(node.Name).Info("VM stopped")
	}

	// Wait for VMIs to terminate before attaching ISO disks
	time.Sleep(15 * time.Second)

	return nil
}

// externalNADInClusterNs makes the selected external network available in the
// cluster namespace (copying it there when it lives elsewhere) and returns
// its name in that namespace.
func (s *StepExecutor) externalNADInClusterNs(ctx context.Context, nc *crd.NestedCluster) (string, error) {
	clusterNs := nc.Spec.Namespace
	nadName := nc.Spec.ExternalAccess.NADName
	nadSrcNs := clusterNs
	if parts := strings.SplitN(nadName, "/", 2); len(parts) == 2 {
		nadSrcNs = parts[0]
		nadName = parts[1]
	}
	if nadSrcNs != clusterNs {
		if err := s.client.CopyNAD(ctx, nadSrcNs, nadName, clusterNs); err != nil {
			return "", fmt.Errorf("copying NAD to cluster namespace: %w", err)
		}
	}
	return nadName, nil
}

// useBastionAsLoadBalancer is the DeployHAProxy phase for bastion-LB clusters:
// the bastion (created in the MCSRelay phase) already serves API, MCS and
// Ingress on its cluster address, so that address becomes the target of the
// nested DNS records (api, api-int, *.apps). No HAProxy pods are created.
func (s *StepExecutor) useBastionAsLoadBalancer(ctx context.Context, nc *crd.NestedCluster) error {
	ip := nc.Status.MCSRelayIP
	if ip == "" {
		return fmt.Errorf("bastion address missing from status (the MCSRelay phase creates the bastion)")
	}
	nc.Status.APIVIPCUDN = ip
	nc.Status.IngressVIPCUDN = ip
	s.updateCRStatus(ctx, nc)
	s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("bastion").Info(
		"load balancer runs on the bastion; no HAProxy pods",
		"internal", ip, "external_api", nc.Spec.ExternalAccess.APIIP, "external_ingress", nc.Spec.ExternalAccess.IngressIP)
	return nil
}

func (s *StepExecutor) deployHAProxy(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("haproxy")
	clusterNs := nc.Spec.Namespace

	// OCP installer requires apiVIPs != ingressVIPs, so we deploy two
	// HAProxy pods — each gets its own OVN-assigned cUDN IP.
	apiConfig := s.generateHAProxyConfigAPI(nc)
	ingressConfig := s.generateHAProxyConfigIngress(nc)
	apiConfigName := nc.Spec.ClusterName + "-haproxy-api-config"
	ingressConfigName := nc.Spec.ClusterName + "-haproxy-ingress-config"

	if err := s.ensureHAProxyConfig(ctx, clusterNs, apiConfigName, apiConfig); err != nil {
		return fmt.Errorf("ensuring haproxy api config: %w", err)
	}
	if err := s.ensureHAProxyConfig(ctx, clusterNs, ingressConfigName, ingressConfig); err != nil {
		return fmt.Errorf("ensuring haproxy ingress config: %w", err)
	}

	saName := nc.Spec.ClusterName + "-haproxy"
	crbName := "sos-haproxy-anyuid-" + nc.Spec.ClusterName
	ownerLabels := map[string]string{
		"oct-shift-on-shift-virt/cluster": nc.Spec.ClusterName,
	}

	if err := s.client.CreateServiceAccount(ctx, clusterNs, saName, ownerLabels); err != nil {
		return fmt.Errorf("creating haproxy service account: %w", err)
	}
	if err := s.client.CreateClusterRoleBinding(ctx, crbName, "system:openshift:scc:anyuid", saName, clusterNs, ownerLabels); err != nil {
		return fmt.Errorf("granting anyuid SCC to haproxy: %w", err)
	}

	nadName, err := s.externalNADInClusterNs(ctx, nc)
	if err != nil {
		return err
	}

	deployGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	// --- API HAProxy (6443 + MCS 22623/22624 via relay, see generateHAProxyConfigAPI) ---
	apiDeployName := nc.Spec.ClusterName + "-haproxy-api"
	prefix := nc.Spec.ExternalAccess.Prefix()
	apiNADAnnotation := fmt.Sprintf(`[{"name":"%s","ips":["%s/%d"]}]`, nadName, nc.Spec.ExternalAccess.APIIP, prefix)
	apiLabels := map[string]interface{}{
		"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
		"oct-shift-on-shift-virt/component": "haproxy-api",
	}
	apiDeploy := s.buildHAProxyDeployment(apiDeployName, clusterNs, saName, apiConfigName, apiNADAnnotation, apiLabels,
		[]interface{}{
			map[string]interface{}{"containerPort": int64(6443), "name": "api"},
			map[string]interface{}{"containerPort": int64(22623), "name": "mcs"},
			map[string]interface{}{"containerPort": int64(22624), "name": "mcs-auth"},
		}, sha16(apiConfig))
	err = s.applyHAProxyDeployment(ctx, clusterNs, deployGVR, apiDeploy)
	if err != nil {
		return fmt.Errorf("applying haproxy-api deployment: %w", err)
	}

	// --- Ingress HAProxy (ports 443 + 80) ---
	ingressDeployName := nc.Spec.ClusterName + "-haproxy-ingress"
	ingressNADAnnotation := fmt.Sprintf(`[{"name":"%s","ips":["%s/%d"]}]`, nadName, nc.Spec.ExternalAccess.IngressIP, prefix)
	ingressLabels := map[string]interface{}{
		"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
		"oct-shift-on-shift-virt/component": "haproxy-ingress",
	}
	ingressDeploy := s.buildHAProxyDeployment(ingressDeployName, clusterNs, saName, ingressConfigName, ingressNADAnnotation, ingressLabels,
		[]interface{}{
			map[string]interface{}{"containerPort": int64(443), "name": "https"},
			map[string]interface{}{"containerPort": int64(80), "name": "http"},
		}, sha16(ingressConfig))
	if err := s.applyHAProxyDeployment(ctx, clusterNs, deployGVR, ingressDeploy); err != nil {
		return fmt.Errorf("applying haproxy-ingress deployment: %w", err)
	}

	// Wait for both pods to get cUDN IPs.
	log.Info("waiting for haproxy-api pod to get cUDN IP")
	apiIP, err := s.client.WaitForDeploymentCUDNIP(ctx, clusterNs, apiDeployName, 5*time.Minute)
	if err != nil {
		return fmt.Errorf("waiting for haproxy-api cUDN IP: %w", err)
	}
	log.Info("waiting for haproxy-ingress pod to get cUDN IP")
	ingressIP, err := s.client.WaitForDeploymentCUDNIP(ctx, clusterNs, ingressDeployName, 5*time.Minute)
	if err != nil {
		return fmt.Errorf("waiting for haproxy-ingress cUDN IP: %w", err)
	}

	// Persist the REAL serving IPs in STATUS only — spec keeps the
	// user-requested VIPs untouched (writing observed cUDN leases back into
	// spec poisoned every later consumer, incl. DNS record fallbacks and the
	// node-guard env, with stale/mis-parsed addresses).
	// carry new DHCP leases, and every consumer downstream (DNS records,
	// ConfigureNodes, guard, status) must see the current truth.
	if nc.Status.APIVIPCUDN != apiIP || nc.Status.IngressVIPCUDN != ingressIP {
		nc.Status.APIVIPCUDN = apiIP
		nc.Status.IngressVIPCUDN = ingressIP
		s.updateCRStatus(ctx, nc)
	}
	log.Info("haproxy LBs deployed",
		"api_vip", apiIP, "ingress_vip", ingressIP,
		"external_api_ip", nc.Spec.ExternalAccess.APIIP,
		"external_ingress_ip", nc.Spec.ExternalAccess.IngressIP)

	return nil
}

// ensureHAProxyConfig creates or updates a HAProxy config secret. On content
// drift it rolls the consuming haproxy pods: before Ready (the only time
// phases execute) no nested node depends on the VIP yet, DNS records are
// generated later from freshly-waited cUDN IPs, and the VLAN secondary IP is
// static — so a roll is safe here and a live process reload is not needed.
func (s *StepExecutor) ensureHAProxyConfig(ctx context.Context, namespace, name, cfg string) error {
	existing, err := s.client.Clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		return s.client.CreateOpaqueSecret(ctx, namespace, name, map[string][]byte{"haproxy.cfg": []byte(cfg)})
	}
	if string(existing.Data["haproxy.cfg"]) == cfg {
		return nil
	}
	if err := s.client.UpdateSecretData(ctx, namespace, name, "haproxy.cfg", []byte(cfg)); err != nil {
		return err
	}
	// Roll itself happens via the config-sha pod-template annotation in
	// applyHAProxyDeployment (deployment-driven, no exec, no manual delete).
	_ = name
	return nil
}

// sha16 is a short stable config checksum for rollout annotations.
func sha16(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// applyHAProxyDeployment creates the deployment, or — if it exists with a
// different config checksum — patches the pod-template annotation, which
// makes the Deployment roll its pods. This replaces live process reloads:
// before Ready no nested node depends on the VIPs yet, DNS records are
// generated from freshly-waited cUDN IPs afterwards, and the VLAN secondary
// address is statically annotated, so a roll is the safe, exec-free way to
// apply config changes (haproxy picks the new secret up on start).
func (s *StepExecutor) applyHAProxyDeployment(ctx context.Context, namespace string, gvr schema.GroupVersionResource, dep *unstructured.Unstructured) error {
	name, _, _ := unstructured.NestedString(dep.Object, "metadata", "name")
	resource := s.client.DynamicClient.Resource(gvr).Namespace(namespace)
	existing, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		_, cerr := resource.Create(ctx, dep, metav1.CreateOptions{})
		if cerr != nil && !strings.Contains(cerr.Error(), "already exists") {
			return cerr
		}
		return nil
	}
	want, _, _ := unstructured.NestedString(dep.Object, "spec", "template", "metadata", "annotations", "sos.octools.io/config-sha")
	have, _, _ := unstructured.NestedString(existing.Object, "spec", "template", "metadata", "annotations", "sos.octools.io/config-sha")
	if want != "" && want != have {
		unstructured.SetNestedField(existing.Object, want, "spec", "template", "metadata", "annotations", "sos.octools.io/config-sha")
		if _, uerr := resource.Update(ctx, existing, metav1.UpdateOptions{}); uerr != nil {
			return uerr
		}
		s.logger.WithComponent("haproxy").Info("haproxy deployment config-sha changed; rolling pods", "deployment", name, "from", have, "to", want)
	}
	return nil
}

func (s *StepExecutor) buildHAProxyDeployment(name, namespace, saName, configSecret, nadAnnotation string, labels map[string]interface{}, ports []interface{}, configSha string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
				"labels":    labels,
			},
			"spec": map[string]interface{}{
				"replicas": int64(1),
				"selector": map[string]interface{}{
					"matchLabels": labels,
				},
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels": labels,
						"annotations": map[string]interface{}{
							"k8s.v1.cni.cncf.io/networks": nadAnnotation,
							"sos.octools.io/config-sha":   configSha,
						},
					},
					"spec": map[string]interface{}{
						"serviceAccountName": saName,
						"securityContext": map[string]interface{}{
							"runAsUser":    int64(0),
							"runAsNonRoot": false,
						},
						"containers": []interface{}{
							map[string]interface{}{
								"name":  "haproxy",
								"image": "docker.io/library/haproxy:2.9-alpine",
								"ports": ports,
								"volumeMounts": []interface{}{
									map[string]interface{}{
										"name":      "config",
										"mountPath": "/usr/local/etc/haproxy",
										"readOnly":  true,
									},
								},
							},
						},
						"volumes": []interface{}{
							map[string]interface{}{
								"name": "config",
								"secret": map[string]interface{}{
									"secretName": configSecret,
								},
							},
						},
					},
				},
			},
		},
	}
}

func (s *StepExecutor) generateHAProxyConfigAPI(nc *crd.NestedCluster) string {
	var apiServers string
	for i, node := range nc.Status.Nodes {
		if node.IP == "" {
			continue
		}
		// NO health check — same reason as the MCS relay below, and proven
		// again in run 12: pod->VM L4 checks on the cUDN flap, and while
		// masters 1..n have not joined yet master0 is the ONLY live backend,
		// so a single flap empties the whole backend ("no server available")
		// and the joining masters' api-int:6443 goes dark exactly when they
		// need it. Liveness is handled by retries+redispatch in defaults: a
		// master that is not serving yet refuses instantly and the connection
		// is redispatched to one that is.
		apiServers += fmt.Sprintf("  server master%d %s:6443\n", i, node.IP)
	}

	// MCS (22623/22624) is fronted here, but its servers can NEVER be the
	// master VMs directly: host-cluster nftables REJECTS tcp/22623 unless
	// both endpoints are pod-network (haproxy pod -> master VM fails, while
	// 6443/443 are open). The MCSRelay phase points these backends at a
	// relay VM (VM->VM traffic is unrestricted) and hot-reloads this config.
	// Until then the backends exist but are empty (haproxy boots fine).
	var mcsServers, mcsAuthServers string
	if relay := nc.Status.MCSRelayIP; relay != "" {
		// NO health check on the relay: the check is issued from the haproxy
		// POD into a VM on the cUDN — pod->VM SYNs ride the hybrid OVN/netfilter
		// path and intermittently time out, which flapped the backend
		// (run 10: join fetches via the VIP got 000/000/200/000/000/200).
		// Bootstrap MCS is a single, statically-known server behind a
		// long-lived relay; a dead MCS must surface as a failed fetch the
		// initramfs retries, not as a flap window that blackholes the VIP.
		mcsServers = fmt.Sprintf("  server relay %s:12262\n", relay)
		mcsAuthServers = fmt.Sprintf("  server relay %s:12264\n", relay)
	}
	return fmt.Sprintf(`global
  maxconn 4096

defaults
  mode tcp
  # Backends are reached pod->VM over the cUDN and come up over time (a
  # joining master refuses :6443 until its apiserver starts). Health checks
  # flap on this path, so liveness is handled here instead: a failed connect
  # is retried on a DIFFERENT server (redispatch) with a short connect
  # timeout, which costs milliseconds on a refusal.
  retries 3
  option redispatch
  timeout connect 2s
  timeout client  1m
  timeout server  1m

frontend api-server
  bind *:6443
  default_backend api-server-backend

frontend api-int
  bind *:22623
  default_backend mcs-backend

frontend mcs-auth
  bind *:22624
  default_backend mcs-auth-backend

backend api-server-backend
  balance roundrobin
%s
backend mcs-backend
  balance roundrobin
%s
backend mcs-auth-backend
  balance roundrobin
%s`, apiServers, mcsServers, mcsAuthServers)
}

func (s *StepExecutor) generateHAProxyConfigIngress(nc *crd.NestedCluster) string {
	var httpsServers, httpServers string
	for i, node := range nc.Status.Nodes {
		if node.IP == "" {
			continue
		}
		httpsServers += fmt.Sprintf("  server master%d %s:443\n", i, node.IP)
		httpServers += fmt.Sprintf("  server master%d %s:80\n", i, node.IP)
	}

	return fmt.Sprintf(`global
  maxconn 4096

defaults
  mode tcp
  # Backends are reached pod->VM over the cUDN and come up over time (a
  # joining master refuses :6443 until its apiserver starts). Health checks
  # flap on this path, so liveness is handled here instead: a failed connect
  # is retried on a DIFFERENT server (redispatch) with a short connect
  # timeout, which costs milliseconds on a refusal.
  retries 3
  option redispatch
  timeout connect 2s
  timeout client  1m
  timeout server  1m

frontend ingress-https
  bind *:443
  default_backend ingress-https-backend

backend ingress-https-backend
  balance roundrobin
%s
frontend ingress-http
  bind *:80
  default_backend ingress-http-backend

backend ingress-http-backend
  balance roundrobin
%s`, httpsServers, httpServers)
}

// deployDNS is the pod-mode fallback (DNS_MODE != "vm"). The default path is
// the bastion VM — see deployBastion.
func (s *StepExecutor) deployDNS(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("dns")
	targetNs := nc.Spec.Namespace

	apiVIP := nc.Status.APIVIPCUDN
	if apiVIP == "" {
		apiVIP = nc.Spec.Network.APIVIP
	}
	ingressVIP := nc.Status.IngressVIPCUDN
	if ingressVIP == "" {
		ingressVIP = nc.Spec.Network.IngressVIP
	}
	clusterName := nc.Spec.ClusterName
	baseDomain := nc.Spec.BaseDomain
	localZone := clusterName + "." + baseDomain

	// On resume (orchestrator restart between phases) status may be empty
	// while the HAProxy pods are already up — collect live cUDN IPs directly.
	// These DHCP-assigned pod IPs are the de-facto VIPs; the wizard-supplied
	// spec.network.apiVIP/ingressVIP are never actually bound to anything and
	// MUST NOT be served in DNS (a VM querying api.<zone> would hit a dead IP,
	// possibly one DHCP later hands to a node — silent split-brain).
	// NOTE (corrected 2026-10-14): the host nftables 22623/22624 rejects are
	// SYN-match rules in OUTPUT (host/pod-originated traffic only). VM->VIP
	// MCS traffic rides the OVN pipeline and never hits netfilter — proven by
	// master-0 -> haproxy cUDN :22623 == HTTP 200 with zero exceptions. So
	// the HAProxy pod lease IS a legal MCS front; keep it authoritative. The
	// relay VM (if present, with 22623 frontends) is only a fallback VIP.
	if nc.Status.APIVIPCUDN == "" || nc.Status.IngressVIPCUDN == "" {
		if nc.Status.APIVIPCUDN == "" {
			ip, err := s.client.WaitForDeploymentCUDNIP(ctx, targetNs, clusterName+"-haproxy-api", 2*time.Minute)
			if err == nil {
				nc.Status.APIVIPCUDN = ip
			}
		}
		if nc.Status.IngressVIPCUDN == "" {
			ip, err := s.client.WaitForDeploymentCUDNIP(ctx, targetNs, clusterName+"-haproxy-ingress", 2*time.Minute)
			if err == nil {
				nc.Status.IngressVIPCUDN = ip
			}
		}
	}
	if nc.Status.APIVIPCUDN != "" {
		apiVIP = nc.Status.APIVIPCUDN
	} else if nc.Status.MCSRelayIP != "" {
		apiVIP = nc.Status.MCSRelayIP
	}
	if nc.Status.IngressVIPCUDN != "" {
		ingressVIP = nc.Status.IngressVIPCUDN
	}

	if apiVIP == "" || ingressVIP == "" {
		return fmt.Errorf("VIPs not available: apiVIP=%q ingressVIP=%q (DeployHAProxy must run first)", apiVIP, ingressVIP)
	}
	nc.Status.APIVIPCUDN = apiVIP
	nc.Status.IngressVIPCUDN = ingressVIP

	dnsScript := s.generateDNSScript(apiVIP, ingressVIP, localZone, nil)

	configMapName := clusterName + "-dns-script"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName,
			Namespace: targetNs,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   clusterName,
				"oct-shift-on-shift-virt/component": "dns",
			},
		},
		Data: map[string]string{
			"dns.py": dnsScript,
		},
	}
	_, err := s.client.Clientset.CoreV1().ConfigMaps(targetNs).Create(ctx, cm, metav1.CreateOptions{})
	if err != nil && strings.Contains(err.Error(), "already exists") {
		// Update path: phase retries must pick up script fixes (e.g. EDNS-safe
		// replies) instead of silently keeping a stale broken script.
		if _, uerr := s.client.Clientset.CoreV1().ConfigMaps(targetNs).Update(ctx, cm, metav1.UpdateOptions{}); uerr != nil {
			return fmt.Errorf("updating dns configmap: %w", uerr)
		}
	} else if err != nil {
		return fmt.Errorf("creating dns configmap: %w", err)
	}

	// anyuid SCC for the DNS pod: the UBI python-311 image runs as UID 1001
	// and cannot bind :53 (installer hosts' stub resolver speaks port 53
	// only). capabilities.add NET_BIND_SERVICE is not an option — it fails
	// anyuid validation and admission silently falls back to restricted-v2.
	// Needs SA + ClusterRoleBinding (an `oc adm policy ... -n ns` style
	// namespaced RoleBinding does NOT work for SCCs) + explicit runAsUser: 0.
	dnsSA := clusterName + "-dns"
	ownerLabels := map[string]string{"oct-shift-on-shift-virt/cluster": clusterName}
	if err := s.client.CreateServiceAccount(ctx, targetNs, dnsSA, ownerLabels); err != nil {
		return fmt.Errorf("creating dns service account: %w", err)
	}
	if err := s.client.CreateClusterRoleBinding(ctx, "sos-dns-anyuid-"+clusterName, "system:openshift:scc:anyuid", dnsSA, targetNs, ownerLabels); err != nil {
		return fmt.Errorf("granting anyuid SCC to dns: %w", err)
	}

	deployGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	deployName := clusterName + "-dns"
	selectorLabels := map[string]interface{}{
		"app": deployName,
	}
	dnsLabels := map[string]interface{}{
		"app":                               deployName,
		"oct-shift-on-shift-virt/cluster":   clusterName,
		"oct-shift-on-shift-virt/component": "dns",
	}

	replicas := int64(1)
	dnsDeploy := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]interface{}{
				"name":      deployName,
				"namespace": targetNs,
				"labels":    dnsLabels,
			},
			"spec": map[string]interface{}{
				"replicas": replicas,
				"selector": map[string]interface{}{
					"matchLabels": selectorLabels,
				},
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels": dnsLabels,
						"annotations": map[string]interface{}{
							// roll DNS pods whenever the served zone
							// changes (records embed live haproxy cUDN
							// leases); python reads its script only
							// at startup. Correct position: pod
							// TEMPLATE metadata, not the pod spec.
							"sos.octools.io/script-sha": sha16(dnsScript),
						},
					},
					"spec": map[string]interface{}{
						"serviceAccountName": dnsSA,
						"containers": []interface{}{
							map[string]interface{}{
								"name":  "dns",
								"image": "registry.access.redhat.com/ubi9/python-311:latest",
								"command": []interface{}{
									"python3", "/scripts/dns.py",
								},
								// runAsUser: 0 is REQUIRED (bind :53). Do NOT add
								// capabilities — anyuid rejects capability
								// additions and the pod silently lands on
								// restricted-v2, still unable to bind :53.
								"securityContext": map[string]interface{}{
									"runAsUser": int64(0),
								},
								"ports": []interface{}{
									map[string]interface{}{
										"containerPort": int64(53),
										"name":          "dns-udp",
										"protocol":      "UDP",
									},
									map[string]interface{}{
										"containerPort": int64(53),
										"name":          "dns-tcp",
										"protocol":      "TCP",
									},
								},
								"volumeMounts": []interface{}{
									map[string]interface{}{
										"name":      "scripts",
										"mountPath": "/scripts",
										"readOnly":  true,
									},
								},
							},
						},
						"volumes": []interface{}{
							map[string]interface{}{
								"name": "scripts",
								"configMap": map[string]interface{}{
									"name": configMapName,
								},
							},
						},
					},
				},
			},
		},
	}

	// create-or-update: a retried phase must apply the current template even
	// if an outdated one exists (e.g. pre-fix pod listening on 5353 only).
	existing, err := s.client.DynamicClient.Resource(deployGVR).Namespace(targetNs).Get(ctx, deployName, metav1.GetOptions{})
	if err == nil {
		dnsDeploy.SetResourceVersion(existing.GetResourceVersion())
		_, err = s.client.DynamicClient.Resource(deployGVR).Namespace(targetNs).Update(ctx, dnsDeploy, metav1.UpdateOptions{})
	} else if apierrors.IsNotFound(err) {
		_, err = s.client.DynamicClient.Resource(deployGVR).Namespace(targetNs).Create(ctx, dnsDeploy, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("applying dns deployment: %w", err)
	}

	svcGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	svcName := clusterName + "-dns"
	dnsSvc := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name":      svcName,
				"namespace": targetNs,
				"labels": map[string]interface{}{
					"oct-shift-on-shift-virt/cluster":   clusterName,
					"oct-shift-on-shift-virt/component": "dns",
				},
			},
			"spec": map[string]interface{}{
				"selector": selectorLabels,
				"ports": []interface{}{
					map[string]interface{}{
						"name":       "dns-udp",
						"protocol":   "UDP",
						"port":       int64(53),
						"targetPort": int64(53),
					},
					map[string]interface{}{
						"name":       "dns-tcp",
						"protocol":   "TCP",
						"port":       int64(53),
						"targetPort": int64(53),
					},
				},
			},
		},
	}

	_, err = s.client.DynamicClient.Resource(svcGVR).Namespace(targetNs).
		Create(ctx, dnsSvc, metav1.CreateOptions{})
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("creating dns service: %w", err)
	}

	log.Info("waiting for DNS pod to become ready", "deployment", deployName)
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		deploy, err := s.client.DynamicClient.Resource(deployGVR).Namespace(targetNs).
			Get(ctx, deployName, metav1.GetOptions{})
		if err == nil {
			readyReplicas, _, _ := unstructured.NestedInt64(deploy.Object, "status", "readyReplicas")
			if readyReplicas >= 1 {
				// Guard: SCC admission caches ClusterRoleBinding grants for
				// ~1min. A pod admitted before the grant propagates lands on
				// restricted-v2, the script logs "could not bind :53" but the
				// container still runs on :5353 — ready AND broken. Detect via
				// the scc annotation and force recreation.
				if scc, bad := s.podWithWrongSCC(ctx, targetNs, "app="+deployName, "anyuid"); bad != "" {
					_ = s.client.Clientset.CoreV1().Pods(targetNs).Delete(ctx, bad, metav1.DeleteOptions{})
					log.Info("DNS pod admitted on wrong SCC, recreating (SCC grant cache lag)", "pod", bad, "scc", scc)
					time.Sleep(5 * time.Second)
					continue
				}
				log.Info("DNS server ready",
					"service", svcName+"."+targetNs+".svc.cluster.local",
					"api_record", "api."+localZone+" -> "+apiVIP,
					"ingress_wildcard", "*.apps."+localZone+" -> "+ingressVIP)

				// Collect the DNS pod's cUDN IP: VMs must use it as their
				// resolver (ConfigureNodes phase pins it via nmcli).
				dnsIP, dnsErr := s.client.WaitForDeploymentCUDNIP(ctx, targetNs, deployName, 30*time.Second)
				if dnsErr != nil {
					log.Info("DNS pod cUDN IP not available; VMs will not have DNS in NMState config", "error", dnsErr.Error())
				} else {
					nc.Spec.Network.DNSIP = dnsIP
					nc.Status.DNSIPCUDN = dnsIP
					log.Info("DNS pod cUDN IP collected", "ip", dnsIP)
				}
				return nil
			}
		}
		time.Sleep(3 * time.Second)
	}

	return fmt.Errorf("timeout waiting for DNS deployment %s to become ready", deployName)
}

// podWithWrongSCC returns the name of the first Running+Ready pod matching
// selector whose admitted SCC differs from want ("" if all match).
func (s *StepExecutor) podWithWrongSCC(ctx context.Context, namespace, selector, want string) (string, string) {
	pods, err := s.client.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return "", ""
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		scc := pod.Annotations["openshift.io/scc"]
		if scc != "" && scc != want {
			return scc, pod.Name
		}
	}
	return "", ""
}

// generateDNSScript renders dns.py. extra adds A records outside the nested
// zone (host-route names -> nested ingress, see hostRouteDNSRecords).
func (s *StepExecutor) generateDNSScript(apiVIP, ingressVIP, localZone string, extra map[string]string) string {
	var extraLines strings.Builder
	names := make([]string, 0, len(extra))
	for n := range extra {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(&extraLines, "    %q: %q,\n", strings.ToLower(strings.TrimSuffix(n, "."))+".", extra[n])
	}
	return strings.Replace(s.renderDNSScript(apiVIP, ingressVIP, localZone), "#SOS_EXTRA_RECORDS#\n", extraLines.String(), 1)
}

func (s *StepExecutor) renderDNSScript(apiVIP, ingressVIP, localZone string) string {
	return fmt.Sprintf(`#!/usr/bin/env python3
"""Authoritative DNS for a nested OCP cluster (SOS).
Listens on :53 AND :5353 (UDP+TCP). OCP installer hosts' stub resolver can
only talk to port 53 — a non-standard port in resolv.conf is silently ignored.
Requires root (anyuid SCC + runAsUser: 0 on the pod) to bind :53.
Replies must be byte-exact: glibc tolerates trailing bytes in the question
section, Go's resolver (assisted-agent) discards such replies as malformed.
"""

import socketserver, struct, sys, traceback

RECORDS = {
    "api.%[3]s.":     "%[1]s",
    "api-int.%[3]s.": "%[1]s",
#SOS_EXTRA_RECORDS#
}

WILDCARD_SUFFIX = ".apps.%[3]s."
WILDCARD_IP = "%[2]s"
LOCAL_ZONE = "%[3]s."
UPSTREAM = "172.30.0.10"
UPSTREAM_PORT = 53

def build_response(query, qname_lower, qtype):
    """Return a minimal DNS response bytes or None to forward."""
    # Only A queries get answers — but a non-A query (AAAA, SRV, ...) for a
    # name INSIDE our zone must still be answered NOERROR/empty. Silently
    # dropping it starves glibc's happy-eyeballs AAAA probe until its
    # timeout, which made every guest getent call take 20+ seconds.
    if qtype != 1:
        if qname_lower.endswith(LOCAL_ZONE):
            return _empty_answer(query)
        return None  # forward other types upstream

    ip = RECORDS.get(qname_lower)
    if ip is None and qname_lower.endswith(WILDCARD_SUFFIX):
        ip = WILDCARD_IP

    if ip is None:
        if qname_lower.endswith(LOCAL_ZONE):
            return _nxdomain(query)
        return None  # forward

    parts = ip.split(".")
    rdata = struct.pack("BBBB", *[int(p) for p in parts])
    # Build answer: pointer to qname in question (0xc00c), type A, class IN, TTL 60
    answer = b"\xc0\x0c" + struct.pack(">HHIH", 1, 1, 60, 4) + rdata

    header = query[:2]  # keep ID
    flags = 0x8400  # QR=1, AA=1, RCODE=0
    header += struct.pack(">HHHHH", flags, 1, 1, 0, 0)
    # question section: ONLY name+qtype+qclass — copying query[12:] would
    # carry EDNS OPT records while ARCOUNT says 0 -> Go resolver rejects it.
    _, qend = parse_qname(query, 12)
    q_section = query[12:qend + 4]
    return header + q_section + answer

def _nxdomain(query):
    header = query[:2] + struct.pack(">HHHHH", 0x8403, 1, 0, 0, 0)
    _, qend = parse_qname(query, 12)
    return header + query[12:qend + 4]

def _empty_answer(query):
    # NOERROR + ANCOUNT=0: the correct reply for a name we DO own that has no
    # record of the requested type (AAAA on an IPv4-only zone, SRV, ...).
    # This function was referenced but never defined, so every such query
    # raised NameError inside the handler and NOTHING was sent back. A silent
    # drop is far worse than an empty answer: curl/Go/kubelet resolve with
    # AF_UNSPEC (A + AAAA in parallel) and block until their own timeout, so
    # api-int became unresolvable for everything except glibc's slow fallback
    # path — which is why getent looked fine while the masters could never
    # join (run 12/13: AAAA = 5s timeout, A = 0.01s).
    header = query[:2] + struct.pack(">HHHHH", 0x8400, 1, 0, 0, 0)
    _, qend = parse_qname(query, 12)
    return header + query[12:qend + 4]

def forward(data):
    import socket
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.settimeout(3)
    try:
        sock.sendto(data, (UPSTREAM, UPSTREAM_PORT))
        resp, _ = sock.recvfrom(4096)
        return resp
    except Exception:
        return _nxdomain(data)
    finally:
        sock.close()

def parse_qname(data, offset):
    labels = []
    while True:
        length = data[offset]
        if length == 0:
            offset += 1
            break
        offset += 1
        labels.append(data[offset:offset+length].decode())
        offset += length
    return ".".join(labels) + ".", offset

class DNSHandler(socketserver.BaseRequestHandler):
    def handle(self):
        if isinstance(self.request, tuple):
            data, sock = self.request
        else:
            data = self.request.recv(1024)
            sock = self.request

        if len(data) < 12:
            return

        try:
            qname, offset = parse_qname(data, 12)
        except (IndexError, ValueError):
            return
        qtype = struct.unpack(">H", data[offset:offset+2])[0]

        # NEVER let an exception turn into a silent drop: a dropped reply
        # costs every client its full resolver timeout and reads like a
        # network fault (see _empty_answer). SERVFAIL fails fast instead.
        try:
            resp = build_response(data, qname.lower(), qtype)
            if resp is None:
                resp = forward(data)
        except Exception:
            traceback.print_exc()
            resp = data[:2] + struct.pack(">HHHHH", 0x8402, 1, 0, 0, 0) + data[12:offset + 4]

        if isinstance(self.request, tuple):
            sock.sendto(resp, self.client_address)
        else:
            # TCP DNS: 2-byte big-endian length prefix before the message
            sock.sendall(struct.pack(">H", len(resp)) + resp)

class ThreadedUDPServer(socketserver.ThreadingMixIn, socketserver.UDPServer):
    allow_reuse_address = True

class ThreadedTCPServer(socketserver.ThreadingMixIn, socketserver.TCPServer):
    allow_reuse_address = True

if __name__ == "__main__":
    import threading
    bound = []
    for port in (53, 5353):
        try:
            udp = ThreadedUDPServer(("0.0.0.0", port), DNSHandler)
            tcp = ThreadedTCPServer(("0.0.0.0", port), DNSHandler)
        except OSError as e:
            print(f"could not bind :{port}: {e}", flush=True)
            continue
        threading.Thread(target=udp.serve_forever, daemon=True).start()
        threading.Thread(target=tcp.serve_forever, daemon=True).start()
        bound.append(port)
    if not bound:
        sys.exit(1)  # e.g. UID 1001 without anyuid -> cannot bind :53
    print(f"DNS listening on {bound} (zone={LOCAL_ZONE})", flush=True)
    threading.Event().wait()
`, apiVIP, ingressVIP, localZone)
}

// installSecrets reads the pull secret and the authorised SSH key(s) for the
// install-config from the Secrets CreateSecrets always writes in the cluster
// namespace, by their fixed names: after an orchestrator restart the spec has
// neither the pull secret nor what CreateSecrets set in memory, and
// spec.sshKeyRef/pullSecretRef hold whatever the user sent. A missing Secret
// is an error: an ISO without the automation key would only fail at
// ConfigureNodes.
func (s *StepExecutor) installSecrets(ctx context.Context, nc *crd.NestedCluster) (pullSecret, sshKey []byte, err error) {
	clusterNs := nc.Spec.Namespace
	pullSecret, err = s.client.GetSecretData(ctx, clusterNs, pullSecretNameFor(nc), ".dockerconfigjson")
	if err != nil {
		return nil, nil, fmt.Errorf("getting pull secret: %w", err)
	}
	sshKey, err = s.client.GetSecretData(ctx, clusterNs, sshSecretNameFor(nc), "ssh-publickey")
	if err != nil {
		return nil, nil, fmt.Errorf("getting SSH key: %w", err)
	}
	return pullSecret, sshKey, nil
}

func (s *StepExecutor) generateISO(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("installer")
	crNs := nc.Namespace           // CR namespace (has internet access)
	clusterNs := nc.Spec.Namespace // cluster namespace (cUDN, no internet)
	// A new ISO means new install state: on an installed cluster it would
	// overwrite <cluster>-installer-state and could reach no node anyway.
	if installed, err := s.clusterInstalled(ctx, nc); err != nil || installed {
		if installed {
			log.Info("cluster is already installed (kubeconfig secret present); no new ISO is generated")
		}
		return err
	}

	var hosts []installer.HostConfig
	for _, node := range nc.Status.Nodes {
		hosts = append(hosts, installer.HostConfig{
			Name: node.Name,
			Role: node.Role,
			MAC:  node.MAC,
			IP:   node.IP, // DHCP-assigned IP from CollectIPs phase
		})
	}

	pullSecret, sshKey, err := s.installSecrets(ctx, nc)
	if err != nil {
		return err
	}

	// The release to install: spec.ocpVersion ("4.22" = newest 4.22.z)
	// resolved once and pinned by digest in the status, so a re-run of this
	// phase installs the same release even after a newer one ships.
	if nc.Status.ReleaseImage == "" {
		rel, err := release.Default.ResolveFor(ctx, nc.Spec.Dist(), nc.Spec.OCPVersion)
		if err != nil {
			return fmt.Errorf("resolving %s %q: %w", nc.Spec.Dist().Product(), nc.Spec.OCPVersion, err)
		}
		nc.Status.ReleaseVersion = rel.Version
		nc.Status.ReleaseImage = rel.Image
		s.updateCRStatus(ctx, nc)
	}
	log.Info("installing "+nc.Spec.Dist().Product()+" release", "requested", nc.Spec.OCPVersion,
		"version", nc.Status.ReleaseVersion, "image", nc.Status.ReleaseImage)

	installConfig := installer.GenerateInstallConfig(nc.Spec, hosts, string(pullSecret), string(sshKey))
	if nc.Spec.InstallConfigOverrides != "" {
		installConfig = nc.Spec.InstallConfigOverrides
		// The preview API uses literal "<PULL_SECRET>" and "<SSH_KEY>" placeholders
		// so secrets don't leak to the browser. Replace them with actual values.
		installConfig = strings.ReplaceAll(installConfig, "<PULL_SECRET>", installer.EscapeSingleQuotes(string(pullSecret)))
		// The wizard's override template carries `sshKey: '<SSH_KEY>'`. When
		// the value holds MORE THAN ONE key (the user's plus the generated
		// automation key) a plain substitution would put a newline inside
		// single quotes = invalid YAML, so replace the whole line with a
		// block scalar instead.
		installConfig = sshKeyLineRe.ReplaceAllString(installConfig, installer.SSHKeyYAML(string(sshKey)))
		installConfig = strings.ReplaceAll(installConfig, "<SSH_KEY>", string(sshKey))
	}

	// Always use the generated agent-config which includes DHCP-assigned
	// IPs, MACs, and interfaces discovered during CollectIPs. The preview
	// API cannot include these (IPs/MACs are unknown at preview time), so
	// agentConfigOverrides from the UI will be missing critical fields like
	// interfaces and rendezvousIP. We ignore the override for agent-config.
	agentConfig := installer.GenerateAgentConfig(nc.Spec, hosts)

	// The IPs are reserved allocations now (preseeded IPAMClaims, verified at
	// CollectIPs), so master-0 == rendezvous is DETERMINISTIC. Record it up
	// front: the waitBootstrap phase then skips its opportunistic :8090
	// probe, and configure-nodes' mismatch repair can only ever be a
	// no-op confirmation.
	if len(hosts) > 0 {
		nc.Status.RendezvousIP = hosts[0].IP
		nc.Status.RendezvousNode = hosts[0].Name
	}

	sanitizedInstallConfig := installConfig
	sanitizedInstallConfig = strings.ReplaceAll(sanitizedInstallConfig, string(pullSecret), "<PULL_SECRET>")
	if len(sshKey) > 0 {
		sanitizedInstallConfig = strings.ReplaceAll(sanitizedInstallConfig, string(sshKey), "<SSH_KEY>")
	}
	nc.Status.InstallConfig = sanitizedInstallConfig
	nc.Status.AgentConfig = agentConfig
	s.updateCRStatus(ctx, nc)
	log.Info("stored sanitized install-config and agent-config in CR status")

	configData := map[string][]byte{
		"install-config.yaml": []byte(installConfig),
		"agent-config.yaml":   []byte(agentConfig),
		// For `oc adm release extract`; the same secret is already inside
		// install-config.yaml in this Secret.
		"pull-secret.json": pullSecret,
	}
	// Calico/Cilium: the plugin's manifests ride in the same Secret
	// (cni-*.yaml keys, ~50 KB) and the Job copies them into openshift/,
	// which the agent installer hands to assisted-service as custom manifests.
	cniManifests, err := cni.Manifests(cni.Params{
		NetworkType:        nc.Spec.Network.NetworkType,
		Version:            nc.Spec.Network.CNIVersion,
		ClusterName:        nc.Spec.ClusterName,
		BaseDomain:         nc.Spec.BaseDomain,
		ClusterNetworkCIDR: nc.Spec.Network.PodCIDR(),
		DNSServerIP:        nc.Status.DNSIPCUDN,
	})
	if err != nil {
		return fmt.Errorf("rendering network plugin manifests: %w", err)
	}
	for name, data := range cniManifests {
		configData[name] = data
	}
	if len(cniManifests) > 0 {
		log.Info("network plugin manifests added", "networkType", nc.Spec.Network.NetworkType,
			"version", cni.ResolveVersion(nc.Spec.Network.NetworkType, nc.Spec.Network.CNIVersion), "files", len(cniManifests))
	}
	if err := s.client.CreateOpaqueSecret(ctx, crNs, nc.Spec.ClusterName+"-install-config", configData); err != nil {
		return fmt.Errorf("storing install configs: %w", err)
	}

	pvcName := nc.Spec.ClusterName + "-installer"
	if err := s.client.CreatePVC(ctx, crNs, pvcName, nc.Spec.StorageClassName, "5Gi"); err != nil {
		return fmt.Errorf("creating installer PVC: %w", err)
	}

	jobName := nc.Spec.ClusterName + "-generate-iso"
	backoffLimit := int32(0)
	deadline := int64(1800)

	isoJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: crNs,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
				"oct-shift-on-shift-virt/component": "generate-iso",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:            "installer",
							Image:           "quay.io/openshift-community-tools/sos-installer-helper:4.22",
							ImagePullPolicy: corev1.PullAlways,
							Env: []corev1.EnvVar{
								{Name: "HOME", Value: "/tmp"},
								// persistent nested DNS (VM-first); baked as a
								// nameserver= karg into the live ISO.
								{Name: "DNS_IP", Value: nc.Status.DNSIPCUDN},
								// how many hosts sos-installer-args waits for
								// before patching (see the ISO surgery below).
								{Name: "HOST_COUNT", Value: strconv.Itoa(len(nc.Status.Nodes))},
								{Name: "RELEASE_IMAGE", Value: nc.Status.ReleaseImage},
							},
							Command: []string{"/bin/bash", "-c"},
							Args: []string{`set -ex
# openshift-install from the release being installed: extracted binaries
# have that payload pinned (by digest), so ISO, agent and release match. The
# binary baked into this image is only the fallback for an empty RELEASE_IMAGE.
if [ -n "${RELEASE_IMAGE:-}" ]; then
  mkdir -p /tmp/bin
  n=0
  until oc adm release extract -a /secrets/pull-secret.json --command=openshift-install --to=/tmp/bin "$RELEASE_IMAGE"; do
    n=$((n+1)); [ "$n" -ge 3 ] && { echo "cannot extract openshift-install from $RELEASE_IMAGE"; exit 43; }
    sleep 30
  done
  export PATH=/tmp/bin:$PATH
  # The wait-for Jobs run this image: the cluster namespace has no internet.
  rm -f /output/installer-image
  oc adm release info -a /secrets/pull-secret.json --image-for=installer "$RELEASE_IMAGE" > /output/installer-image.tmp
  mv /output/installer-image.tmp /output/installer-image
fi
openshift-install version
mkdir -p /output/config
cp /secrets/install-config.yaml /output/config/
cp /secrets/agent-config.yaml /output/config/
# Third-party network plugin (Calico/Cilium) manifests, if any. Copied again
# before every attempt: a failed attempt clears the install dir.
copy_cni() {
  if ls /secrets/cni-*.yaml >/dev/null 2>&1; then
    mkdir -p /output/config/openshift
    cp /secrets/cni-*.yaml /output/config/openshift/
    ls /output/config/openshift/
  fi
}
copy_cni

echo "Generating agent ISO..."
# Registry flakes (quay 502s on release layers) are transient; the whole
# generation is idempotent inside this fresh PVC dir, so retry with backoff
# instead of failing the entire run on one bad gateway.
attempt=0
until openshift-install agent create image --dir=/output/config --log-level=info; do
  attempt=$((attempt+1))
  if [ "$attempt" -ge 3 ]; then echo "agent create image failed 3x"; exit 1; fi
  echo "create image failed (attempt $attempt); retrying in 90s"
  find /output/config -mindepth 1 -maxdepth 1 ! -name 'auth' ! -name 'install-config.yaml' ! -name 'agent-config.yaml' -delete || true
  sleep 90
  copy_cni
done

ISO=$(ls /output/config/*.iso | head -1)

# coreos-installer, rootless: run from the C9S AppStream rpm when the image
# lacks it (rpm2archive+tar; note the .rpm.tgz suffix — images often lack cpio).
if command -v coreos-installer >/dev/null 2>&1; then
  CI=coreos-installer
else
  mkdir -p /tmp/ci && cd /tmp/ci
  REL=https://mirror.stream.centos.org/9-stream/AppStream/x86_64/os/Packages
  curl -sL -o ci.rpm "$REL/coreos-installer-0.25.0-1.el9.x86_64.rpm"
  rpm2archive ci.rpm && tar xzf ci.rpm.tgz
  CI=$(find . -type f -name coreos-installer | head -1)
fi
test -n "$CI" || { echo "coreos-installer unavailable"; exit 41; }
"$CI" --version

if [ -n "${DNS_IP:-}" ]; then
  # (A) Post-pivot resolver gap: after the agent writes RHCOS to disk, the
  # INSTALLED system re-runs ignition in ITS OWN initramfs and fetches
  # api-int:22623/config/<role>. Only two inputs reach that stage — the
  # installed bootloader's kernel args, and /boot/coreos-firstboot-network
  # (which coreos-installer only populates when passed --copy-network;
  # without it assisted-installer skips configureFirstBootNetworking and the
  # discovery environment's NM keyfiles never reach the installed system).
  #
  # Both are written by coreos-installer during the agent install, and the
  # ONLY channel into that invocation is the per-host installer_args in
  # assisted-service (assisted-installer hands Config.InstallerArgs straight
  # to WriteImageToDisk). --append-karg and --copy-network are both on
  # assisted-service's allowedFlags.
  #
  # We set them from a systemd unit ON the rendezvous node rather than from
  # the ConfigureNodes job, because the install auto-starts within a few
  # minutes of the agents registering and an out-of-band patch loses that
  # race (observed: hosts already "installing-in-progress" by the time the
  # job's first API call lands). Ordering this unit Before= and WantedBy=
  # start-cluster-installation.service — exactly how the platform's own
  # apply-host-config.service is wired — makes it race-free by construction.
  # The unit also runs where USER_AUTH_TOKEN already lives, so no credential
  # has to be copied anywhere (the ABI REST API rejects unauthenticated
  # calls with 401).
  #
  # Rejected alternatives, all probe-disproven on 4.22: agent-config
  # kernelArguments / ignition / installerArgs / postInstallRebootCmds are
  # "unknown field"; the embedded InfraEnv manifest has no installerArgs
  # field (assisted-service's host_config.go only reads role, mac_addresses
  # and root-device-hints); and NEVER write /etc/coreos/installer.d — the
  # mere presence of a file there switches the RHCOS live image into
  # auto-install-on-boot mode, and with no dest-device its unit fails
  # seconds into boot and emergency-shells every master (run 8).
  echo "Injecting sos-installer-args.service (nameserver=$DNS_IP, --copy-network)"
  "$CI" iso ignition show "$ISO" > /tmp/agent.ign
  DNS_IP="$DNS_IP" HOST_COUNT="${HOST_COUNT:-3}" python3 - <<'PY'
import json, os, base64

dns = os.environ["DNS_IP"]
want = os.environ["HOST_COUNT"]
SCRIPT_PATH = "/usr/local/bin/sos-set-installer-args.sh"
UNIT_NAME = "sos-installer-args.service"

SCRIPT = r'''#!/bin/bash
# Pin coreos-installer args for every registered host BEFORE the cluster
# install starts, so the INSTALLED system's first-boot initramfs can resolve
# api-int (nameserver karg) and keeps the discovery network config
# (--copy-network -> /boot/coreos-firstboot-network).
set -uo pipefail
DNS_IP="@DNS_IP@"
WANT=@WANT@
BASE="http://127.0.0.1:8090/api/assisted-install/v2"
MARK=/etc/assisted/sos-installer-args.result
AUTH=(-H "Authorization: ${USER_AUTH_TOKEN:-}")
json_ids() { grep -o '"id":"[0-9a-f][0-9a-f-]\{34\}[0-9a-f]"' | cut -d'"' -f4; }

IE=""
for i in $(seq 1 60); do
    IE=$(curl -s --max-time 10 "${AUTH[@]}" "$BASE/infra-envs" | json_ids | head -1)
    [ -n "$IE" ] && break
    sleep 5
done
if [ -z "$IE" ]; then
    echo "no infra-env after 5min" | tee $MARK
    exit 0
fi
echo "infra-env $IE"

n=0
for i in $(seq 1 60); do
    n=$(curl -s --max-time 10 "${AUTH[@]}" "$BASE/infra-envs/$IE/hosts" | json_ids | wc -l)
    [ "$n" -ge "$WANT" ] && break
    sleep 10
done
echo "hosts registered: $n/$WANT"

ok=0
for h in $(curl -s --max-time 10 "${AUTH[@]}" "$BASE/infra-envs/$IE/hosts" | json_ids); do
    code=$(curl -s -o /tmp/ia.out -w '%{http_code}' --max-time 20 -X PATCH "${AUTH[@]}" \
        -H 'Content-Type: application/json' \
        -d "{\"args\":[\"--append-karg\",\"nameserver=$DNS_IP\",\"--copy-network\"]}" \
        "$BASE/infra-envs/$IE/hosts/$h/installer-args")
    # Read back from the host object: a 2xx that did not persist is exactly
    # the class of failure that cost run 10.
    if curl -s --max-time 10 "${AUTH[@]}" "$BASE/infra-envs/$IE/hosts/$h" | grep -q -- "nameserver=$DNS_IP"; then
        echo "host $h: installer_args verified (http=$code)"
        ok=$((ok+1))
    else
        echo "host $h: FAILED http=$code $(head -c 200 /tmp/ia.out)"
    fi
done
echo "installer_args applied to $ok/$n hosts" | tee $MARK
# Never block the install: degrading to the old behaviour is recoverable by
# the node-guard, a wedged start-cluster-installation.service is not.
exit 0
'''.replace("@DNS_IP@", dns).replace("@WANT@", want)

UNIT = """[Unit]
Description=Pin coreos-installer args for the nested cluster install
Requires=agent-register-infraenv.service
After=agent-register-infraenv.service apply-host-config.service
Before=start-cluster-installation.service
ConditionPathExists=/etc/assisted/node0

[Service]
Type=oneshot
RemainAfterExit=true
EnvironmentFile=/etc/assisted/rendezvous-host.env
ExecStart=%s

[Install]
WantedBy=start-cluster-installation.service
""" % SCRIPT_PATH

ign = json.load(open("/tmp/agent.ign"))
files = ign.setdefault("storage", {}).setdefault("files", [])
assert not any("installer.d" in f.get("path", "") for f in files), \
    "installer.d file present in ISO ignition (radioactive, run 8 lesson)"
# Ignition 3.x has no contents.inline — a source-less entry with
# overwrite:true hard-fails the whole config (run 7 bricked every master).
files[:] = [f for f in files if f.get("path") != SCRIPT_PATH]
files.append({
    "path": SCRIPT_PATH,
    "mode": 0o755,
    "overwrite": True,
    "contents": {"source": "data:;base64," + base64.b64encode(SCRIPT.encode()).decode()},
})
units = ign.setdefault("systemd", {}).setdefault("units", [])
units[:] = [u for u in units if u.get("name") != UNIT_NAME]
units.append({"name": UNIT_NAME, "enabled": True, "contents": UNIT})
assert not any("inline" in f.get("contents", {}) for f in files), "inline key present"
json.dump(ign, open("/tmp/agent.mod", "w"))
print("ignition edited: %s + %s (want=%s hosts)" % (SCRIPT_PATH, UNIT_NAME, want))
PY
  "$CI" iso ignition embed -f -i /tmp/agent.mod "$ISO"
  # Read-back verification of the EMBEDDED config (grep-only checks are
  # banned by the run 7/8 lessons): re-parse, decode, assert.
  "$CI" iso ignition show "$ISO" | DNS_IP="$DNS_IP" python3 -c 'import json,sys,os,base64
dns = os.environ["DNS_IP"]
ign = json.load(sys.stdin)
n = 0
for f in ign.get("storage", {}).get("files", []):
    p = f.get("path", "")
    assert "installer.d" not in p, "installer.d snuck in: " + p
    if p == "/usr/local/bin/sos-set-installer-args.sh":
        head, payload = f["contents"]["source"].split(",", 1)
        assert ";base64" in head, "script entry is not a base64 data URL"
        body = base64.b64decode(payload).decode()
        # the script carries the IP as DNS_IP="<ip>" and uses nameserver=$DNS_IP
        assert ("DNS_IP=\"" + dns + "\"") in body, "script lost its DNS pin"
        assert "--copy-network" in body and "--append-karg" in body, "script lost its args"
        assert f.get("mode") == 0o755, "script not executable: %r" % f.get("mode")
        n += 1
u = [x for x in ign.get("systemd", {}).get("units", []) if x.get("name") == "sos-installer-args.service"]
assert len(u) == 1, "unit count %d" % len(u)
assert u[0].get("enabled") is True, "unit not enabled"
assert "Before=start-cluster-installation.service" in u[0]["contents"], "unit not ordered before install"
assert n == 1, "script count %d" % n
print("read-back OK: script + enabled unit present")
' || { echo "installer-args read-back verification FAILED"; exit 42; }
  echo "sos-installer-args baked and read-back verified"

  "$CI" iso kargs modify -a "nameserver=$DNS_IP" "$ISO"
  "$CI" iso kargs show "$ISO" | grep -c "nameserver=$DNS_IP"
  echo "karg injected"
fi

ls -la /output/config/
echo "ISO generation complete"
`},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "secrets", MountPath: "/secrets", ReadOnly: true},
								{Name: "output", MountPath: "/output"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "secrets",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: nc.Spec.ClusterName + "-install-config",
								},
							},
						},
						{
							Name: "output",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: pvcName,
								},
							},
						},
					},
				},
			},
		},
	}

	if err := s.client.CreateJob(ctx, isoJob); err != nil {
		return fmt.Errorf("creating ISO generation job: %w", err)
	}

	log.Info("waiting for ISO generation job to complete", "job", jobName, "namespace", crNs)
	if err := s.client.WaitForJobCompletion(ctx, crNs, jobName, 30*time.Minute); err != nil {
		return fmt.Errorf("ISO generation failed: %w", err)
	}
	// The snapshot of the previous ISO is stale now. MountISO only takes a
	// snapshot that does not exist yet, so without this a re-generated ISO
	// never reached the nodes. Its new snapshot gets a new backend handle,
	// which tells MountISO that every node needs the new ISO. With a Retain
	// VolumeSnapshotClass the old backend snapshot stays; nothing else would
	// say so.
	if handle, content, err := s.client.RetainedContent(ctx, crNs, isoSourceSnapshot(nc)); err == nil && content != "" {
		log.Info("the previous agent ISO snapshot's content is Retain: its backend snapshot stays after this delete; delete it on the storage backend if it is not wanted",
			"content", content, "snapshotHandle", handle)
	}
	if err := s.client.DeleteVolumeSnapshot(ctx, crNs, isoSourceSnapshot(nc)); err != nil {
		return fmt.Errorf("deleting the snapshot of the previous ISO: %w", err)
	}

	log.Info("ISO generation complete, copying installer state to cluster namespace")

	stateData, err := s.readFileFromPVC(ctx, crNs, pvcName, "/data/config/.openshift_install_state.json")
	if err != nil {
		return fmt.Errorf("reading installer state from PVC: %w", err)
	}
	kubeconfigData, err := s.readFileFromPVC(ctx, crNs, pvcName, "/data/config/auth/kubeconfig")
	if err != nil {
		return fmt.Errorf("reading kubeconfig from PVC: %w", err)
	}
	kubeadminData, err := s.readFileFromPVC(ctx, crNs, pvcName, "/data/config/auth/kubeadmin-password")
	if err != nil {
		return fmt.Errorf("reading kubeadmin password from PVC: %w", err)
	}
	if nc.Status.ReleaseImage != "" {
		raw, err := s.readFileFromPVC(ctx, crNs, pvcName, "/data/installer-image")
		if err != nil {
			return fmt.Errorf("reading the release's installer image from PVC: %w", err)
		}
		img, err := parseInstallerImage(raw)
		if err != nil {
			return err
		}
		nc.Status.InstallerImage = img
		s.updateCRStatus(ctx, nc)
		log.Info("wait-for Jobs will use the release's installer image", "image", img)
	}
	if err := s.client.CreateOpaqueSecret(ctx, clusterNs, nc.Spec.ClusterName+"-installer-state", map[string][]byte{
		".openshift_install_state.json": stateData,
		"kubeconfig":                    kubeconfigData,
		"kubeadmin-password":            kubeadminData,
	}); err != nil {
		return fmt.Errorf("creating installer state secret in cluster namespace: %w", err)
	}

	// ISO is distributed to VMs via VolumeSnapshot (mountISO phase),
	// not via an HTTP server. No ISO server deployment needed.
	log.Info("ISO generation and state extraction complete")

	return nil
}

// isoSnapshotClass returns the VolumeSnapshotClass for the VM StorageClass's
// driver, or an actionable error when that storage cannot snapshot.
func (s *StepExecutor) isoSnapshotClass(ctx context.Context, storageClass string) (string, error) {
	sc, provisioner, err := s.resolveInfraStorageClass(ctx, storageClass)
	if err != nil {
		return "", err
	}
	vsc := s.resolveInfraSnapshotClass(ctx, provisioner)
	if vsc == "" {
		return "", fmt.Errorf("StorageClass %s (provisioner %s) has no VolumeSnapshotClass; the install copies the agent ISO "+
			"into the cluster namespace with a snapshot, so choose a StorageClass whose driver supports snapshots", sc, provisioner)
	}
	return vsc, nil
}

// snapshotContentName names the cluster-scoped VolumeSnapshotContent behind a
// snapshot shared into this cluster's namespace. It carries the start of the
// NestedCluster's UID, so it is new for every install: a content of an
// earlier cluster with the same name can outlive it (stuck deleting), and
// with the fixed name "<snapshot>-content" a redeploy then failed at MountISO
// (M-SOS-15).
func snapshotContentName(nc *crd.NestedCluster, snapshot string) string {
	uid := strings.ReplaceAll(string(nc.UID), "-", "")
	if len(uid) > 8 {
		uid = uid[:8]
	}
	if uid == "" {
		return snapshot + "-content"
	}
	return snapshot + "-" + uid + "-content"
}

func (s *StepExecutor) mountISO(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("installer")
	crNs := nc.Namespace
	clusterNs := nc.Spec.Namespace
	// An installed cluster boots from its disks (PostInstall ejected the ISO).
	// Re-mounting would stop its masters and, for an ISO PVC that looked
	// stale, wipe their boot sectors: a MountISO re-run on a Ready cluster
	// stopped a master that way. Nothing here can reinstall a live cluster
	// anyway (ConfigureNodes skips installed clusters), so do nothing.
	if installed, err := s.clusterInstalled(ctx, nc); err != nil || installed {
		if installed {
			log.Info("cluster is already installed (kubeconfig secret present); the ISO is not re-mounted")
		}
		return err
	}
	// The ISO reaches the cluster namespace through a VolumeSnapshot, so the
	// VM StorageClass needs a VolumeSnapshotClass for its driver. Its name
	// differs per cluster (odf-… vs ocs-… on ODF, others elsewhere): resolve
	// it, never hardcode it.
	snapshotClass, err := s.isoSnapshotClass(ctx, nc.Spec.StorageClassName)
	if err != nil {
		return err
	}
	srcPVC := nc.Spec.ClusterName + "-installer"
	blockPVC := nc.Spec.ClusterName + "-iso-block"
	snapName := isoSourceSnapshot(nc)
	dstSnapName := nc.Spec.ClusterName + "-iso"

	// Step 1: dd the ISO from the filesystem PVC to a block PVC (both in orchestrator ns)
	log.Info("converting ISO to block PVC in orchestrator namespace")
	if err := s.convertISOToBlock(ctx, crNs, srcPVC, blockPVC,
		nc.Spec.StorageClassName, nc.Spec.ClusterName); err != nil {
		return fmt.Errorf("converting ISO to block: %w", err)
	}

	// Step 2: Snapshot the block PVC
	log.Info("creating VolumeSnapshot of block PVC")
	if err := s.client.CreateVolumeSnapshot(ctx, crNs, snapName, blockPVC, snapshotClass); err != nil {
		return fmt.Errorf("creating snapshot: %w", err)
	}

	log.Info("waiting for snapshot to be ready", "volumeSnapshotClass", snapshotClass)
	_, driver, handle, err := s.client.WaitForVolumeSnapshot(ctx, crNs, snapName, 5*time.Minute)
	if err != nil {
		return fmt.Errorf("waiting for snapshot: %w", err)
	}
	log.Info("snapshot ready", "driver", driver, "handle", handle)

	// Step 3: Clone snapshot to cluster namespace
	log.Info("cloning snapshot to cluster namespace")
	if err := s.client.CloneSnapshotToNamespace(ctx, clusterNs, dstSnapName, snapshotContentName(nc, dstSnapName), driver, handle, snapshotClass); err != nil {
		return fmt.Errorf("cloning snapshot cross-namespace: %w", err)
	}

	_, _, _, err = s.client.WaitForVolumeSnapshot(ctx, clusterNs, dstSnapName, 5*time.Minute)
	if err != nil {
		return fmt.Errorf("waiting for destination snapshot: %w", err)
	}

	// Steps 4-5: give every VM an ISO PVC holding THIS ISO generation and
	// wire the cdrom.
	dstSnap, err := s.client.DynamicClient.Resource(volumeSnapshotGVR()).Namespace(clusterNs).
		Get(ctx, dstSnapName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting destination snapshot for ISO generation tag: %w", err)
	}
	return s.mountISOOnNodes(ctx, nc, dstSnap, handle)
}

// isoSourceSnapshot is the VolumeSnapshot of the agent ISO in the operator
// namespace. GenerateISO deletes it once it has written a new ISO, MountISO
// takes it, teardown deletes it.
func isoSourceSnapshot(nc *crd.NestedCluster) string {
	return nc.Spec.ClusterName + "-iso-block-snap"
}

// isoGenerationAnnotation records on an ISO PVC the ISO it holds: the backend
// snapshot handle of the ISO's source snapshot. A new ISO always gets a new
// source snapshot (GenerateISO deletes the old one), while the copy in the
// cluster namespace can be re-made on the same handle with the same ISO.
// Earlier versions recorded the UID of that copy instead.
const isoGenerationAnnotation = "sos.octools.io/iso-generation"

// isoPVCCurrent reports whether an ISO PVC holds the ISO being mounted: the
// one on backend snapshot handle, shared into the cluster namespace as snap.
// The tag decides; it is set when the PVC is created. An older tag, the UID
// of the copy the PVC was restored from, still counts when it is snap's UID.
// Versions up to 0.7.0 tagged with a separate update that often lost a
// conflict, so an untagged PVC is judged by age: created no earlier than
// snap, it can only have been restored from snap (the PVC is created once the
// snapshot is ready, and an older snapshot of that name is deleted before a
// new one exists).
func isoPVCCurrent(pvc *corev1.PersistentVolumeClaim, snap *unstructured.Unstructured, handle string) bool {
	if gen := pvc.Annotations[isoGenerationAnnotation]; gen != "" {
		return gen == handle || gen == string(snap.GetUID())
	}
	created := snap.GetCreationTimestamp()
	return !pvc.CreationTimestamp.Before(&created)
}

// mountISOOnNodes gives every node VM an ISO PVC restored from dstSnap (the
// ISO on backend snapshot handle) and wires its cdrom. A PVC that already
// holds this ISO is kept and its VM left alone. Otherwise PVC sources are
// immutable and KubeVirt rejects volume changes on running VMs, so: stop ->
// (recreate the PVC) -> ensure cdrom -> leave stopped; the PowerOn phase
// starts it.
func (s *StepExecutor) mountISOOnNodes(ctx context.Context, nc *crd.NestedCluster, dstSnap *unstructured.Unstructured, handle string) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("installer")
	clusterNs := nc.Spec.Namespace
	pvcs := s.client.Clientset.CoreV1().PersistentVolumeClaims(clusterNs)
	for _, node := range nc.Status.Nodes {
		isoPVC := node.Name + "-iso"
		nlog := log.WithNode(node.Name)
		existing, err := pvcs.Get(ctx, isoPVC, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("checking ISO PVC %s: %w", isoPVC, err)
		}
		found := err == nil
		current := found && isoPVCCurrent(existing, dstSnap, handle)
		if current && existing.DeletionTimestamp == nil {
			nlog.Info("ISO PVC already current; skipping remount")
			if err := s.client.AddISOToVM(ctx, clusterNs, node.Name, isoPVC); err != nil {
				return fmt.Errorf("ensuring ISO cdrom on %s: %w", node.Name, err)
			}
			continue
		}
		nlog.Info("mounting ISO generation: stopping VM")
		if err := s.client.SetVMPower(ctx, clusterNs, node.Name, false, 3*time.Minute); err != nil {
			return fmt.Errorf("stopping %s for ISO mount: %w", node.Name, err)
		}
		if found && !current {
			// BOOTINDEX TRAP (rootdisk bootindex 1, ISO bootindex 2): KubeVirt boots
			// rootdisk (bootindex 1) BEFORE the ISO cdrom (2). A node
			// being re-ISO'd carries a partial/failed install whose
			// stale bootloader silently wins the boot, so the freshly
			// patched ISO is never read and the retry re-boots the old
			// OS forever. Wipe the boot sectors of a rootdisk whose node
			// had an earlier ISO generation.
			if err := s.wipeRootdiskBoot(ctx, clusterNs, node.Name, nc.Spec.ClusterName); err != nil {
				return fmt.Errorf("wiping stale rootdisk on %s: %w", node.Name, err)
			}
		}
		if found {
			if derr := pvcs.Delete(ctx, isoPVC, metav1.DeleteOptions{}); derr != nil && !apierrors.IsNotFound(derr) {
				return fmt.Errorf("deleting stale ISO PVC %s: %w", isoPVC, derr)
			}
			for i := 0; i < 60; i++ {
				if _, gerr := pvcs.Get(ctx, isoPVC, metav1.GetOptions{}); apierrors.IsNotFound(gerr) {
					break
				}
				time.Sleep(2 * time.Second)
			}
		}
		// The generation tag is part of the create request: as a separate
		// update it lost conflicts, and an untagged PVC looked stale to the
		// next run, which then stopped the VM and wiped its disk.
		if err := s.client.CreatePVCFromSnapshot(ctx, clusterNs, isoPVC, dstSnap.GetName(),
			nc.Spec.StorageClassName, "5Gi", map[string]string{isoGenerationAnnotation: handle}); err != nil {
			return fmt.Errorf("creating ISO PVC for %s: %w", node.Name, err)
		}
		if err := s.client.WaitForPVCBound(ctx, clusterNs, isoPVC, 3*time.Minute); err != nil {
			return fmt.Errorf("waiting for ISO PVC %s: %w", isoPVC, err)
		}
		if err := s.client.AddISOToVM(ctx, clusterNs, node.Name, isoPVC); err != nil {
			return fmt.Errorf("attaching ISO to %s: %w", node.Name, err)
		}
		nlog.Info("ISO generation mounted and cdrom wired; PowerOn will start the VM")
	}

	return nil
}

// volumeSnapshotGVR is the snapshot API coordinates used by mountISO.
func volumeSnapshotGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}
}

// convertISOToBlock creates a block-mode PVC and copies the ISO file into it
// via dd. Runs in the orchestrator namespace to avoid permission issues.
func (s *StepExecutor) convertISOToBlock(ctx context.Context, namespace, srcPVC, dstPVC, storageClassName, clusterName string) error {
	if err := s.client.CreateBlockPVC(ctx, namespace, dstPVC, storageClassName, "5Gi"); err != nil {
		return fmt.Errorf("creating block PVC %s: %w", dstPVC, err)
	}

	jobName := dstPVC + "-dd"
	backoffLimit := int32(0)
	deadline := int64(600)

	ddJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   clusterName,
				"oct-shift-on-shift-virt/component": "iso-dd",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:    "dd",
							Image:   "docker.io/library/alpine:3.20",
							Command: []string{"/bin/sh", "-c"},
							Args:    []string{"dd if=/source/config/agent.x86_64.iso of=/dev/block bs=4M && sync"},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "source", MountPath: "/source", ReadOnly: true},
							},
							VolumeDevices: []corev1.VolumeDevice{
								{Name: "target", DevicePath: "/dev/block"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "source",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: srcPVC,
									ReadOnly:  true,
								},
							},
						},
						{
							Name: "target",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: dstPVC,
								},
							},
						},
					},
				},
			},
		},
	}

	if err := s.client.CreateJob(ctx, ddJob); err != nil {
		return fmt.Errorf("creating dd job: %w", err)
	}

	if err := s.client.WaitForJobCompletion(ctx, namespace, jobName, 10*time.Minute); err != nil {
		return fmt.Errorf("dd job failed: %w", err)
	}

	s.client.DeleteJob(ctx, namespace, jobName)
	return nil
}

// wipeRootdiskBoot zeroes the first 100Mi of a node's rootdisk PVC so the
// BIOS falls through to the ISO cdrom (bootindex 2) instead of a stale
// bootloader left by a previous partial install. Called only on ISO
// re-generation (retry) paths — the very act of re-mounting an ISO asserts
// the intent to reinstall that node. No-op when the rootdisk PVC does not
// exist yet (first mount before DataVolumes).
func (s *StepExecutor) wipeRootdiskBoot(ctx context.Context, namespace, nodeName, clusterName string) error {
	log := s.logger.WithCluster(clusterName).WithComponent("installer")
	rootPVC := nodeName + "-rootdisk"
	if _, err := s.client.Clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, rootPVC, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	log.Info("wiping stale rootdisk boot sectors before ISO re-mount", "node", nodeName, "pvc", rootPVC)

	s.client.DeleteJob(ctx, namespace, nodeName+"-rootdisk-wipe")
	jobName := nodeName + "-rootdisk-wipe"
	backoffLimit := int32(0)
	deadline := int64(300)
	wipeJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   clusterName,
				"oct-shift-on-shift-virt/component": "rootdisk-wipe",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:    "wipe",
						Image:   "docker.io/library/alpine:3.20",
						Command: []string{"/bin/sh", "-c"},
						Args:    []string{"dd if=/dev/zero of=/dev/rootdisk bs=1M count=100 conv=fsync && sync"},
						VolumeDevices: []corev1.VolumeDevice{
							{Name: "rootdisk", DevicePath: "/dev/rootdisk"},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: "rootdisk",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: rootPVC},
						},
					}},
				},
			},
		},
	}
	if err := s.client.CreateJob(ctx, wipeJob); err != nil {
		return fmt.Errorf("creating rootdisk wipe job: %w", err)
	}
	if err := s.client.WaitForJobCompletion(ctx, namespace, jobName, 5*time.Minute); err != nil {
		return fmt.Errorf("rootdisk wipe job failed: %w", err)
	}
	s.client.DeleteJob(ctx, namespace, jobName)
	return nil
}

func (s *StepExecutor) powerOn(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("power")
	clusterNs := nc.Spec.Namespace

	for i := range nc.Status.Nodes {
		node := &nc.Status.Nodes[i]
		if err := s.client.StartVM(ctx, clusterNs, node.Name); err != nil {
			return fmt.Errorf("starting VM %s: %w", node.Name, err)
		}
		node.PowerState = "On"
		node.VMStatus = "Running"
		log.WithNode(node.Name).Info("VM started via KubeVirt API")
	}

	setNodeLifecycle(nc, "ISO", "Discovering")
	s.updateCRStatus(ctx, nc)
	log.Info("all VMs started, waiting for VMIs to be ready")
	for _, node := range nc.Status.Nodes {
		if _, err := s.client.WaitForVMIReady(ctx, clusterNs, node.Name, 10*time.Minute); err != nil {
			return fmt.Errorf("waiting for VMI %s: %w", node.Name, err)
		}
	}

	return nil
}

// detectRendezvousNode polls all node IPs for port 8090 (assisted-service)
// and returns the IP of the node that responds. The agent-based installer runs
// the assisted-service only on the rendezvous node. On cUDN with DHCP, the
// rendezvousIP from agent-config may not match the actual rendezvous because
// OVN-K DHCP can reassign IPs and the agent's set-node-zero.sh has only a
// 30-second timeout for IP matching.
func (s *StepExecutor) detectRendezvousNode(ctx context.Context, nc *crd.NestedCluster) (string, string) {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("rendezvous-detect")
	configuredRendezvous := ""
	if len(nc.Status.Nodes) > 0 {
		configuredRendezvous = nc.Status.Nodes[0].IP
	}

	log.Info("polling node IPs for port 8090 (assisted-service)",
		"configured_rendezvous", configuredRendezvous,
		"node_count", len(nc.Status.Nodes))

	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			log.Info("context cancelled during rendezvous detection")
			return configuredRendezvous, ""
		}

		for _, node := range nc.Status.Nodes {
			if node.IP == "" {
				continue
			}
			conn, err := net.DialTimeout("tcp", node.IP+":8090", 3*time.Second)
			if err == nil {
				conn.Close()
				if node.IP != configuredRendezvous {
					log.Info("actual rendezvous differs from configured",
						"actual_rendezvous_ip", node.IP,
						"actual_rendezvous_node", node.Name,
						"configured_rendezvous_ip", configuredRendezvous)
				} else {
					log.Info("rendezvous confirmed",
						"ip", node.IP, "node", node.Name)
				}
				return node.IP, node.Name
			}
		}

		time.Sleep(10 * time.Second)
	}

	log.Info("rendezvous detection timed out, falling back to configured",
		"configured_rendezvous", configuredRendezvous)
	return configuredRendezvous, ""
}

func (s *StepExecutor) waitBootstrap(ctx context.Context, nc *crd.NestedCluster) error {
	waitImage, waitPull, waitPullSecrets := waitForImage(nc)
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("installer")
	clusterNs := nc.Spec.Namespace

	// Rendezvous discovery: ConfigureNodes probes :8090 from INSIDE the
	// cluster namespace; the orchestrator pod cannot cross into the UDN, so
	// detectRendezvousNode from here never works — only fall back to it when
	// ConfigureNodes recorded nothing.
	if nc.Status.RendezvousIP == "" {
		actualIP, actualNode := s.detectRendezvousNode(ctx, nc)
		if actualNode != "" {
			log.Info("detected rendezvous node", "ip", actualIP, "node", actualNode)
		}
	} else {
		log.Info("rendezvous already recorded by ConfigureNodes", "ip", nc.Status.RendezvousIP, "node", nc.Status.RendezvousNode)
	}

	jobName := nc.Spec.ClusterName + "-wait-bootstrap"
	backoffLimit := int32(0)
	deadline := int64(10800)

	waitJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: clusterNs,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
				"oct-shift-on-shift-virt/component": "wait-bootstrap",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				// These labels MUST mirror the Job's: postInstall locates the
				// finished pod by cluster+component to read the kubeconfig and
				// kubeadmin password out of its log (it deliberately does not
				// select by job-name, so a retried "-r2" job still wins).
				// Without them the nested install succeeds and PostInstall then
				// dies with "no pods found for wait-bootstrap" — run 15 reached a
				// fully healthy 34/34 nested cluster and still failed the CR.
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
						"oct-shift-on-shift-virt/component": "wait-bootstrap",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:            "wait",
							Image:           waitImage,
							ImagePullPolicy: waitPull,
							Command:         []string{"/bin/bash", "-c"},
							Args: []string{`set -ex
mkdir -p /tmp/work/config/auth
cp /state/.openshift_install_state.json /tmp/work/config/
cp /state/kubeconfig /tmp/work/config/auth/kubeconfig
cp /state/kubeadmin-password /tmp/work/config/auth/kubeadmin-password

openshift-install agent wait-for bootstrap-complete --dir=/tmp/work/config --log-level=info
echo "Bootstrap complete"
`},
							Env: []corev1.EnvVar{
								{Name: "HOME", Value: "/tmp"},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "state", MountPath: "/state", ReadOnly: true},
							},
						},
					},
					ImagePullSecrets: waitPullSecrets,
					Volumes: []corev1.Volume{
						{
							Name: "state",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: nc.Spec.ClusterName + "-installer-state",
								},
							},
						},
					},
				},
			},
		},
	}

	// CRITICAL: the installer inside this job resolves the NESTED api name
	// (api.<cluster>.<base>) which only the custom DNS pod (primary UDN) knows.
	// With host cluster DNS every API check fails name resolution and the job
	// logs "cluster bootstrap did not complete" forever, even after the cluster
	// is fully bootstrapped (proven live: r1-r3 all false-failed this way; a
	// clone with dnsPolicy None + nameserver <dns pod IP> completed in <90s).
	applyUDNDNS(waitJob, nc)

	if err := s.client.CreateJob(ctx, waitJob); err != nil {
		return fmt.Errorf("creating wait-bootstrap job: %w", err)
	}

	log.Info("waiting for bootstrap to complete", "job", jobName, "namespace", clusterNs)
	if err := s.client.WaitForJobCompletion(ctx, clusterNs, jobName, 3*time.Hour); err != nil {
		// The wait job is disposable observability: install state lives in the
		// installer-state secret. If it dies (deadline, node evict, transient
		// API unreachable) recreate it ONCE before failing the cluster —
		// proven live when r1 false-failed and r4 finished in <90s.
		if logs, lerr := s.client.JobPodLogs(ctx, clusterNs, jobName); lerr == nil {
			tail := logs
			if len(tail) > 2000 {
				tail = tail[len(tail)-2000:]
			}
			log.Error("bootstrap wait attempt 1 failed; recreating once", "job", jobName, "logsTail", tail)
		} else {
			log.Error("bootstrap wait attempt 1 failed; recreating once", "job", jobName, "error", err.Error())
		}
		_ = s.client.DeleteJob(ctx, clusterNs, jobName)
		retryName := jobName + "-r2"
		waitJob.Name = retryName
		waitJob.Labels["oct-shift-on-shift-virt/retry"] = "1"
		if err := s.client.CreateJob(ctx, waitJob); err != nil {
			return fmt.Errorf("recreating wait-bootstrap job: %w", err)
		}
		if err := s.client.WaitForJobCompletion(ctx, clusterNs, retryName, 2*time.Hour); err != nil {
			return fmt.Errorf("bootstrap wait failed after retry: %w", err)
		}
	}

	log.Info("bootstrap complete")
	setNodeLifecycle(nc, "Disk", "Installing")
	s.updateCRStatus(ctx, nc)
	return nil
}

// applyUDNDNS pins a job's pod to the cluster-namespace custom DNS server
// (cUDN IP recorded by deployDNS) and searches the nested base domain.
func applyUDNDNS(job *batchv1.Job, nc *crd.NestedCluster) {
	if nc.Status.DNSIPCUDN == "" {
		return
	}
	sp := &job.Spec.Template.Spec
	sp.DNSPolicy = corev1.DNSNone
	sp.DNSConfig = &corev1.PodDNSConfig{
		Nameservers: []string{nc.Status.DNSIPCUDN},
		Searches:    []string{nc.FQDN()},
	}
}

func (s *StepExecutor) waitInstall(ctx context.Context, nc *crd.NestedCluster) error {
	waitImage, waitPull, waitPullSecrets := waitForImage(nc)
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("installer")
	clusterNs := nc.Spec.Namespace

	jobName := nc.Spec.ClusterName + "-wait-install"
	backoffLimit := int32(0)
	deadline := int64(10800)

	waitJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: clusterNs,
			Labels: map[string]string{
				"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
				"oct-shift-on-shift-virt/component": "wait-install",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				// These labels MUST mirror the Job's: postInstall locates the
				// finished pod by cluster+component to read the kubeconfig and
				// kubeadmin password out of its log (it deliberately does not
				// select by job-name, so a retried "-r2" job still wins).
				// Without them the nested install succeeds and PostInstall then
				// dies with "no pods found for wait-install" — run 15 reached a
				// fully healthy 34/34 nested cluster and still failed the CR.
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"oct-shift-on-shift-virt/cluster":   nc.Spec.ClusterName,
						"oct-shift-on-shift-virt/component": "wait-install",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:            "wait",
							Image:           waitImage,
							ImagePullPolicy: waitPull,
							Command:         []string{"/bin/bash", "-c"},
							Args: []string{`set -ex
mkdir -p /tmp/work/config/auth
cp /state/.openshift_install_state.json /tmp/work/config/
cp /state/kubeconfig /tmp/work/config/auth/kubeconfig
cp /state/kubeadmin-password /tmp/work/config/auth/kubeadmin-password

openshift-install agent wait-for install-complete --dir=/tmp/work/config --log-level=info

# Credentials are NOT printed: postInstall reads them from the installer
# state Secret. Never echo secrets into a pod log. Only the CA bundle (public
# certificates; wait-for adds the ingress CA to it) is printed, so the stored
# kubeconfig matches what the installer produced.
set +x
echo "=== CA ==="
sed -n 's/^ *certificate-authority-data: *//p' /tmp/work/config/auth/kubeconfig | head -1
echo "=== CA END ==="
`},
							Env: []corev1.EnvVar{
								{Name: "HOME", Value: "/tmp"},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "state", MountPath: "/state", ReadOnly: true},
							},
						},
					},
					ImagePullSecrets: waitPullSecrets,
					Volumes: []corev1.Volume{
						{
							Name: "state",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: nc.Spec.ClusterName + "-installer-state",
								},
							},
						},
					},
				},
			},
		},
	}

	// See waitBootstrap: same host-DNS blindness applies to install-complete.
	applyUDNDNS(waitJob, nc)

	if err := s.client.CreateJob(ctx, waitJob); err != nil {
		return fmt.Errorf("creating wait-install job: %w", err)
	}

	log.Info("waiting for install to complete", "job", jobName, "namespace", clusterNs)
	if err := s.client.WaitForJobCompletion(ctx, clusterNs, jobName, 3*time.Hour); err != nil {
		log.Error("install wait attempt 1 failed; recreating once", "job", jobName, "error", err.Error())
		_ = s.client.DeleteJob(ctx, clusterNs, jobName)
		retryName := jobName + "-r2"
		waitJob.Name = retryName
		waitJob.Labels["oct-shift-on-shift-virt/retry"] = "1"
		if err := s.client.CreateJob(ctx, waitJob); err != nil {
			return fmt.Errorf("recreating wait-install job: %w", err)
		}
		if err := s.client.WaitForJobCompletion(ctx, clusterNs, retryName, 2*time.Hour); err != nil {
			return fmt.Errorf("install wait failed after retry: %w", err)
		}
	}

	log.Info("installation complete")
	return nil
}

// credentialsFromInstallerState reads the admin kubeconfig and kubeadmin
// password from <cluster>-installer-state (written by GenerateISO).
func (s *StepExecutor) credentialsFromInstallerState(ctx context.Context, nc *crd.NestedCluster) (string, string) {
	sec, err := s.client.Clientset.CoreV1().Secrets(nc.Spec.Namespace).Get(ctx, nc.Spec.ClusterName+"-installer-state", metav1.GetOptions{})
	if err != nil {
		return "", ""
	}
	kc := strings.TrimSpace(string(sec.Data["kubeconfig"]))
	pw := strings.TrimSpace(string(sec.Data["kubeadmin-password"]))
	if !validKubeconfig(kc) || pw == "" || strings.ContainsAny(pw, " \n") {
		return "", ""
	}
	return kc + "\n", pw
}

// validKubeconfig reports whether data parses as a kubeconfig with at least
// one cluster and one user. The installer writes it without apiVersion/kind
// (it starts with "clusters:"), so a prefix check is wrong.
func validKubeconfig(data string) bool {
	cfg, err := clientcmd.Load([]byte(data))
	return err == nil && len(cfg.Clusters) > 0 && len(cfg.AuthInfos) > 0
}

// waitInstallCABundle returns the base64 CA bundle the wait-install Job
// printed (public certificates only), or "" if absent or not certificates.
func (s *StepExecutor) waitInstallCABundle(ctx context.Context, nc *crd.NestedCluster) string {
	pods, err := s.client.Clientset.CoreV1().Pods(nc.Spec.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "oct-shift-on-shift-virt/cluster=" + nc.Spec.ClusterName + ",oct-shift-on-shift-virt/component=wait-install",
	})
	if err != nil || len(pods.Items) == 0 {
		return ""
	}
	newest := pods.Items[0]
	for _, p := range pods.Items[1:] {
		if p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}
	raw, err := s.client.Clientset.CoreV1().Pods(nc.Spec.Namespace).GetLogs(newest.Name, &corev1.PodLogOptions{}).Do(ctx).Raw()
	if err != nil {
		return ""
	}
	return parseCABundle(sectionBetween(string(raw), "=== CA ===", "=== CA END ==="))
}

// kubeconfigCA is the CA bundle for the stored admin kubeconfig: the one the
// wait-install Job printed (it adds the router CA), else the one the stored
// kubeconfig already has. A PostInstall re-run after that pod is gone used to
// rewrite the kubeconfig with the installer's CA only, dropping the router
// CA. "" keeps the installer's.
func (s *StepExecutor) kubeconfigCA(ctx context.Context, nc *crd.NestedCluster) string {
	if ca := s.waitInstallCABundle(ctx, nc); ca != "" {
		return ca
	}
	data, err := s.client.GetSecretData(ctx, nc.Spec.Namespace, nc.Spec.ClusterName+"-kubeconfig", "kubeconfig")
	if err != nil {
		return ""
	}
	cfg, err := clientcmd.Load(data)
	if err != nil || len(cfg.Clusters) != 1 {
		return ""
	}
	for _, c := range cfg.Clusters {
		return parseCABundle(base64.StdEncoding.EncodeToString(c.CertificateAuthorityData))
	}
	return ""
}

// parseCABundle accepts only base64 that decodes to PEM CERTIFICATE blocks.
func parseCABundle(b64 string) string {
	b64 = strings.TrimSpace(b64)
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(der) == 0 {
		return ""
	}
	rest := der
	n := 0
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			return ""
		}
		n++
	}
	if n == 0 || len(strings.TrimSpace(string(rest))) > 0 {
		return ""
	}
	return b64
}

// withCABundle replaces the kubeconfig's certificate-authority-data value.
func withCABundle(kubeconfig, ca string) string {
	lines := strings.Split(kubeconfig, "\n")
	for i, l := range lines {
		t := strings.TrimLeft(l, " ")
		if strings.HasPrefix(t, "certificate-authority-data:") {
			lines[i] = l[:len(l)-len(t)] + "certificate-authority-data: " + ca
			break
		}
	}
	return strings.Join(lines, "\n")
}

// credentialsFromWaitInstallLog is the legacy path: wait-install jobs from
// images before 0.4.1 printed the credentials between markers in their log.
func (s *StepExecutor) credentialsFromWaitInstallLog(ctx context.Context, nc *crd.NestedCluster) (string, string, error) {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("postinstall")
	clusterNs := nc.Spec.Namespace

	labelSelector := "oct-shift-on-shift-virt/cluster=" + nc.Spec.ClusterName + ",oct-shift-on-shift-virt/component=wait-install"
	pods, err := s.client.Clientset.CoreV1().Pods(clusterNs).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	// Fallback to the batch-assigned job-name label. By this point the nested
	// cluster is INSTALLED; losing it to a pod-labelling mismatch is the worst
	// possible trade (run 15: 34/34 operators healthy, CR Failed). Covers jobs
	// created by an older image and any future template/selector drift.
	if err != nil || len(pods.Items) == 0 {
		for _, jn := range []string{nc.Spec.ClusterName + "-wait-install-r2", nc.Spec.ClusterName + "-wait-install"} {
			byJob, jerr := s.client.Clientset.CoreV1().Pods(clusterNs).List(ctx, metav1.ListOptions{
				LabelSelector: "job-name=" + jn,
			})
			if jerr == nil && len(byJob.Items) > 0 {
				log.Info("wait-install pod found via job-name fallback (pod template labels missing)", "job", jn)
				pods, err = byJob, nil
				break
			}
		}
	}
	if err != nil || len(pods.Items) == 0 {
		return "", "", fmt.Errorf("no pods found for wait-install (selector %s, job-name fallback also empty)", labelSelector)
	}
	// Newest attempt wins (a retried job -r2 carries the authoritative output).
	newest := pods.Items[0]
	for _, p := range pods.Items[1:] {
		if p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}

	logBytes, err := s.client.Clientset.CoreV1().Pods(clusterNs).GetLogs(newest.Name, &corev1.PodLogOptions{}).Do(ctx).Raw()
	if err != nil {
		return "", "", fmt.Errorf("getting wait-install job logs: %w", err)
	}

	logStr := string(logBytes)

	// Markers are matched on the LAST occurrence before the next marker: with
	// xtrace on (older images) bash echoes its own '+ echo "=== MARKER ==="'
	// line first, and anchoring on the first hit captures that trace plus a
	// dangling quote. Belt and braces with the `set +x` now in the job script.
	kubeconfigData := sectionBetween(logStr, "=== KUBECONFIG ===", "=== KUBEADMIN ===")
	kubeadminData := sectionBetween(logStr, "=== KUBEADMIN ===", "=== DONE ===")
	// Drop any surviving shell-trace preamble: a kubeconfig always starts at
	// its first YAML key, never at a quote or a '+ cat ...' line.
	if i := strings.Index(kubeconfigData, "apiVersion:"); i > 0 {
		kubeconfigData = kubeconfigData[i:]
	}
	if kubeconfigData != "" && !strings.HasPrefix(kubeconfigData, "apiVersion:") {
		return "", "", fmt.Errorf("wait-install log did not yield a parseable kubeconfig")
	}
	if kubeadminData != "" {
		// the password is a single line; trace remnants would add more
		lines := strings.Fields(kubeadminData)
		kubeadminData = lines[len(lines)-1]
	}
	return kubeconfigData, kubeadminData, nil
}

func (s *StepExecutor) postInstall(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName).WithComponent("postinstall")
	clusterNs := nc.Spec.Namespace

	// The admin kubeconfig and kubeadmin password come from the installer
	// state Secret that GenerateISO wrote (openshift-install wait-for does not
	// change them). They used to be printed by the wait-install Job and parsed
	// out of its log, which left both readable by anyone with pods/log in the
	// namespace and in any log forwarding. The log path stays only as a
	// fallback for jobs started by older images.
	kubeconfigData, kubeadminData := s.credentialsFromInstallerState(ctx, nc)
	if kubeconfigData != "" {
		if ca := s.kubeconfigCA(ctx, nc); ca != "" {
			kubeconfigData = withCABundle(kubeconfigData, ca)
		}
	}
	if kubeconfigData == "" || kubeadminData == "" {
		k, a, err := s.credentialsFromWaitInstallLog(ctx, nc)
		if err != nil {
			return err
		}
		kubeconfigData, kubeadminData = k, a
	}
	// Never finish PostInstall without credentials: every later phase and
	// the cluster page depend on them, and a silent miss looks like success.
	if kubeconfigData == "" || kubeadminData == "" {
		return fmt.Errorf("no admin kubeconfig/kubeadmin password found (installer-state Secret %s-installer-state unusable and no legacy log markers)", nc.Spec.ClusterName)
	}

	if kubeconfigData != "" {
		secretName := nc.Spec.ClusterName + "-kubeconfig"
		if err := s.client.CreateOpaqueSecret(ctx, clusterNs, secretName, map[string][]byte{
			"kubeconfig": []byte(kubeconfigData),
		}); err != nil {
			return fmt.Errorf("creating kubeconfig secret: %w", err)
		}
		nc.Status.KubeconfigRef = secretName
	}

	if kubeadminData != "" {
		secretName := nc.Spec.ClusterName + "-kubeadmin"
		if err := s.client.CreateOpaqueSecret(ctx, clusterNs, secretName, map[string][]byte{
			"password": []byte(kubeadminData),
		}); err != nil {
			return fmt.Errorf("creating kubeadmin secret: %w", err)
		}
		nc.Status.KubeadminRef = secretName
	}

	// Eject the agent ISO from every node VM template. Left attached
	// (bootOrder 2 cdrom), any future crash-reboot falls back into the
	// discovery shell — the "installation cannot proceed" console fossil —
	// instead of the installed OS. Invisible to the running cluster.
	for _, n := range nc.Status.Nodes {
		if n.Name == "" {
			continue
		}
		if err := s.client.RemoveISOFromVM(ctx, clusterNs, n.Name); err != nil {
			log.Info("ISO eject skipped", "vm", n.Name, "error", err.Error())
		} else {
			log.Info("agent ISO ejected from VM template", "vm", n.Name)
		}
	}
	// The running instances keep the ISO until the VM restarts: restart the
	// nodes so they drop it and become live-migratable. Only then may the
	// install PodDisruptionBudget go (engine, releaseInstallPDB).
	if err := s.ejectISOFromRunningVMs(ctx, nc); err != nil {
		return fmt.Errorf("restarting the node VMs to eject the agent ISO: %w", err)
	}

	// Host-cluster exposure (Services/Endpoints/passthrough Routes).
	// Non-fatal: the nested cluster is healthy regardless; exposure can be
	// refreshed by re-running PostInstall.
	if err := s.exposeCluster(ctx, nc); err != nil {
		log.Info("exposure degraded (cluster still healthy)", "error", err.Error())
	}

	// End-to-end pod network check (non-fatal; NetworkReady condition).
	s.networkSelfTest(ctx, nc)

	nc.Status.APIEndpoint = nc.APIEndpoint()
	nc.Status.ConsoleURL = nc.ConsoleEndpoint()
	nc.Status.IngressDomain = nc.IngressWildcard()

	setNodeLifecycle(nc, "Disk", "Installed")
	log.Info("post-install complete",
		"api", nc.Status.APIEndpoint,
		"console", nc.Status.ConsoleURL)

	return nil
}

// waitForImage is the image of the wait-for Jobs: the release's own
// installer image (pulled with the cluster's pull secret; the binary must
// match the release that GenerateISO used), or the helper image for clusters
// whose ISO was generated before releases were resolved.
func waitForImage(nc *crd.NestedCluster) (string, corev1.PullPolicy, []corev1.LocalObjectReference) {
	if nc.Status.InstallerImage == "" {
		return "quay.io/openshift-community-tools/sos-installer-helper:4.22", corev1.PullAlways, nil
	}
	return nc.Status.InstallerImage, corev1.PullIfNotPresent, []corev1.LocalObjectReference{{Name: pullSecretNameFor(nc)}}
}

// parseInstallerImage validates the `oc adm release info --image-for=installer`
// output GenerateISO left on the PVC.
func parseInstallerImage(raw []byte) (string, error) {
	img := strings.TrimSpace(string(raw))
	if img == "" || strings.ContainsAny(img, " \t\n") || !strings.Contains(img, "@sha256:") {
		return "", fmt.Errorf("unexpected installer image from the release payload: %q", img)
	}
	return img, nil
}

func (s *StepExecutor) readFileFromPVC(ctx context.Context, namespace, pvcName, filePath string) ([]byte, error) {
	jobName := pvcName + "-read-" + fmt.Sprintf("%d", time.Now().Unix())
	backoffLimit := int32(0)
	deadline := int64(120)

	readJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:    "reader",
							Image:   "docker.io/library/alpine:3.20",
							Command: []string{"cat", filePath},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "data", MountPath: "/data"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "data",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: pvcName,
								},
							},
						},
					},
				},
			},
		},
	}

	if err := s.client.CreateJob(ctx, readJob); err != nil {
		return nil, err
	}
	defer s.client.DeleteJob(ctx, namespace, jobName)

	if err := s.client.WaitForJobCompletion(ctx, namespace, jobName, 2*time.Minute); err != nil {
		return nil, err
	}

	pods, err := s.client.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "job-name=" + jobName,
	})
	if err != nil || len(pods.Items) == 0 {
		return nil, fmt.Errorf("no pods found for job %s", jobName)
	}

	logs, err := s.client.Clientset.CoreV1().Pods(namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{}).Do(ctx).Raw()
	if err != nil {
		return nil, fmt.Errorf("getting logs: %w", err)
	}
	return logs, nil
}

func (s *StepExecutor) DeleteCluster(ctx context.Context, nc *crd.NestedCluster) error {
	log := s.logger.WithCluster(nc.Spec.ClusterName)
	crNs := nc.Namespace
	clusterNs := nc.Spec.Namespace
	deployGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	// Nothing to protect any more, and in a namespace the cluster did not
	// create the PDB would outlive it.
	s.deleteInstallPDB(ctx, nc)

	for _, node := range nc.Status.Nodes {
		if err := s.client.DeleteVM(ctx, clusterNs, node.Name); err != nil {
			log.Error("failed to delete VM", "node", node.Name, "error", err.Error())
		}
	}

	s.client.DynamicClient.Resource(deployGVR).Namespace(clusterNs).Delete(ctx, nc.Spec.ClusterName+"-haproxy", metav1.DeleteOptions{})
	s.client.Clientset.CoreV1().ServiceAccounts(clusterNs).Delete(ctx, nc.Spec.ClusterName+"-haproxy", metav1.DeleteOptions{})
	// anyuid grants are cluster-scoped and name the SA by namespace/name; left
	// behind, they would hand anyuid to whoever next creates that namespace.
	for _, crb := range []string{"sos-haproxy-anyuid-", "sos-ops-anyuid-", "sos-dns-anyuid-"} {
		if err := s.client.DeleteClusterRoleBinding(ctx, crb+nc.Spec.ClusterName); err != nil {
			log.Info("could not delete anyuid binding (non-fatal)", "binding", crb+nc.Spec.ClusterName, "error", err.Error())
		}
	}

	s.client.DynamicClient.Resource(deployGVR).Namespace(crNs).Delete(ctx, nc.Spec.ClusterName+"-iso-server", metav1.DeleteOptions{})

	// The API Route lives in the OPERATOR namespace, so the cluster
	// namespace cascade never touches it. Without this a deleted cluster
	// leaves a Route behind pointing at a dead backend forever (observed:
	// a route from 19:09 survived its cluster and was still present when a
	// new one was created an hour later). The shared edge proxy's own
	// config self-heals, because collectEdgeBackends rebuilds it from the
	// live NestedCluster list on the next reconcile.
	routeGVR := schema.GroupVersionResource{Group: "route.openshift.io", Version: "v1", Resource: "routes"}
	if err := s.client.DynamicClient.Resource(routeGVR).Namespace(crNs).
		Delete(ctx, nc.Spec.ClusterName+"-api", metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		log.Info("could not delete the api route (non-fatal)", "error", err.Error())
	}
	// Host routes (externalAccess.hostRoutes) also live in the operator namespace.
	s.deleteHostRoutes(ctx, nc.Spec.ClusterName)
	if nc.IsClone() {
		s.deleteSharedSnapshotContents(ctx, clusterNs)
	}

	// Clean up DNS resources (deployed in the target namespace alongside VMs)
	s.client.DynamicClient.Resource(deployGVR).Namespace(clusterNs).Delete(ctx, nc.Spec.ClusterName+"-dns", metav1.DeleteOptions{})
	svcGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	s.client.DynamicClient.Resource(svcGVR).Namespace(clusterNs).Delete(ctx, nc.Spec.ClusterName+"-dns", metav1.DeleteOptions{})
	s.client.Clientset.CoreV1().ConfigMaps(clusterNs).Delete(ctx, nc.Spec.ClusterName+"-dns-script", metav1.DeleteOptions{})

	s.client.DeleteJob(ctx, crNs, nc.Spec.ClusterName+"-generate-iso")
	s.client.DeleteJob(ctx, clusterNs, nc.Spec.ClusterName+"-wait-bootstrap")
	s.client.DeleteJob(ctx, clusterNs, nc.Spec.ClusterName+"-wait-install")

	s.client.DynamicClient.Resource(svcGVR).Namespace(crNs).Delete(ctx, nc.Spec.ClusterName+"-iso-server", metav1.DeleteOptions{})

	for _, name := range []string{
		nc.Spec.ClusterName + "-install-config",
		nc.Spec.ClusterName + "-iso-server-config",
	} {
		s.client.Clientset.CoreV1().Secrets(crNs).Delete(ctx, name, metav1.DeleteOptions{})
	}
	s.client.Clientset.CoreV1().PersistentVolumeClaims(crNs).Delete(ctx, nc.Spec.ClusterName+"-installer", metav1.DeleteOptions{})

	// Clean up snapshots (block-source snapshot lives in the operator ns and
	// is named -iso-block-snap; the old -iso-snap name never existed)
	snapName := isoSourceSnapshot(nc)
	// With a Retain VolumeSnapshotClass the ISO's backend snapshot outlives
	// this; nothing else would say so.
	if handle, content, err := s.client.RetainedContent(ctx, crNs, snapName); err == nil && content != "" {
		log.Info("the agent ISO snapshot's content is Retain: its backend snapshot stays after teardown; delete it on the storage backend if it is not wanted",
			"content", content, "snapshotHandle", handle)
	}
	s.client.DeleteVolumeSnapshot(ctx, crNs, snapName)
	// The ISO's copy in the cluster namespace and its cluster-scoped content,
	// whatever the content is called (older installs used a fixed name):
	// deleted and checked gone, so nothing is left behind for a later cluster
	// with the same name.
	if err := s.client.DeleteClonedSnapshots(ctx, clusterNs, time.Minute, nc.Spec.ClusterName+"-iso"); err != nil {
		log.Info("ISO snapshot in the cluster namespace not fully removed (non-fatal)", "error", err.Error())
	}
	s.client.Clientset.CoreV1().PersistentVolumeClaims(crNs).Delete(ctx, nc.Spec.ClusterName+"-iso-block", metav1.DeleteOptions{})

	// Cluster-scoped, so the namespace cascade misses it (nested storage).
	if err := s.client.DeleteClusterRoleBinding(ctx, pvReaderBinding(nc.Spec.ClusterName)); err != nil && !apierrors.IsNotFound(err) {
		log.Info("could not delete the CSI pv-reader binding (non-fatal)", "error", err.Error())
	}

	// Pods first, then the namespace, then the cUDN (teardown.go,
	// OCPBUGS-153526): the cUDN is never deleted while a pod attached to it
	// exists. Only delete the namespace if this cluster created it. A
	// namespace that existed before (or belongs to another cluster) is left
	// alone: deleting spec.namespace unconditionally could wipe any namespace
	// named in a CR.
	ns, err := s.client.Clientset.CoreV1().Namespaces().Get(ctx, clusterNs, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// Nothing left that could use the network.
	case err != nil:
		return fmt.Errorf("checking cluster namespace before deletion: %w", err)
	default:
		owned := k8s.NamespaceOwnedBy(ns.Labels, nc.Spec.ClusterName)
		if err := s.drainClusterNamespace(ctx, nc, owned, log); err != nil {
			return fmt.Errorf("stopping cluster workloads: %w", err)
		}
		if owned {
			if err := s.client.DeleteNamespaceForce(ctx, clusterNs, 3*time.Minute); err != nil {
				return fmt.Errorf("deleting cluster namespace (its ClusterUserDefinedNetwork is kept until it is gone): %w", err)
			}
		} else {
			log.Info("namespace not created by this cluster; leaving it in place", "namespace", clusterNs,
				"owner_label", ns.Labels[k8s.NamespaceOwnerLabel])
			// Pods that are not ours still sit on the network: keep it.
			if busy, perr := s.namespaceHasPods(ctx, clusterNs); busy {
				reason := "pods not managed by this cluster still run in the namespace"
				if perr != nil {
					reason = "could not check the namespace for pods: " + perr.Error()
				}
				log.Info("cUDN not deleted (non-fatal): "+reason, "namespace", clusterNs, "cudn", nc.Spec.ClusterName)
				log.Info("cluster resources deleted")
				return nil
			}
		}
	}

	// Only our own (labelled) cUDN is deleted; a same-named network that isn't
	// ours is left in place.
	if err := s.client.DeleteCUDN(ctx, nc.Spec.ClusterName); err != nil {
		log.Info("cUDN not deleted (non-fatal)", "error", err.Error())
	}

	log.Info("cluster resources deleted")
	return nil
}

func (s *StepExecutor) buildNodeList(nc *crd.NestedCluster) []crd.NodeNameEntry {
	if len(nc.Spec.NodeNames) > 0 {
		return nc.Spec.NodeNames
	}

	var nodes []crd.NodeNameEntry
	for i := 0; i < nc.Spec.Masters.Count; i++ {
		nodes = append(nodes, crd.NodeNameEntry{
			Name: fmt.Sprintf("%s-master-%d", nc.Spec.ClusterName, i),
			Role: "master",
		})
	}
	for i := 0; i < nc.Spec.Workers.Count; i++ {
		nodes = append(nodes, crd.NodeNameEntry{
			Name: fmt.Sprintf("%s-worker-%d", nc.Spec.ClusterName, i),
			Role: "worker",
		})
	}
	return nodes
}

func (s *StepExecutor) sizingForRole(nc *crd.NestedCluster, role string) crd.NodeSizing {
	switch role {
	case "master":
		return nc.Spec.Masters
	case "worker":
		return nc.Spec.Workers
	case "infra":
		return nc.Spec.Infra
	default:
		return nc.Spec.Workers
	}
}

func toInterfaceMap(m map[string]string) map[string]interface{} {
	result := make(map[string]interface{}, len(m))
	for k, v := range m {
		result[k] = v
	}
	return result
}

// sectionBetween returns the text between the LAST occurrence of start that
// still precedes an end marker, and that end marker. Anchoring on the last
// start defeats bash xtrace echoing the marker before the real one.
func sectionBetween(s, start, end string) string {
	endIdx := strings.Index(s, end)
	if endIdx < 0 {
		return ""
	}
	head := s[:endIdx]
	startIdx := strings.LastIndex(head, start)
	if startIdx < 0 {
		return ""
	}
	return strings.TrimSpace(head[startIdx+len(start) : endIdx])
}

// sshKeyLineRe matches the wizard override template's sshKey line so it can be
// replaced wholesale with a (possibly multi-key) block scalar.
var sshKeyLineRe = regexp.MustCompile(`(?m)^sshKey:[ \t]*'?<SSH_KEY>'?[ \t]*$`)

// setNodeLifecycle records where the nodes are in their boot/install
// lifecycle. These two fields are shown in the console's cluster detail
// table; they were written once at CreateVMs and never updated, so a fully
// installed cluster still displayed "Unknown"/"Pending" for every node.
//
// The values are deliberately coarse — they track phases the orchestrator
// actually drives, rather than claiming per-node insight it does not have.
// Empty strings leave the existing value untouched.
//
// They MUST come from the CRD enums, which are:
//
//	bootPhase:   ISO | Disk | Unknown
//	agentStatus: Pending | Discovering | Installing | Installed | Error | Unknown
//
// Anything else makes the whole status update invalid, and since every phase
// transition is written through the same call, one bad value silently freezes
// the CR: an install ran to completion while the CR still read "PowerOn",
// because each write after that point was rejected by validation.
func setNodeLifecycle(nc *crd.NestedCluster, bootPhase, agentStatus string) {
	for i := range nc.Status.Nodes {
		if bootPhase != "" {
			nc.Status.Nodes[i].BootPhase = bootPhase
		}
		if agentStatus != "" {
			nc.Status.Nodes[i].AgentStatus = agentStatus
		}
	}
}

// lifecycleCallSites records the exact values passed to setNodeLifecycle so a
// test can assert they stay inside the CRD enums.
const lifecycleCallSites = `ISO/Discovering Disk/Installing Disk/Installed`
