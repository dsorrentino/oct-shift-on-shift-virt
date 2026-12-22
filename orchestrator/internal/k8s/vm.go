package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func GenerateMAC(clusterName string, nodeIndex int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", clusterName, nodeIndex)))
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", h[0], h[1], h[2])
}

var vmGVR = schema.GroupVersionResource{
	Group:    "kubevirt.io",
	Version:  "v1",
	Resource: "virtualmachines",
}

type VMCreateParams struct {
	Name             string
	Namespace        string
	ClusterName      string
	Role             string
	CPUCores         int
	MemoryGi         int
	DiskGi           int
	StorageClassName string
	MACAddress       string
	UDNName          string
	// NestedVirt passes the host's hardware virtualization (AMD svm or
	// Intel vmx) through to the guest, for clusters that run OpenShift
	// Virtualization themselves.
	NestedVirt bool
}

// spreadAffinity prefers a different host node for each VM of the same
// cluster and role: two masters on one host lose etcd quorum with that host.
// Preferred, not required, so clusters still fit on small host clusters.
func spreadAffinity(clusterName, role string) map[string]interface{} {
	return map[string]interface{}{
		"podAntiAffinity": map[string]interface{}{
			"preferredDuringSchedulingIgnoredDuringExecution": []interface{}{
				map[string]interface{}{
					"weight": int64(100),
					"podAffinityTerm": map[string]interface{}{
						"topologyKey": "kubernetes.io/hostname",
						"labelSelector": map[string]interface{}{
							"matchLabels": map[string]interface{}{
								"oct-shift-on-shift-virt/cluster": clusterName,
								"oct-shift-on-shift-virt/role":    role,
							},
						},
					},
				},
			},
		},
	}
}

// vmCPU is the VM's domain.cpu. KubeVirt's host-model CPU disables svm/vmx
// (seen on AMD EPYC hosts with kvm_amd nested=1), so nested clusters got
// OpenShift Virtualization but no /dev/kvm. Both flags are "optional":
// libvirt enables the one the host has (svm -> require on AMD, vmx disabled)
// without vendor detection or a node selector, so live migration between
// equal hosts keeps working.
func vmCPU(params VMCreateParams) map[string]interface{} {
	cpu := map[string]interface{}{"cores": int64(params.CPUCores)}
	if params.NestedVirt {
		cpu["features"] = nestedVirtFeatures()
	}
	return cpu
}

// nestedVirtFeatures are the CPU features that pass the host's hardware
// virtualization through (see vmCPU).
func nestedVirtFeatures() []interface{} {
	return []interface{}{
		map[string]interface{}{"name": "svm", "policy": "optional"},
		map[string]interface{}{"name": "vmx", "policy": "optional"},
	}
}

// HasNestedVirtCPU reports whether a VM's template passes svm or vmx through.
func HasNestedVirtCPU(vm *unstructured.Unstructured) bool {
	return hasNestedVirtFeature(vm.Object, "spec", "template", "spec", "domain", "cpu", "features")
}

// EnableNestedVirtCPU adds the svm/vmx features to a VM's template (existing
// features are kept). It takes effect at the VM's next start.
func (c *Client) EnableNestedVirtCPU(ctx context.Context, namespace, name string) error {
	res := c.DynamicClient.Resource(vmGVR).Namespace(namespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vm, err := res.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if HasNestedVirtCPU(vm) {
			return nil
		}
		feats, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "cpu", "features")
		feats = append(feats, nestedVirtFeatures()...)
		if err := unstructured.SetNestedSlice(vm.Object, feats, "spec", "template", "spec", "domain", "cpu", "features"); err != nil {
			return err
		}
		_, err = res.Update(ctx, vm, metav1.UpdateOptions{})
		return err
	})
}

func (c *Client) CreateVM(ctx context.Context, params VMCreateParams) (string, error) {
	labels := map[string]interface{}{
		"oct-shift-on-shift-virt/cluster": params.ClusterName,
		"oct-shift-on-shift-virt/role":    params.Role,
		"redfish-enabled":                 "true",
	}

	vm := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "kubevirt.io/v1",
			"kind":       "VirtualMachine",
			"metadata": map[string]interface{}{
				"name":      params.Name,
				"namespace": params.Namespace,
				"labels":    labels,
			},
			"spec": map[string]interface{}{
				"runStrategy": "Always",
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels": labels,
					},
					"spec": map[string]interface{}{
						"domain": map[string]interface{}{
							"cpu": vmCPU(params),
							"memory": map[string]interface{}{
								"guest": fmt.Sprintf("%dGi", params.MemoryGi),
							},
							// IO threads take disk I/O off the vCPU threads;
							// etcd on the root disk is fsync-latency bound.
							// No blockMultiQueue: KubeVirt makes one queue per
							// vCPU and one dedicated thread serves them all.
							"ioThreadsPolicy": "shared",
							"devices": map[string]interface{}{
								"disks": []interface{}{
									map[string]interface{}{
										"name": "rootdisk",
										"disk": map[string]interface{}{
											"bus": "virtio",
										},
										"bootOrder":         int64(1),
										"dedicatedIOThread": true,
									},
								},
								// Entropy for the TLS-heavy first boot.
								"rng": map[string]interface{}{},
								// KubeVirt never inflates the balloon; it is
								// only an extra device.
								"autoattachMemBalloon": false,
								// No networkInterfaceMultiqueue: one queue per
								// vCPU, and with CPU overcommit (requests are a
								// fraction of the cores) the extra vhost workers
								// cause drops rather than throughput.
								"interfaces": []interface{}{
									makePrimaryInterface(params.MACAddress),
								},
							},
						},
						"networks": []interface{}{
							map[string]interface{}{
								"name": "default",
								"pod":  map[string]interface{}{},
							},
						},
						// Migrate on host drains once the VM is migratable
						// (after PostInstall's restart ejects the ISO); before
						// that, behave as None instead of blocking the drain,
						// which a cluster-wide LiveMigrate default does. The
						// install PodDisruptionBudget keeps evictions away
						// until then (InstallPDB).
						"evictionStrategy": "LiveMigrateIfPossible",
						"affinity":         spreadAffinity(params.ClusterName, params.Role),
						"volumes": []interface{}{
							map[string]interface{}{
								"name": "rootdisk",
								"dataVolume": map[string]interface{}{
									"name": params.Name + "-rootdisk",
								},
							},
						},
					},
				},
				"dataVolumeTemplates": []interface{}{
					map[string]interface{}{
						"metadata": map[string]interface{}{
							"name": params.Name + "-rootdisk",
						},
						"spec": map[string]interface{}{
							"storage": map[string]interface{}{
								// RWX: live migration needs both the source and
								// target virt-launcher to hold the volume during
								// handover. Verified that the RBD StorageClass
								// binds RWX Block, so no StorageClass change is
								// needed alongside the l2bridge switch.
								// Block is explicit, not inferred from the
								// source: RWX+Filesystem is invalid on RBD.
								"accessModes": []interface{}{"ReadWriteMany"},
								"volumeMode":  "Block",
								"resources": map[string]interface{}{
									"requests": map[string]interface{}{
										"storage": fmt.Sprintf("%dGi", params.DiskGi),
									},
								},
								"storageClassName": params.StorageClassName,
							},
							"source": map[string]interface{}{
								"blank": map[string]interface{}{},
							},
						},
					},
				},
			},
		},
	}

	created, err := c.DynamicClient.Resource(vmGVR).Namespace(params.Namespace).Create(ctx, vm, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		existing, getErr := c.DynamicClient.Resource(vmGVR).Namespace(params.Namespace).Get(ctx, params.Name, metav1.GetOptions{})
		if getErr != nil {
			return "", fmt.Errorf("getting existing VM %s: %w", params.Name, getErr)
		}
		return extractMACAddress(existing), nil
	}
	if err != nil {
		return "", fmt.Errorf("creating VM %s: %w", params.Name, err)
	}
	return extractMACAddress(created), nil
}

func (c *Client) DeleteVM(ctx context.Context, namespace, name string) error {
	err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting VM %s: %w", name, err)
	}
	return nil
}

// ClusterLabel names the nested cluster a VM (or another object) belongs to.
const ClusterLabel = "oct-shift-on-shift-virt/cluster"

// ListVMs lists one nested cluster's VMs: those in its namespace carrying its
// cluster label.
func (c *Client) ListVMs(ctx context.Context, namespace, clusterName string) ([]unstructured.Unstructured, error) {
	list, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: ClusterLabel + "=" + clusterName,
	})
	if err != nil {
		return nil, fmt.Errorf("listing VMs for cluster %s: %w", clusterName, err)
	}
	return list.Items, nil
}

// ListAllClusterVMs lists the VMs of every nested cluster, in every
// namespace, in one call: each VM carrying the cluster label (masters,
// workers, the bastion, infra helper VMs). Callers group them by namespace
// and label (the API's power summary in the cluster list).
func (c *Client) ListAllClusterVMs(ctx context.Context) ([]unstructured.Unstructured, error) {
	list, err := c.DynamicClient.Resource(vmGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: ClusterLabel,
	})
	if err != nil {
		return nil, fmt.Errorf("listing nested cluster VMs: %w", err)
	}
	return list.Items, nil
}

// makePrimaryInterface attaches the VM to the default pod network, which on a
// Primary cUDN IS the UDN, so the VM gets its own address on the cUDN subnet.
//
// The l2bridge BINDING PLUGIN is used rather than the legacy core "bridge"
// binding. Both give the VM a distinct cUDN address, but core bridge is not
// live-migratable ("cannot migrate VMI which does not use masquerade or a
// migratable plugin"), while l2bridge uses domainAttachmentType managedTap
// and declares migration support. Verified on this cluster with a test VM:
// a pinned MAC and a preseeded IPAMClaim were both honoured, and the VM
// live-migrated between hosts keeping both. The plugin is registered
// cluster-wide in the KubeVirt CR as
// {"l2bridge":{"domainAttachmentType":"managedTap","migration":{}}}.
func makePrimaryInterface(mac string) map[string]interface{} {
	iface := map[string]interface{}{
		"name":    "default",
		"binding": map[string]interface{}{"name": "l2bridge"},
	}
	if mac != "" {
		iface["macAddress"] = mac
	}
	return iface
}

var dvGVR = schema.GroupVersionResource{
	Group:    "cdi.kubevirt.io",
	Version:  "v1beta1",
	Resource: "datavolumes",
}

func (c *Client) CreateISODataVolume(ctx context.Context, namespace, dvName, sourcePVCName, sourcePVCNamespace, storageClassName string) error {
	dv := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "cdi.kubevirt.io/v1beta1",
			"kind":       "DataVolume",
			"metadata": map[string]interface{}{
				"name":      dvName,
				"namespace": namespace,
			},
			"spec": map[string]interface{}{
				"source": map[string]interface{}{
					"pvc": map[string]interface{}{
						"name":      sourcePVCName,
						"namespace": sourcePVCNamespace,
					},
				},
				"storage": map[string]interface{}{
					// Attached to the VM as a cdrom, so it has to be RWX as
					// well or it alone would block migration.
					"accessModes": []interface{}{"ReadWriteMany"},
					"volumeMode":  "Block",
					"resources": map[string]interface{}{
						"requests": map[string]interface{}{
							"storage": "8Gi",
						},
					},
					"storageClassName": storageClassName,
				},
			},
		},
	}

	_, err := c.DynamicClient.Resource(dvGVR).Namespace(namespace).Create(ctx, dv, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("creating DataVolume %s: %w", dvName, err)
	}
	return nil
}

func (c *Client) WaitForDataVolume(ctx context.Context, namespace, dvName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		dv, err := c.DynamicClient.Resource(dvGVR).Namespace(namespace).Get(ctx, dvName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("getting DataVolume %s: %w", dvName, err)
		}
		phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase")
		if phase == "Succeeded" {
			return nil
		}
		if phase == "Failed" {
			return fmt.Errorf("DataVolume %s failed", dvName)
		}
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("DataVolume %s did not complete within %v", dvName, timeout)
}

func (c *Client) AddISOToVM(ctx context.Context, namespace, vmName, isoPVCName string) error {
	vm, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Get(ctx, vmName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting VM %s: %w", vmName, err)
	}

	disks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "disks")
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")

	hasDisk, hasVol := false, false
	for i, v := range volumes {
		vm2, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		if nm, _, _ := unstructured.NestedString(vm2, "name"); nm == "iso" {
			hasVol = true
			claim, _, _ := unstructured.NestedString(vm2, "persistentVolumeClaim", "claimName")
			if claim != isoPVCName {
				unstructured.SetNestedField(vm2, isoPVCName, "persistentVolumeClaim", "claimName")
				volumes[i] = vm2
			}
		}
	}
	for _, d := range disks {
		disk, ok := d.(map[string]interface{})
		if !ok {
			continue
		}
		if nm, _, _ := unstructured.NestedString(disk, "name"); nm == "iso" {
			hasDisk = true
		}
	}
	if hasDisk && hasVol {
		return nil // already wired exactly once
	}
	for i, d := range disks {
		disk, ok := d.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(disk, "name"); name == "rootdisk" {
			// Rootdisk boots first (order 1). On first boot the disk is empty so
			// BIOS falls through to the ISO (order 2). After the installer writes
			// RHCOS to disk, the VM reboots and boots from the installed rootdisk.
			disk["bootOrder"] = int64(1)
			disks[i] = disk
		}
	}
	if !hasDisk {
		disks = append(disks, map[string]interface{}{
			"name": "iso",
			"cdrom": map[string]interface{}{
				"bus": "sata",
			},
			"bootOrder": int64(2),
		})
	}
	if !hasVol {
		volumes = append(volumes, map[string]interface{}{
			"name": "iso",
			"persistentVolumeClaim": map[string]interface{}{
				"claimName": isoPVCName,
			},
		})
	}
	unstructured.SetNestedSlice(vm.Object, disks, "spec", "template", "spec", "domain", "devices", "disks")
	unstructured.SetNestedSlice(vm.Object, volumes, "spec", "template", "spec", "volumes")

	_, err = c.DynamicClient.Resource(vmGVR).Namespace(namespace).Update(ctx, vm, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("updating VM %s with ISO: %w", vmName, err)
	}
	return nil
}

// SetVMPower sets spec.running on a VM (honoured under RunStrategy Always as
// an explicit pause/start) and waits for the transition to land. CD-ROM and
// PVC swaps require the guest to be down: KubeVirt's webhook rejects volume
// changes on running VMs.
func (c *Client) SetVMPower(ctx context.Context, namespace, vmName string, on bool, timeout time.Duration) error {
	resource := c.DynamicClient.Resource(vmGVR).Namespace(namespace)
	vm, err := resource.Get(ctx, vmName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	// spec.running is mutually exclusive with runStrategy (validator), so
	// power transitions must go through the start/stop subresources.
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata":   map[string]interface{}{"name": vmName, "namespace": namespace},
	}}
	action := "start"
	if !on {
		action = "stop"
	}
	curStatus, _, _ := unstructured.NestedString(vm.Object, "status", "printableStatus")
	want := "Running"
	if !on {
		want = "Stopped"
	}
	if curStatus != want {
		// client-go 0.31's dynamic ResourceInterface exposes no subresource
		// verbs; issue the start/stop PUT over a plain REST client (cheaper
		// than vendoring the full kubevirt clientset).
		restCfg := rest.CopyConfig(c.RestConfig)
		// RESTClientFor without an explicit APIPath puts the group into the
		// path (/subresources.kubevirt.io/v1/...), which misses the
		// aggregated endpoint (/apis/subresources.kubevirt.io/v1/...) and is
		// rejected by the main authorizer on raw path attributes.
		restCfg.APIPath = "/apis"
		restCfg.GroupVersion = &schema.GroupVersion{Group: "subresources.kubevirt.io", Version: "v1"}
		restCfg.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
		rc, rerr := rest.RESTClientFor(restCfg)
		if rerr != nil {
			return rerr
		}
		if serr := rc.Put().Namespace(namespace).Resource("virtualmachines").Name(vmName).SubResource(action).
			Body(obj).Do(ctx).Error(); serr != nil && !errors.IsNotFound(serr) {
			return fmt.Errorf("%sing VM %s: %w", action, vmName, serr)
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cur, err := resource.Get(ctx, vmName, metav1.GetOptions{})
		if err == nil {
			status, _, _ := unstructured.NestedString(cur.Object, "status", "printableStatus")
			if (on && status == "Running") || (!on && status == "Stopped") {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return fmt.Errorf("VM %s did not reach power state %v within %s", vmName, on, timeout)
}

// WaitForPVCBound waits until a PVC is Bound (freshly cloned ISO PVCs take a
// moment under ODF/RBD).
func (c *Client) WaitForPVCBound(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pvc, err := c.Clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && pvc.Status.Phase == corev1.ClaimBound {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("PVC %s/%s not Bound within %s", namespace, name, timeout)
}

var vmiGVR = schema.GroupVersionResource{
	Group:    "kubevirt.io",
	Version:  "v1",
	Resource: "virtualmachineinstances",
}

// VMIRunsNestedVirt describes a node VM's instance for the day-2
// virtualization restart. Running means a VMI exists: false when the VM is
// stopped. A terminating or Failed VMI also counts, which is harmless (that
// node just gets drained and restarted). HasFlag reports the svm/vmx CPU
// feature on the instance, which (unlike the VM template) only changes at a
// restart.
type VMIRunsNestedVirt struct {
	Running bool
	HasFlag bool
}

// NestedVirtState reads the running instance of a VM.
func (c *Client) NestedVirtState(ctx context.Context, namespace, name string) (VMIRunsNestedVirt, error) {
	vmi, err := c.DynamicClient.Resource(vmiGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return VMIRunsNestedVirt{}, nil
	}
	if err != nil {
		return VMIRunsNestedVirt{}, fmt.Errorf("getting VMI %s: %w", name, err)
	}
	return VMIRunsNestedVirt{Running: true, HasFlag: hasNestedVirtFeature(vmi.Object, "spec", "domain", "cpu", "features")}, nil
}

func hasNestedVirtFeature(obj map[string]interface{}, path ...string) bool {
	feats, _, _ := unstructured.NestedSlice(obj, path...)
	for _, f := range feats {
		if m, ok := f.(map[string]interface{}); ok {
			if n, _ := m["name"].(string); n == "svm" || n == "vmx" {
				return true
			}
		}
	}
	return false
}

// ISOAttachment is where a node VM still has the agent ISO. RemoveISOFromVM
// only edits the VM template: the running instance keeps the cdrom (and its
// ReadWriteOnce volume, which makes it not live-migratable) until the VM is
// restarted. Running means a VMI exists.
type ISOAttachment struct {
	TemplateHasISO bool
	Running        bool
	VMIHasISO      bool
}

// Ejected reports that the ISO is gone from the template and from the
// running instance (a stopped VM starts from the template).
func (a ISOAttachment) Ejected() bool { return !a.TemplateHasISO && !a.VMIHasISO }

// ISOState reads where a node VM still has the agent ISO.
func (c *Client) ISOState(ctx context.Context, namespace, name string) (ISOAttachment, error) {
	var st ISOAttachment
	vm, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return st, fmt.Errorf("getting VM %s: %w", name, err)
	}
	st.TemplateHasISO = hasNamedEntry(vm.Object, "iso", "spec", "template", "spec", "volumes") ||
		hasNamedEntry(vm.Object, "iso", "spec", "template", "spec", "domain", "devices", "disks")
	vmi, err := c.DynamicClient.Resource(vmiGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("getting VMI %s: %w", name, err)
	}
	st.Running = true
	st.VMIHasISO = vmiHasISO(vmi.Object)
	return st, nil
}

// vmiHasISO: the instance's spec still lists the ISO volume or cdrom, or its
// status still reports the volume.
func vmiHasISO(vmi map[string]interface{}) bool {
	return hasNamedEntry(vmi, "iso", "spec", "volumes") ||
		hasNamedEntry(vmi, "iso", "spec", "domain", "devices", "disks") ||
		hasNamedEntry(vmi, "iso", "status", "volumeStatus")
}

func hasNamedEntry(obj map[string]interface{}, name string, path ...string) bool {
	items, _, _ := unstructured.NestedSlice(obj, path...)
	for _, it := range items {
		if m, ok := it.(map[string]interface{}); ok {
			if n, _ := m["name"].(string); n == name {
				return true
			}
		}
	}
	return false
}

// GetVMIIP reads the IP address from the VMI status.interfaces.
// With Primary cUDN and autoattachPodInterface=false, the UDN is the only interface.
func (c *Client) GetVMIIP(ctx context.Context, namespace, name string) (string, error) {
	vmi, err := c.DynamicClient.Resource(vmiGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("getting VMI %s: %w", name, err)
	}

	interfaces, found, _ := unstructured.NestedSlice(vmi.Object, "status", "interfaces")
	if !found || len(interfaces) == 0 {
		return "", fmt.Errorf("VMI %s has no interfaces in status", name)
	}

	// Prefer the "default" (cluster network) interface: helper VMs may also
	// have an external VLAN NIC whose address must never be mistaken for
	// the VM's cluster address.
	fallback := ""
	for _, iface := range interfaces {
		ifaceMap, ok := iface.(map[string]interface{})
		if !ok {
			continue
		}
		ip, _, _ := unstructured.NestedString(ifaceMap, "ipAddress")
		if ip == "" || strings.HasPrefix(ip, "fe80") {
			continue
		}
		ifName, _, _ := unstructured.NestedString(ifaceMap, "name")
		if ifName == "default" {
			return ip, nil
		}
		if ifName == "" && fallback == "" {
			fallback = ip
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("VMI %s has no usable IP address on its cluster network interface", name)
}

// WaitForVMIReady polls until the VMI exists and has an IP address.
func (c *Client) WaitForVMIReady(ctx context.Context, namespace, name string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		ip, err := c.GetVMIIP(ctx, namespace, name)
		if err == nil && ip != "" {
			return ip, nil
		}
		time.Sleep(5 * time.Second)
	}
	return "", fmt.Errorf("VMI %s did not get an IP within %v", name, timeout)
}

// StopVM patches the VM runStrategy to Halted.
func (c *Client) StopVM(ctx context.Context, namespace, name string) error {
	vm, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting VM %s: %w", name, err)
	}
	unstructured.SetNestedField(vm.Object, "Halted", "spec", "runStrategy")
	_, err = c.DynamicClient.Resource(vmGVR).Namespace(namespace).Update(ctx, vm, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("stopping VM %s: %w", name, err)
	}
	return nil
}

// StartVM patches the VM runStrategy to Always.
// StartVM powers on a VM that was explicitly stopped (under RunStrategy
// Always an explicit stop persists until a /start subresource call; a
// runStrategy update is a no-op). Already-running VMs return immediately.
// NOTE: requires update on subresources.kubevirt.io virtualmachines/start —
// see deploy/install.yaml; the legacy kubevirt.io/create rule alone is not
// sufficient (original octools RBAC gap: nothing in-repo ever stopped a VM
// before the ISO-mount flow existed).
func (c *Client) StartVM(ctx context.Context, namespace, name string) error {
	vm, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting VM %s: %w", name, err)
	}
	status, _, _ := unstructured.NestedString(vm.Object, "status", "printableStatus")
	if vmAlreadyStarted(status) {
		return nil
	}
	if err := c.SetVMPower(ctx, namespace, name, true, 3*time.Minute); err != nil && !isAlreadyRunning(err) {
		return err
	}
	return nil
}

// vmAlreadyStarted: a VM on its way up counts as started. PowerOn must be
// safe to repeat: an orchestrator restart mid-phase resumes it, and VMs the
// first run started are then Starting or Running (a resumed PowerOn failed a
// whole install on "VM is already running").
func vmAlreadyStarted(printableStatus string) bool {
	switch printableStatus {
	case "Running", "Starting", "Provisioning", "WaitingForVolumeBinding", "Migrating":
		return true
	}
	return false
}

// isAlreadyRunning recognises KubeVirt refusing to start a running VM.
func isAlreadyRunning(err error) bool {
	return err != nil && strings.Contains(err.Error(), "VM is already running")
}

func extractMACAddress(vm *unstructured.Unstructured) string {
	interfaces, found, _ := unstructured.NestedSlice(vm.Object,
		"spec", "template", "spec", "domain", "devices", "interfaces")
	if !found || len(interfaces) == 0 {
		return ""
	}
	iface, ok := interfaces[0].(map[string]interface{})
	if !ok {
		return ""
	}
	mac, _, _ := unstructured.NestedString(iface, "macAddress")
	return mac
}

// RemoveISOFromVM detaches the agent discovery ISO (volume + cdrom) from a
// VM spec. Without this, every future crash-reboot of an installed node
// falls back to the ISO (bootOrder 2) and lands back in the agent shell
// ("installation cannot proceed" on console) instead of the installed OS.
func (c *Client) RemoveISOFromVM(ctx context.Context, namespace, vmName string) error {
	vm, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Get(ctx, vmName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting VM %s: %w", vmName, err)
	}
	disks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "disks")
	var kept []interface{}
	for _, d := range disks {
		disk, ok := d.(map[string]interface{})
		if !ok {
			kept = append(kept, d)
			continue
		}
		if name, _, _ := unstructured.NestedString(disk, "name"); name == "iso" {
			continue
		}
		kept = append(kept, d)
	}
	unstructured.SetNestedSlice(vm.Object, kept, "spec", "template", "spec", "domain", "devices", "disks")

	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	var keptVols []interface{}
	for _, v := range volumes {
		vol, ok := v.(map[string]interface{})
		if !ok {
			keptVols = append(keptVols, v)
			continue
		}
		if name, _, _ := unstructured.NestedString(vol, "name"); name == "iso" {
			continue
		}
		keptVols = append(keptVols, v)
	}
	unstructured.SetNestedSlice(vm.Object, keptVols, "spec", "template", "spec", "volumes")

	if _, err := c.DynamicClient.Resource(vmGVR).Namespace(namespace).Update(ctx, vm, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("removing ISO from VM %s: %w", vmName, err)
	}
	return nil
}

// CreateInfraVM creates a small helper VM (e.g. the MCS relay) from an
// existing DataSource (cluster image template such as
// openshift-virtualization-os-images/centos-stream9) with cloud-init
// NoCloud user-data. It rides the namespace's primary UDN exactly like the
// nested node VMs do (pod network IS the UDN in these namespaces), which is
// the whole point: pod-to-VM traffic on nft-blocked ports (22623) is
// rejected by host rules, but VM-to-VM traffic is not.
type InfraVMParams struct {
	Name             string
	Namespace        string
	ClusterName      string
	Cores            int
	MemoryGi         int
	DiskGi           int
	StorageClassName string
	DataSourceNS     string
	DataSourceName   string
	UserData         string
	// ExtraNetworks attaches additional multus networks (e.g. the external
	// diagnostics vlan) as bridge interfaces alongside the primary pod
	// network. Name is the kubevirt network/interface name; NetworkName is
	// the NAD (bare name = the VM's own namespace).
	ExtraNetworks []InfraNetwork
	// Graphical adds a USB tablet. Without it the VM only has the emulated
	// PS/2 mouse, which is a RELATIVE pointing device: a remote console
	// sends absolute coordinates, the guest applies them as deltas, and the
	// local and remote cursors drift apart. A tablet is absolute, so they
	// track. Nothing is needed inside the guest — usbhid/evdev are standard.
	Graphical bool
}

type InfraNetwork struct {
	Name        string
	NetworkName string
	// MACAddress pins the interface MAC so cloud-init can find the NIC
	// inside the guest. Empty lets KubeVirt pick one.
	MACAddress string
}

func (c *Client) CreateInfraVM(ctx context.Context, p InfraVMParams) error {

	devices := map[string]interface{}{
		"disks": []interface{}{
			map[string]interface{}{
				"name":      "rootdisk",
				"disk":      map[string]interface{}{"bus": "virtio"},
				"bootOrder": int64(1),
			},
		},
		"interfaces": []interface{}{
			map[string]interface{}{"name": "default", "binding": map[string]interface{}{"name": "l2bridge"}},
		},
	}
	if p.Graphical {
		devices["inputs"] = []interface{}{
			map[string]interface{}{"name": "tablet", "type": "tablet", "bus": "usb"},
		}
	}
	// KubeVirt caps inline cloudInitNoCloud userData at 2048 bytes; the
	// relay unit is bigger, so ship it as a Secret and reference it.
	secretName := p.Name + "-cloudinit"
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: p.Namespace},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{"userData": p.UserData},
	}
	existing, err := c.Clientset.CoreV1().Secrets(p.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		if _, cerr := c.Clientset.CoreV1().Secrets(p.Namespace).Create(ctx, sec, metav1.CreateOptions{}); cerr != nil {
			return fmt.Errorf("cloud-init secret for %s: %w", p.Name, cerr)
		}
	} else {
		sec.ResourceVersion = existing.ResourceVersion
		if _, uerr := c.Clientset.CoreV1().Secrets(p.Namespace).Update(ctx, sec, metav1.UpdateOptions{}); uerr != nil {
			return fmt.Errorf("updating cloud-init secret for %s: %w", p.Name, uerr)
		}
	}
	labels := map[string]interface{}{
		"oct-shift-on-shift-virt/cluster":   p.ClusterName,
		"oct-shift-on-shift-virt/component": "infra-" + p.Name,
	}
	vm := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "kubevirt.io/v1",
			"kind":       "VirtualMachine",
			"metadata": map[string]interface{}{
				"name":      p.Name,
				"namespace": p.Namespace,
				"labels":    labels,
			},
			"spec": map[string]interface{}{
				"runStrategy": "Always",
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{"labels": labels},
					"spec": map[string]interface{}{
						"evictionStrategy": "None",
						"domain": map[string]interface{}{
							"cpu":     map[string]interface{}{"cores": int64(p.Cores)},
							"memory":  map[string]interface{}{"guest": fmt.Sprintf("%dGi", p.MemoryGi)},
							"devices": devices,
						},
						"networks": []interface{}{
							map[string]interface{}{"name": "default", "pod": map[string]interface{}{}},
						},
						"volumes": []interface{}{
							map[string]interface{}{
								"name":       "rootdisk",
								"dataVolume": map[string]interface{}{"name": p.Name + "-rootdisk"},
							},
							map[string]interface{}{
								// This KubeVirt build's NoCloud volume only
								// exposes secretRef (secret keys "userData"/
								// "networkData"); inline userData is capped
								// at 2048B.
								"name": "cloudinit",
								"cloudInitNoCloud": map[string]interface{}{
									"secretRef": map[string]interface{}{
										"name": secretName,
									},
								},
							},
						},
					},
				},
				"dataVolumeTemplates": []interface{}{
					map[string]interface{}{
						"metadata": map[string]interface{}{
							"name":      p.Name + "-rootdisk",
							"namespace": p.Namespace,
						},
						"spec": map[string]interface{}{
							"pvc": map[string]interface{}{
								// RWX: required for live migration (see above).
								// volumeMode MUST be set explicitly: RBD does
								// not support RWX with Filesystem, and a clone
								// that does not inherit Block from its source
								// leaves the PVC Pending forever (the bastion
								// hung for 10 minutes exactly this way while
								// the masters, which inherited Block, were fine).
								"accessModes":      []interface{}{"ReadWriteMany"},
								"volumeMode":       "Block",
								"storageClassName": p.StorageClassName,
								"resources": map[string]interface{}{
									"requests": map[string]interface{}{"storage": fmt.Sprintf("%dGi", p.DiskGi)},
								},
							},
							// sourceRef matches the live-proven sos-mcs-relay shape.
							"sourceRef": map[string]interface{}{
								"kind":      "DataSource",
								"name":      p.DataSourceName,
								"namespace": p.DataSourceNS,
							},
						},
					},
				},
			},
		},
	}
	if len(p.ExtraNetworks) > 0 {
		nets, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "networks")
		ifaces, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "interfaces")
		for _, n := range p.ExtraNetworks {
			nets = append(nets, map[string]interface{}{
				"name":   n.Name,
				"multus": map[string]interface{}{"networkName": n.NetworkName},
			})
			iface := map[string]interface{}{
				"name":   n.Name,
				"bridge": map[string]interface{}{},
			}
			if n.MACAddress != "" {
				iface["macAddress"] = n.MACAddress
			}
			ifaces = append(ifaces, iface)
		}
		unstructured.SetNestedSlice(vm.Object, nets, "spec", "template", "spec", "networks")
		unstructured.SetNestedSlice(vm.Object, ifaces, "spec", "template", "spec", "domain", "devices", "interfaces")
	}
	_, err = c.DynamicClient.Resource(vmGVR).Namespace(p.Namespace).Create(ctx, vm, metav1.CreateOptions{})
	if err != nil {
		if strings.Contains(err.Error(), "already exists") {
			return nil
		}
		return fmt.Errorf("creating infra VM %s: %w", p.Name, err)
	}
	return nil
}
