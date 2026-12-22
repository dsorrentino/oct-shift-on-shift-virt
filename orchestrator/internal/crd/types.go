package crd

import (
	"fmt"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/release"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	Group    = "octools.io"
	Version  = "v1alpha1"
	Resource = "nestedclusters"
	Kind     = "NestedCluster"
)

type ClusterPhase string

const (
	PhaseEmpty           ClusterPhase = ""
	PhaseCreateNamespace ClusterPhase = "CreateNamespace"
	PhaseCreateNetwork   ClusterPhase = "CreateNetwork"
	PhaseCreateSecrets   ClusterPhase = "CreateSecrets"
	PhaseCreateVMs       ClusterPhase = "CreateVMs"
	PhaseCollectIPs      ClusterPhase = "CollectIPs"
	PhaseDeployHAProxy   ClusterPhase = "DeployHAProxy"
	PhaseDeployDNS       ClusterPhase = "DeployDNS"
	PhaseGenerateISO     ClusterPhase = "GenerateISO"
	PhaseMountISO        ClusterPhase = "MountISO"
	PhasePowerOn         ClusterPhase = "PowerOn"
	PhaseConfigureNodes  ClusterPhase = "ConfigureNodes"
	PhaseMCSRelay        ClusterPhase = "MCSRelay"
	PhaseWaitBootstrap   ClusterPhase = "WaitBootstrap"
	PhaseWaitInstall     ClusterPhase = "WaitInstall"
	PhasePostInstall     ClusterPhase = "PostInstall"
	// PhasePublishRoutes publishes the API and console through host-cluster
	// Routes (opt-in, externalAccess.hostRoutes); non-fatal.
	PhasePublishRoutes ClusterPhase = "PublishRoutes"
	// ConfigureStorage exposes a host StorageClass inside the nested cluster
	// (kubevirt csi-driver, split mode). ConfigureVirtualization installs
	// OpenShift Virtualization in the nested cluster and points CDI at that
	// storage. Both are optional and non-fatal: a failure leaves the cluster
	// Ready with a False condition rather than failing the install.
	PhaseConfigureStorage        ClusterPhase = "ConfigureStorage"
	PhaseConfigureVirtualization ClusterPhase = "ConfigureVirtualization"
	PhaseReady                   ClusterPhase = "Ready"
	// Express (clone from a master). MakeMaster shuts a Ready cluster down
	// and snapshots its disks; Master is its terminal state. A clone runs
	// ClonePhaseOrder instead of PhaseOrder.
	PhaseMakeMaster ClusterPhase = "MakeMaster"
	PhaseMaster     ClusterPhase = "Master"
	// RefreshMaster boots a master, lets its certificates renew, and takes
	// new snapshots, so clones do not have to renew them on first boot.
	PhaseRefreshMaster ClusterPhase = "RefreshMaster"
	// EnableStorage adds nested storage, and optionally OpenShift
	// Virtualization, to a Ready cluster (day 2, requested through the API).
	// It runs ConfigureStorage, a rolling restart of the node VMs when
	// virtualization needs the host CPU's svm/vmx flag, and
	// ConfigureVirtualization, then returns to Ready. It is not part of an
	// install order, so a clone never re-runs FinishIsolation.
	// PhaseEnableVirtualization is the same step for a request that includes
	// OpenShift Virtualization (and so possibly a restart of every node): a
	// separate name only so the phase shown to users says what is happening.
	PhaseEnableStorage        ClusterPhase = "EnableStorage"
	PhaseEnableVirtualization ClusterPhase = "EnableVirtualization"
	PhaseCloneVMs             ClusterPhase = "CloneVMs"
	PhaseWaitCloneAPI         ClusterPhase = "WaitCloneAPI"
	PhaseSanitize             ClusterPhase = "Sanitize"
	PhaseCloneCreds           ClusterPhase = "CloneCredentials"
	PhaseFinishIsolate        ClusterPhase = "FinishIsolation"
	PhaseFailed               ClusterPhase = "Failed"
	PhaseDeleting             ClusterPhase = "Deleting"
)

var PhaseOrder = []ClusterPhase{
	PhaseCreateNamespace,
	PhaseCreateNetwork,
	PhaseCreateSecrets,
	PhaseCreateVMs,
	PhaseCollectIPs,
	// MCSRelay before DeployHAProxy: the relay only needs master IPs
	// (CollectIPs), boots while the ISO is generated, and lets HAProxy come
	// up ONE final config with MCS servers already in it — no live reload,
	// no pods/exec needed mid-install.
	PhaseMCSRelay,
	PhaseDeployHAProxy,
	PhaseDeployDNS,
	PhaseGenerateISO,
	PhaseMountISO,
	PhasePowerOn,
	PhaseConfigureNodes,
	PhaseWaitBootstrap,
	PhaseWaitInstall,
	PhasePostInstall,
	PhasePublishRoutes,
	PhaseConfigureStorage,
	PhaseConfigureVirtualization,
	PhaseReady,
}

// ClonePhaseOrder is the install path of a clone (spec.source.master): the
// disks come from the master's snapshots, so ISO, bootstrap and install are
// replaced by clone, wait and sanitize. DeployDNS runs inside PublishRoutes.
var ClonePhaseOrder = []ClusterPhase{
	PhaseCreateNamespace,
	PhaseCreateNetwork,
	PhaseCreateSecrets,
	PhaseCloneVMs,
	PhaseWaitCloneAPI,
	// PublishRoutes before Sanitize: the named certificate and the new
	// service-account issuer then land together and the API servers roll
	// out once instead of twice.
	PhasePublishRoutes,
	PhaseSanitize,
	PhaseCloneCreds,
	// Bolted on after the clone has its own credentials (the master has no
	// nested storage); both are skipped unless requested, and non-fatal.
	PhaseConfigureStorage,
	PhaseConfigureVirtualization,
	PhaseFinishIsolate,
	PhaseReady,
}

// PhasesFor returns the phase order for a cluster: clones skip the install.
func PhasesFor(nc *NestedCluster) []ClusterPhase {
	if nc.Spec.Source != nil && nc.Spec.Source.Master != "" {
		return ClonePhaseOrder
	}
	return PhaseOrder
}

type NestedCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NestedClusterSpec   `json:"spec"`
	Status            NestedClusterStatus `json:"status,omitempty"`
}

type NestedClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NestedCluster `json:"items"`
}

type NestedClusterSpec struct {
	ClusterName string `json:"clusterName"`
	BaseDomain  string `json:"baseDomain"`
	Namespace   string `json:"namespace"`
	OCPVersion  string `json:"ocpVersion"`
	// Distribution is OpenShift (empty) or OKD; it cannot change once set
	// (CEL rule in the CRD).
	Distribution     string               `json:"distribution,omitempty"`
	Topology         string               `json:"topology"`
	Masters          NodeSizing           `json:"masters"`
	Workers          NodeSizing           `json:"workers,omitempty"`
	Infra            NodeSizing           `json:"infra,omitempty"`
	NodeNames        []NodeNameEntry      `json:"nodeNames,omitempty"`
	Network          NetworkConfig        `json:"network"`
	ExternalAccess   ExternalAccessConfig `json:"externalAccess"`
	StorageClassName string               `json:"storageClassName"`
	PullSecret       string               `json:"pullSecret,omitempty"`
	// Source makes this cluster a clone of a master (Express).
	Source *ClusterSource `json:"source,omitempty"`
	SSHKey string         `json:"sshKey,omitempty"`
	// SSHPrivateKey is the optional private half of SSHKey. Required for the
	// ConfigureNodes phase (in-cluster SSH into VMs to fix DNS after boot —
	// the primary-UDN DHCP hands VMs the host cluster's CoreDNS, which is
	// unreachable from the UDN, so it must be replaced post-boot).
	SSHPrivateKey    string    `json:"sshPrivateKey,omitempty"`
	SSHPrivateKeyRef SecretRef `json:"sshPrivateKeyRef,omitempty"`
	PullSecretRef    SecretRef `json:"pullSecretRef"`
	SSHKeyRef        SecretRef `json:"sshKeyRef"`
	// Bastion controls the single helper VM (nested DNS + MCS relay + ssh).
	// With Graphical set it also gets a desktop, so the nested console can be
	// opened in a browser ON the bastion via the OpenShift VM console — the
	// bastion already resolves the nested zone, so no Route or DNS is needed.
	Bastion BastionConfig `json:"bastion,omitempty"`
	// Storage exposes a host StorageClass to the nested cluster. Virtualization
	// installs OpenShift Virtualization in the nested cluster and requires
	// Storage (enabling it implies storage).
	Storage                StorageConfig        `json:"storage,omitempty"`
	Virtualization         VirtualizationConfig `json:"virtualization,omitempty"`
	InstallConfigOverrides string               `json:"installConfigOverrides,omitempty"`
	AgentConfigOverrides   string               `json:"agentConfigOverrides,omitempty"`
}

// StorageConfig controls nested-cluster storage backed by the host.
//
// InfraStorageClassName empty means: the host's default *virtualization*
// StorageClass, else its default StorageClass — read live, never hardcoded,
// when nested storage is first configured, then kept (the CSI controller's
// driver-config) so a changed host default never moves a live cluster.
// AllowanceGi is the host storage the nested cluster may consume; it becomes
// a ResourceQuota on the cluster's namespace together with the cluster's own
// disks (and the boot images when virtualization is enabled).
type StorageConfig struct {
	Enabled               bool   `json:"enabled,omitempty"`
	InfraStorageClassName string `json:"infraStorageClassName,omitempty"`
	AllowanceGi           int    `json:"allowanceGi,omitempty"`
}

// VirtualizationConfig installs OpenShift Virtualization in the nested cluster.
type VirtualizationConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

// StorageWanted reports whether nested storage should be configured.
// Virtualization needs storage, so it implies it.
func (s NestedClusterSpec) StorageWanted() bool { return s.Storage.Enabled || s.Virtualization.Enabled }

// BastionConfig is collected by the wizard. Password is write-only: it is
// hashed into the VM's cloud-init and never stored back on the CR.
type BastionConfig struct {
	Graphical bool   `json:"graphical,omitempty"`
	Username  string `json:"username,omitempty"`
	Password  string `json:"password,omitempty"`
}

type NodeSizing struct {
	Count    int `json:"count"`
	CPUCores int `json:"cpuCores"`
	MemoryGi int `json:"memoryGi"`
	DiskGi   int `json:"diskGi"`
}

type NodeNameEntry struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type NetworkConfig struct {
	CUDNSubnet         string `json:"cudnSubnet"`
	APIVIP             string `json:"apiVIP"`
	IngressVIP         string `json:"ingressVIP"`
	ClusterNetworkCIDR string `json:"clusterNetworkCIDR,omitempty"`
	ServiceNetworkCIDR string `json:"serviceNetworkCIDR,omitempty"`
	DNSIP              string `json:"dnsIP,omitempty"`
	// NetworkType is the nested cluster's network plugin: OVNKubernetes
	// (empty, the default) or the open-source Calico or Cilium (OCP 4.22+,
	// manifests embedded in internal/cni). Fixed at install time.
	NetworkType string `json:"networkType,omitempty"`
	// CNIVersion selects the Calico/Cilium release (cni.Versions); empty
	// means the newest embedded one. Must be empty for OVNKubernetes.
	CNIVersion string `json:"cniVersion,omitempty"`
}

// DefaultClusterNetworkCIDR is the pod network when none is set.
const DefaultClusterNetworkCIDR = "10.128.0.0/14"

// PodCIDR returns the cluster (pod) network, defaulting like the CRD.
func (n NetworkConfig) PodCIDR() string {
	if n.ClusterNetworkCIDR == "" {
		return DefaultClusterNetworkCIDR
	}
	return n.ClusterNetworkCIDR
}

type ExternalAccessConfig struct {
	NADName   string `json:"nadName"`
	APIIP     string `json:"apiIP"`
	IngressIP string `json:"ingressIP"`
	// JumpboxIP gives the diagnostics jumpbox VM a second interface on the
	// NAD above with this static address (same prefix as the HAProxy
	// VIPs, PrefixLength), making it ssh-reachable from the external network. Optional:
	// empty leaves the jumpbox cUDN-only.
	JumpboxIP string `json:"jumpboxIP,omitempty"`
	// PrefixLength is the prefix of the external VLAN subnet the static
	// addresses above live in (the HAProxy pods' interfaces get <ip>/<prefix>).
	// 0 means 24, the value every earlier version hardcoded.
	PrefixLength int `json:"prefixLength,omitempty"`
	// Gateway of the external VLAN. The HAProxy pods send replies to clients
	// outside the VLAN through it; without it they answer only the VLAN
	// itself (replies left through the cluster network and never returned).
	// Required for new clusters.
	Gateway string `json:"gateway,omitempty"`
	// IPPool is the IPPool (same namespace as the NestedCluster) the addresses
	// above were picked from. Optional; when set, the API checks that NADName,
	// PrefixLength and the addresses match the pool.
	IPPool string `json:"ipPool,omitempty"`
	// HostRoutes publishes the nested API and console through Routes on the
	// host cluster (names under the host's *.apps domain), so they work
	// without DNS records for the nested domain. Needs the bastion load
	// balancer and external addresses the host nodes can reach.
	HostRoutes bool `json:"hostRoutes,omitempty"`
	// PublishAppRoutes publishes every route of the nested cluster outside
	// the system namespaces (openshift-*, kube-*) under the host's *.apps
	// (needs hostRoutes). A route opts out with
	// sos.octools.io/publish-host-route: "false".
	PublishAppRoutes bool `json:"publishAppRoutes,omitempty"`
}

// DefaultExternalPrefixLength is used when ExternalAccessConfig.PrefixLength is 0.
const DefaultExternalPrefixLength = 24

// Prefix returns the external VLAN prefix length, defaulting to 24.
func (e ExternalAccessConfig) Prefix() int {
	if e.PrefixLength == 0 {
		return DefaultExternalPrefixLength
	}
	return e.PrefixLength
}

type SecretRef struct {
	Name string `json:"name"`
}

// LoadBalancerBastion marks clusters whose API/Ingress load balancer runs on
// the bastion VM (with the external VLAN addresses on its own NIC) instead
// of the per-cluster HAProxy pods used before.
const LoadBalancerBastion = "bastion"

type NestedClusterStatus struct {
	Phase ClusterPhase `json:"phase,omitempty"`
	// LoadBalancer is "bastion" for clusters created since the bastion
	// load balancer; empty means the older HAProxy pods.
	LoadBalancer string `json:"loadBalancer,omitempty"`
	// HostConsoleURL / HostAPIURL: the nested console and API through host
	// Routes (externalAccess.hostRoutes); set by PublishRoutes.
	HostConsoleURL string `json:"hostConsoleURL,omitempty"`
	HostAPIURL     string `json:"hostAPIURL,omitempty"`
	// ReleaseVersion/ReleaseImage: the OpenShift release spec.ocpVersion
	// resolved to at GenerateISO ("4.22" -> 4.22.22, payload by digest).
	// Recorded once, so a re-run phase installs the same release.
	ReleaseVersion string `json:"releaseVersion,omitempty"`
	ReleaseImage   string `json:"releaseImage,omitempty"`
	// InstallerImage is the payload's installer image; the wait-for Jobs run
	// it (the cluster namespace cannot download a matching binary). Empty
	// for clusters installed before: they keep the helper image.
	InstallerImage string             `json:"installerImage,omitempty"`
	Message        string             `json:"message,omitempty"`
	StartedAt      *metav1.Time       `json:"startedAt,omitempty"`
	CompletedAt    *metav1.Time       `json:"completedAt,omitempty"`
	APIEndpoint    string             `json:"apiEndpoint,omitempty"`
	ConsoleURL     string             `json:"consoleURL,omitempty"`
	IngressDomain  string             `json:"ingressDomain,omitempty"`
	KubeconfigRef  string             `json:"kubeconfigSecretRef,omitempty"`
	KubeadminRef   string             `json:"kubeadminSecretRef,omitempty"`
	InstallConfig  string             `json:"installConfig,omitempty"`
	AgentConfig    string             `json:"agentConfig,omitempty"`
	Nodes          []NodeStatus       `json:"nodes,omitempty"`
	PhaseHistory   []PhaseTransition  `json:"phaseHistory,omitempty"`
	Conditions     []metav1.Condition `json:"conditions,omitempty"`
	// Actual cUDN IPs collected at runtime. spec.network.apiVIP/ingressVIP are
	// wizard-supplied wishes; the cUDN DHCP assigns the real ones to the
	// HAProxy pods, and those (not the wishes) are what DNS must serve. Spec
	// edits are not persisted by the reconcile loop, so the truth lives here.
	APIVIPCUDN     string `json:"apiVIPcUDN,omitempty"`
	IngressVIPCUDN string `json:"ingressVIPcUDN,omitempty"`
	DNSIPCUDN      string `json:"dnsIPcUDN,omitempty"`
	// RendezvousIP/Node are discovered in-cluster (assisted-service on :8090).
	RendezvousIP   string `json:"rendezvousIP,omitempty"`
	RendezvousNode string `json:"rendezvousNode,omitempty"`
	// MCSRelayIP is the cUDN IP of the MCS relay VM (see MCSRelay phase).
	MCSRelayIP string `json:"mcsRelayIP,omitempty"`
	// HostAPIRoute/HostConsoleRoute are passthrough Routes published on the
	// host cluster so the nested cluster is reachable without /etc/hosts.
	HostAPIRoute     string `json:"hostAPIRoute,omitempty"`
	HostConsoleRoute string `json:"hostConsoleRoute,omitempty"`
	// Master is set once this cluster has been turned into a master.
	Master *MasterStatus `json:"master,omitempty"`
	// AppRoutes are the nested routes published under the host's *.apps
	// (annotation sos.octools.io/publish-host-route on the nested route).
	AppRoutes []AppRoute `json:"appRoutes,omitempty"`
}

// AppRoute: a nested route (namespace/name) and its host-side URL.
type AppRoute struct {
	Source string `json:"source"`
	URL    string `json:"url"`
}

// ClusterSource: clone from a master (a NestedCluster in phase Master).
// InternalName/InternalBaseDomain are the master's: the cloned nodes keep
// the master's internal identity (DNS zone, certificates), while namespaces,
// routes and URLs use this cluster's own name.
type ClusterSource struct {
	Master             string `json:"master"`
	InternalName       string `json:"internalName,omitempty"`
	InternalBaseDomain string `json:"internalBaseDomain,omitempty"`
}

// MasterStatus is set on a cluster that was turned into a master.
type MasterStatus struct {
	// Snapshots maps each VM's root disk PVC to its VolumeSnapshot.
	Snapshots      map[string]string `json:"snapshots,omitempty"`
	ReleaseVersion string            `json:"releaseVersion,omitempty"`
	CreatedAt      *metav1.Time      `json:"createdAt,omitempty"`
	// RefreshedAt is when the snapshots were last retaken (refresh master).
	RefreshedAt *metav1.Time `json:"refreshedAt,omitempty"`
}

type NodeStatus struct {
	Name        string `json:"name"`
	Role        string `json:"role"`
	VMStatus    string `json:"vmStatus"`
	PowerState  string `json:"powerState"`
	BootPhase   string `json:"bootPhase"`
	AgentStatus string `json:"agentStatus"`
	IP          string `json:"ip,omitempty"`
	MAC         string `json:"mac,omitempty"`
}

type PhaseTransition struct {
	Phase     ClusterPhase `json:"phase"`
	StartedAt metav1.Time  `json:"startedAt"`
	EndedAt   *metav1.Time `json:"endedAt,omitempty"`
	Message   string       `json:"message"`
	Success   bool         `json:"success"`
}

// FQDN is the nested cluster's internal domain (DNS zone, certificates).
// A clone keeps its master's.
func (nc *NestedCluster) FQDN() string {
	if s := nc.Spec.Source; s != nil && s.InternalName != "" && s.InternalBaseDomain != "" {
		return s.InternalName + "." + s.InternalBaseDomain
	}
	return nc.Spec.ClusterName + "." + nc.Spec.BaseDomain
}

// MasterRefusal says why the cluster cannot become a master ("" if it can).
func (nc *NestedCluster) MasterRefusal() string {
	switch {
	case nc.IsClone():
		return "a clone cannot become a master (make the master from an installed cluster)"
	case nc.Spec.Storage.Enabled || nc.Spec.Virtualization.Enabled:
		return "clusters with nested storage or virtualization cannot become masters yet"
	case nc.Status.LoadBalancer != LoadBalancerBastion:
		return "only clusters with the bastion load balancer (0.3.0 or later) can become masters"
	}
	return ""
}

// EnableStorageRequest is a day-2 request to add nested storage and, with
// Virtualization, OpenShift Virtualization. InfraStorageClassName and
// AllowanceGi apply only when the cluster has no nested storage yet; empty or
// zero keep the same defaults as the wizard.
type EnableStorageRequest struct {
	Virtualization        bool   `json:"virtualization"`
	InfraStorageClassName string `json:"infraStorageClassName,omitempty"`
	AllowanceGi           int    `json:"allowanceGi,omitempty"`
	// RestartMode applies to virtualization: RestartRolling (default, one node
	// at a time, drained first) or RestartSimultaneous (every node stopped and
	// started together, for clusters whose downtime does not matter).
	RestartMode string `json:"restartMode,omitempty"`
}

// Restart modes for adding virtualization after install, and the annotation
// that carries the choice from the API to the orchestrator.
const (
	RestartRolling        = "rolling"
	RestartSimultaneous   = "simultaneous"
	AnnotationRestartMode = "oct-shift-on-shift-virt/virtualization-restart"
	// AnnotationDay2Pending marks a day-2 request between its spec update and
	// its phase update (RFC 3339 time), so a second request in that window is
	// refused. It expires by itself (Day2PendingTTL): no cleanup needed.
	AnnotationDay2Pending = "oct-shift-on-shift-virt/day2-request-pending"
)

// Day2PendingTTL is how long AnnotationDay2Pending blocks other requests.
const Day2PendingTTL = 2 * time.Minute

// Day2Pending reports a day-2 request that has updated the spec but not yet
// the phase (within Day2PendingTTL of now).
func (nc *NestedCluster) Day2Pending(now time.Time) bool {
	t, err := time.Parse(time.RFC3339, nc.Annotations[AnnotationDay2Pending])
	return err == nil && now.Sub(t) < Day2PendingTTL && now.Sub(t) > -Day2PendingTTL
}

// RestartModeOf returns the restart mode recorded on the cluster (rolling when
// unset or unknown).
func (nc *NestedCluster) RestartModeOf() string {
	if nc.Annotations[AnnotationRestartMode] == RestartSimultaneous {
		return RestartSimultaneous
	}
	return RestartRolling
}

// Condition types reported by the storage and virtualization steps.
const (
	ConditionStorageReady        = "StorageReady"
	ConditionVirtualizationReady = "VirtualizationReady"
)

// ConditionTrue reports whether condition t is present with status True.
func (nc *NestedCluster) ConditionTrue(t string) bool {
	for _, c := range nc.Status.Conditions {
		if c.Type == t {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

// EnableStorageRefusal says why the request cannot run on this cluster ("" if
// it can). Only a Ready cluster qualifies (a master is in phase Master and
// must stay without nested storage, see MasterRefusal). "Already enabled" is
// judged by the result conditions, not the spec flags, so a request that was
// interrupted or whose (non-fatal) step failed can simply be repeated.
func (nc *NestedCluster) EnableStorageRefusal(req EnableStorageRequest) string {
	switch {
	case nc.Status.Phase != PhaseReady:
		return fmt.Sprintf("only a Ready cluster can get nested storage or virtualization (phase %s)", nc.Status.Phase)
	case req.AllowanceGi < 0:
		return "the storage allowance cannot be negative"
	case req.RestartMode != "" && req.RestartMode != RestartRolling && req.RestartMode != RestartSimultaneous:
		return fmt.Sprintf("restartMode must be %q or %q", RestartRolling, RestartSimultaneous)
	case req.Virtualization && nc.Spec.Virtualization.Enabled && nc.ConditionTrue(ConditionVirtualizationReady):
		return nc.Spec.Dist().VirtProduct() + " is already enabled on this cluster"
	case !req.Virtualization && nc.Spec.StorageWanted() && nc.ConditionTrue(ConditionStorageReady):
		return "nested storage is already enabled on this cluster"
	}
	return ""
}

// ApplyEnableStorage changes the spec for the request. Virtualization needs
// storage, so it also turns storage on (as in the wizard); existing storage
// settings are kept.
func (nc *NestedCluster) ApplyEnableStorage(req EnableStorageRequest) {
	s := &nc.Spec
	// Storage that works keeps its settings. Storage that was requested but
	// never became ready (a failed attempt) takes the new request's class and
	// allowance, so a retry can pick a different host StorageClass (the storage
	// step reconfigures the controller and the nested StorageClass for it).
	if !s.Storage.Enabled || !nc.ConditionTrue(ConditionStorageReady) {
		s.Storage = StorageConfig{Enabled: true, InfraStorageClassName: req.InfraStorageClassName, AllowanceGi: req.AllowanceGi}
	}
	if req.Virtualization {
		s.Virtualization.Enabled = true
	}
}

// StorageSettingsApply reports whether a day-2 request's StorageClass and
// allowance are used (no working nested storage yet).
func (nc *NestedCluster) StorageSettingsApply() bool {
	return !nc.Spec.Storage.Enabled || !nc.ConditionTrue(ConditionStorageReady)
}

// NodeCount is the number of node VMs (masters, workers and infra).
func (s NestedClusterSpec) NodeCount() int { return s.Masters.Count + s.Workers.Count + s.Infra.Count }

// LastAppliedAnnotation is where `oc apply` keeps the whole applied object,
// so a NestedCluster created that way holds any secret sent in its spec there
// too (pullSecret, sshPrivateKey, bastion.password).
const LastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// IsClone reports whether the cluster is cloned from a master.
func (nc *NestedCluster) IsClone() bool { return nc.Spec.Source != nil && nc.Spec.Source.Master != "" }

func (nc *NestedCluster) APIEndpoint() string {
	return "https://api." + nc.FQDN() + ":6443"
}

func (nc *NestedCluster) ConsoleEndpoint() string {
	return "https://console-openshift-console.apps." + nc.FQDN()
}

func (nc *NestedCluster) IngressWildcard() string {
	return "*.apps." + nc.FQDN()
}

func NextPhase(current ClusterPhase) ClusterPhase {
	for i, p := range PhaseOrder {
		if p == current && i+1 < len(PhaseOrder) {
			return PhaseOrder[i+1]
		}
	}
	return PhaseReady
}

// EnableStoragePhase is the phase a day-2 request runs in.
func EnableStoragePhase(req EnableStorageRequest) ClusterPhase {
	if req.Virtualization {
		return PhaseEnableVirtualization
	}
	return PhaseEnableStorage
}

// IsEnableStoragePhase reports a day-2 storage/virtualization phase.
func IsEnableStoragePhase(p ClusterPhase) bool {
	return p == PhaseEnableStorage || p == PhaseEnableVirtualization
}

// Dist is the cluster's distribution (OpenShift when unset or unknown: the
// CRD enum and the create API refuse unknown values).
func (s NestedClusterSpec) Dist() release.Distribution {
	d, err := release.ParseDistribution(s.Distribution)
	if err != nil {
		return release.OpenShift
	}
	return d
}
