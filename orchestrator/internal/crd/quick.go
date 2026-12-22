package crd

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/release"
)

var clusterNameRe = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// ValidateClusterName mirrors the wizard's rule.
func ValidateClusterName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("cluster name is required")
	case len(name) > 63:
		return fmt.Errorf("cluster name must be 63 characters or fewer")
	case !clusterNameRe.MatchString(name) || strings.Contains(name, "--"):
		return fmt.Errorf("cluster name must start with a letter and use only lowercase letters, digits and single hyphens")
	}
	return nil
}

// reservedNamespaces may never hold a nested cluster.
var reservedNamespaces = map[string]bool{"default": true, "oct-shift-on-shift-virt": true}

// ValidateClusterNamespace refuses system namespaces and invalid names.
func ValidateClusterNamespace(ns string) error {
	switch {
	case ns == "":
		return fmt.Errorf("namespace is required")
	case len(ns) > 63 || !clusterNameRe.MatchString(ns):
		return fmt.Errorf("namespace %q is not a valid name", ns)
	case reservedNamespaces[ns] || strings.HasPrefix(ns, "openshift") || strings.HasPrefix(ns, "kube-"):
		return fmt.Errorf("namespace %q is a system namespace; use a new namespace for the cluster", ns)
	}
	return nil
}

// SuggestQuickName returns quick-<n> with the lowest n not already taken.
func SuggestQuickName(existing []string) string {
	taken := map[string]bool{}
	for _, n := range existing {
		taken[n] = true
	}
	for i := 1; ; i++ {
		if n := fmt.Sprintf("quick-%d", i); !taken[n] {
			return n
		}
	}
}

// QuickOverrides are the only settings a quick-cluster request may change.
type QuickOverrides struct {
	// SSHPublicKey replaces the lab default key for this cluster.
	SSHPublicKey string `json:"sshPublicKey,omitempty"`
	// Graphical overrides the lab default desktop setting when set.
	Graphical *bool `json:"graphical,omitempty"`
	// DesktopUsername / DesktopPassword apply only with a desktop. The
	// password is copied into a Secret and cleared from the cluster object;
	// empty means one is generated.
	DesktopUsername string `json:"desktopUsername,omitempty"`
	DesktopPassword string `json:"desktopPassword,omitempty"`
	// HostRoutes overrides the lab default (publishHostRoutes) when set:
	// reach the console and API through host-cluster routes instead of
	// external DNS records. Quick clusters always use pool addresses.
	HostRoutes *bool `json:"hostRoutes,omitempty"`
	// PublishAppRoutes overrides the lab default (publish all application routes).
	PublishAppRoutes *bool `json:"publishAppRoutes,omitempty"`
	// Master clones the cluster from this master (Express) instead of
	// installing it; applied by the API (it needs the master's spec).
	Master string `json:"master,omitempty"`
}

var linuxUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// ApplyQuickOverrides applies the request's overrides to a quick spec and
// returns problems with them.
func ApplyQuickOverrides(spec *NestedClusterSpec, o QuickOverrides) []string {
	var problems []string
	if key := strings.TrimSpace(o.SSHPublicKey); key != "" {
		if err := ValidateSSHPublicKey(key); err != nil {
			problems = append(problems, "SSH public key: "+err.Error())
		} else {
			spec.SSHKey = key
		}
	}
	if o.Graphical != nil {
		spec.Bastion.Graphical = *o.Graphical
	}
	if o.HostRoutes != nil {
		spec.ExternalAccess.HostRoutes = *o.HostRoutes
	}
	if o.PublishAppRoutes != nil {
		spec.ExternalAccess.PublishAppRoutes = *o.PublishAppRoutes
	}
	if !spec.ExternalAccess.HostRoutes {
		spec.ExternalAccess.PublishAppRoutes = false
	}
	if spec.Bastion.Graphical {
		if u := strings.TrimSpace(o.DesktopUsername); u != "" {
			if !linuxUserRe.MatchString(u) || u == "root" {
				problems = append(problems, "desktop username must be a Linux user name (lowercase letters, digits, - and _), not root")
			} else {
				spec.Bastion.Username = u
			}
		}
		if o.DesktopPassword != "" {
			if len(o.DesktopPassword) < 8 {
				problems = append(problems, "desktop password must be at least 8 characters (or leave it empty to have one generated)")
			} else {
				spec.Bastion.Password = o.DesktopPassword
			}
		}
	}
	return problems
}

// NoLabPullSecret is the quick-cluster problem for an OpenShift cluster when
// the lab defaults hold no pull secret (OKD needs none).
const NoLabPullSecret = "the lab defaults have no pull secret"

// PullSecretProblems recomputes NoLabPullSecret for spec's distribution (an
// Express clone takes its master's distribution after BuildQuickSpec ran).
func PullSecretProblems(problems []string, spec NestedClusterSpec, hasPullSecret bool) []string {
	out := make([]string, 0, len(problems)+1)
	for _, p := range problems {
		if p != NoLabPullSecret {
			out = append(out, p)
		}
	}
	if !hasPullSecret && spec.Dist() != release.OKD {
		out = append(out, NoLabPullSecret)
	}
	return out
}

// BuildQuickSpec builds a compact 3-node cluster from the lab defaults and the
// default IP pool's free addresses. Credentials are left empty on purpose:
// the orchestrator takes them from the lab defaults Secret, so the pull secret
// never travels through the browser or lands in the cluster object.
// The internal network is the first candidate that stays clear of the host
// nodes (host, read from the Kubernetes API): the usual default on most hosts.
// It returns every reason the quick cluster cannot be created.
func BuildQuickSpec(name string, s LabSettings, hasPullSecret bool, pool *IPPool, free []string, host []HostNodeAddress) (NestedClusterSpec, []string) {
	s = s.WithDefaults()
	var problems []string
	if err := ValidateClusterName(name); err != nil {
		problems = append(problems, err.Error())
	}
	dist, derr := release.ParseDistribution(s.Distribution)
	if derr != nil {
		problems = append(problems, "lab defaults: "+derr.Error())
	}
	// OKD needs no Red Hat pull secret (the orchestrator uses OKD's placeholder).
	if !hasPullSecret && dist != release.OKD {
		problems = append(problems, NoLabPullSecret)
	}
	// Same minimums as the NestedCluster CRD (masters).
	if s.MasterCores < 4 || s.MasterMemoryGi < 16 || s.MasterDiskGi < 120 {
		problems = append(problems, fmt.Sprintf("compact node size %d vCPU / %d GiB / %d GiB is below the minimum 4 vCPU / 16 GiB / 120 GiB",
			s.MasterCores, s.MasterMemoryGi, s.MasterDiskGi))
	}
	if strings.TrimSpace(s.BaseDomain) == "" {
		problems = append(problems, "the lab defaults have no base domain")
	}
	if strings.TrimSpace(s.OCPVersion) == "" {
		problems = append(problems, "the lab defaults have no "+dist.Product()+" version")
	} else if err := release.SupportedFor(dist, s.OCPVersion); err != nil {
		problems = append(problems, "lab defaults: "+err.Error())
	}
	if s.IPPool == "" {
		problems = append(problems, "the lab defaults have no IP pool")
	} else if pool == nil {
		problems = append(problems, fmt.Sprintf("IP pool %q does not exist", s.IPPool))
	} else if err := pool.Spec.Validate(); err != nil {
		problems = append(problems, fmt.Sprintf("IP pool %q is invalid: %v", s.IPPool, err))
	} else if len(free) < 2 {
		problems = append(problems, fmt.Sprintf("IP pool %q has %d free address(es); a cluster needs 2", s.IPPool, len(free)))
	}

	cudn := FreeCUDNSubnet(host, DefaultClusterNetworkCIDR, DefaultServiceNetworkCIDR)
	if cudn == "" {
		problems = append(problems, "no default internal network is free of the host cluster's node addresses; use the wizard and choose one")
		cudn = DefaultCUDNSubnet
	}
	apiVIP, ingressVIP := InternalVIPs(cudn)

	spec := NestedClusterSpec{
		ClusterName: name,
		BaseDomain:  strings.TrimSpace(s.BaseDomain),
		Namespace:   name + "-ns",
		OCPVersion:  strings.TrimSpace(s.OCPVersion),
		Topology:    "compact",
		Distribution: func() string {
			if dist == release.OKD {
				return string(release.OKD)
			}
			return ""
		}(),
		Masters: NodeSizing{Count: 3, CPUCores: s.MasterCores, MemoryGi: s.MasterMemoryGi, DiskGi: s.MasterDiskGi},
		// The CRD requires sizes even for zero-count pools; same values as the wizard.
		Workers: NodeSizing{Count: 0, CPUCores: 4, MemoryGi: 16, DiskGi: 120},
		Infra:   NodeSizing{Count: 0, CPUCores: 4, MemoryGi: 16, DiskGi: 120},
		NodeNames: []NodeNameEntry{
			{Name: "cluster-master-0", Role: "master"},
			{Name: "cluster-master-1", Role: "master"},
			{Name: "cluster-master-2", Role: "master"},
		},
		Network: NetworkConfig{
			CUDNSubnet: cudn, APIVIP: apiVIP, IngressVIP: ingressVIP,
			ClusterNetworkCIDR: DefaultClusterNetworkCIDR, ServiceNetworkCIDR: DefaultServiceNetworkCIDR,
		},
		StorageClassName: strings.TrimSpace(s.StorageClassName),
		Bastion:          BastionConfig{Username: "core", Graphical: s.BastionGraphical},
	}
	// Nested storage (KubeVirt CSI) and virtualization from the profile;
	// virtualization needs storage, as in the wizard.
	if s.NestedStorage || s.NestedVirtualization {
		spec.Storage = StorageConfig{
			Enabled:               true,
			InfraStorageClassName: strings.TrimSpace(s.NestedStorageClass),
			AllowanceGi:           s.NestedStorageAllowanceGi,
		}
	}
	spec.Virtualization = VirtualizationConfig{Enabled: s.NestedVirtualization}
	if pool != nil {
		spec.ExternalAccess = ExternalAccessConfig{
			NADName:      pool.Spec.NADName,
			PrefixLength: pool.Spec.PrefixLength,
			Gateway:      pool.Spec.Gateway,
			IPPool:       pool.Name,
			HostRoutes:   s.PublishHostRoutes,
			// Publishing applications needs host routes.
			PublishAppRoutes: s.PublishHostRoutes && s.PublishAppRoutes,
		}
		if len(free) >= 2 {
			spec.ExternalAccess.APIIP, spec.ExternalAccess.IngressIP = free[0], free[1]
		}
	}
	return spec, problems
}

// FreePoolAddresses lists the pool's addresses no cluster uses on its network.
func FreePoolAddresses(pool *IPPool, clusters []NestedClusterSpec) []string {
	if pool == nil {
		return nil
	}
	addrs, err := pool.Spec.Expand()
	if err != nil {
		return nil
	}
	used := ExternalAddressUse(clusters)[pool.Spec.NADName]
	var free []string
	for _, a := range addrs {
		if _, taken := used[a]; !taken {
			free = append(free, a)
		}
	}
	return free
}
