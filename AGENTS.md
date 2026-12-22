# AGENTS.md — Shift-on-Shift Virt (OCT extension)

This is **OpenShift Community Tools (OCT)**, a **community project**, not an official Red Hat supported product. Do not describe it as official Red Hat software.

This repository is the **Shift-on-Shift Virt** ConsolePlugin — deploy standalone OpenShift clusters on KubeVirt virtual machines (full OCP-on-OCP, not HyperShift). It is **not** the OCT storefront. Catalog hubs live in `oct-storefront`.

## How this module fits OCT

This repository is an OCT extension. Build and release it as the guide says: **[Building an OCT extension](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md)** (oct-storefront `docs/extension-standard.md`). When this file and the guide disagree, the guide wins; fix this file. The exception: released identifiers on the do-not-break list below (routes, proxy aliases, ports, Service and ServiceAccount names) stay as they are, even where they differ from the guide's conventions.

- **Shape:** plugin plus companions: the orchestrator backend (`orchestrator/`) behind the console proxy, the CRDs `nestedclusters.octools.io` and `ippools.octools.io`, and cluster-wide RBAC.
- **Catalog entry:** oct-storefront `catalog/tools/oct-shift-on-shift-virt.yaml`. After editing it, run `python3 scripts/gen-catalog.py` there; `catalog/community.yaml` is generated from the tool files and never edited by hand.
- **Current release model: module-owned bundle, since 0.8.1.** Each release publishes a digest-pinned `deploy/bundle.yaml`, rendered from `deploy/crd.yaml`, `deploy/install.yaml`, at its `v<x.y.z>` tag, and the catalog rows pin it by `deployURL` and `deploySHA256`. A release needs a catalog pull request but no storefront release ("Releasing" below). The storefront's `catalog/deploy/oct-shift-on-shift-virt.yaml` is frozen at 0.8.0, which the older rows still install from: never regenerate it or bump its image.

## Identifiers

| | Value |
| --- | --- |
| Plugin ID / ConsolePlugin / `package.json` `consolePlugin.name` | **`oct-shift-on-shift-virt`** |
| Frontend image | `quay.io/openshift-community-tools/oct-shift-on-shift-virt:<semver>-ocp<major.minor>` |
| Orchestrator image (release) | `quay.io/openshift-community-tools/oct-shift-on-shift-virt-orchestrator:<semver>-ocp<major.minor>` |
| i18n | `plugin__oct-shift-on-shift-virt` |
| Route | `/community-tools/compute/shift-on-shift-virt` |
| Proxy | `/api/proxy/plugin/oct-shift-on-shift-virt/orchestrator` |

Display name is **Shift-on-Shift Virt**.

**Current version:** `0.9.0` (package.json / consolePlugin.version).

## Architecture

| Piece | Role |
| --- | --- |
| Console dynamic plugin (`src/`, `console-extensions.json`) | Install wizard and Manage tab (cluster list + detail). PatternFly 6. |
| Plugin nginx container (`Containerfile`, `deploy/`) | Serves webpack `dist/`. ConsolePlugin **oct-shift-on-shift-virt**. |
| Orchestrator (`orchestrator/`) | Go service behind the console proxy. REST API for the UI; watches `NestedCluster` CRs and drives the phases. |
| `NestedCluster` CRD (`deploy/crd.yaml`) | `octools.io/v1alpha1`. Spec, phase, phase history, per-node status, conditions, credential references. |
| `IPPool` CRD (`deploy/crd.yaml`) | `octools.io/v1alpha1`. Free external VLAN addresses offered in the wizard (see IP pools). |
| Per-cluster namespace (`spec.namespace`, wizard default `<cluster>-ns`) | Master VMs, the bastion VM (also the API/Ingress load balancer for new clusters), the primary Layer2 cUDN, two HAProxy pods (clusters created before the bastion load balancer only), ISO disks, phase Jobs, and (optional) the CSI controller. |
| Edge proxy (optional) | One shared HAProxy in the operator namespace, SNI-routing nested API traffic behind passthrough Routes. Off unless `EDGE_PROXY_VLAN_IP` + `EDGE_PROXY_NAD` are set. |

## Orchestration phases

`CreateNamespace → CreateNetwork → CreateSecrets → CreateVMs → CollectIPs → MCSRelay → DeployHAProxy → DeployDNS → GenerateISO → MountISO → PowerOn → ConfigureNodes → WaitBootstrap → WaitInstall → PostInstall → ConfigureStorage → ConfigureVirtualization → Ready`

Each phase is idempotent; `.status.phase` is the resume point after an orchestrator restart. To re-run a phase on a live cluster, patch `.status.phase` (status subresource) — the engine starts from there. That works only on a Ready, Failed or Master cluster: while a reconcile runs (an install, a day-2 phase) the engine ignores the patch and the running loop writes its next phase over it. To re-run a phase of a running install, scale `deploy/sos-orchestrator` to 0, patch, then scale it back to 1: it resumes from the patched phase. On an Express master (`status.master` set) only MakeMaster and RefreshMaster run: any other phase patched onto it is refused and it returns to Master (an install or day-2 phase would end at Ready, and the API finds masters, and refuses to delete one with clones, by phase Master). `status.phase` values are constrained by the CRD enum: a value outside it makes every status write fail and freezes the CR. On an installed cluster (its kubeconfig Secret exists, `clusterInstalled`) the engine skips the install phases, GenerateISO through WaitInstall (`installOnlyPhase`), whether a re-run starts at one of them or before them, and goes on with PostInstall and the phases after it, up to Ready. MountISO once stopped a Ready cluster's master, GenerateISO would overwrite its install state, PowerOn would mark every node as discovering, and the waits only confirm an install that is over. PostInstall is the first phase with work on a live cluster and is safe to repeat; it also finishes what a run whose status writes failed after the install may have missed. A re-run on a cluster whose VMs are stopped still ends Ready, with NetworkReady (and StorageReady, VirtualizationReady, HostRoutesReady where they apply) False once their checks time out: start the VMs first. GenerateISO, MountISO and ConfigureNodes keep the same check themselves. The check fails closed: a read error other than NotFound fails the phase, so does a kubeconfig Secret with an empty `kubeconfig` key, and a kubeconfig Secret older than the NestedCluster (left by an earlier cluster) fails it with that reason, unless the cluster's own PostInstall recorded it in `status.kubeconfigSecretRef` (it overwrote a leftover, which keeps its creation time).

| Phase | What it does |
| --- | --- |
| **CreateNamespace / CreateNetwork** | Namespace labelled for a primary UDN (immutable, must be set at creation) and its Layer2 `ClusterUserDefinedNetwork`. |
| **CreateSecrets** | Pull secret, SSH key Secret. The GUI only supplies a public key, so the orchestrator generates an automation key pair; the user's key stays authorised. |
| **CreateVMs / CollectIPs** | Master VMs with the `l2bridge` binding and RWX **Block** root disks (explicit `volumeMode`), so they are live-migratable. Deterministic IPs via preseeded IPAMClaims (masters at base+100..). |
| **MCSRelay** | Creates the single **bastion** VM early, so it occupies base+12 before any pod can take it (an IPAMClaim does not remove an address from OVN's dynamic pool). |
| **DeployHAProxy** | Bastion load balancer (`status.loadBalancer: bastion`, all new clusters): records the bastion's cluster address as the API/Ingress target; no pods. Older clusters: two HAProxy pods (api, ingress) on the cUDN, dual-homed onto the external NAD with the wizard's static IPs. |
| **DeployDNS** | Pushes `dns.py` to the bastion: authoritative for the nested zone, forwards the rest. MCS (22623/22624) is relayed through the bastion on 12262/12264. |
| **GenerateISO / MountISO** | Agent ISO built in a Job in the operator namespace, converted to Block, distributed to the cluster namespace by snapshot handle, attached as a cdrom (RWO by design). Each ISO PVC carries `sos.octools.io/iso-generation`, the backend snapshot handle of the ISO's source snapshot `<cluster>-iso-block-snap`, set in the create request. GenerateISO deletes that snapshot once it has written a new ISO, so MountISO snapshots the new one (it only takes a snapshot that does not exist: a re-generated ISO never reached the nodes before) and a new ISO always has a new handle. A re-run keeps a PVC holding the current ISO and leaves its VM alone, also when the copy in the cluster namespace was re-made on the same handle. Older tags (the copy's UID) count when they are the current copy's; an untagged PVC (0.7.0 tagged with a separate update that lost conflicts) counts when it is not older than the copy. Only a PVC holding an earlier ISO (or an older tag of an earlier copy) gets its VM stopped, its root disk's boot sectors wiped (so the node boots the new ISO, not a stale bootloader) and the PVC recreated. |
| **PowerOn / ConfigureNodes** | Boot; an in-namespace Job pins node DNS to the bastion, finds the real rendezvous node and keeps a node-guard loop running. The engine skips both on an installed cluster, like every install phase (above). |
| **WaitBootstrap / WaitInstall** | `openshift-install agent wait-for` Jobs in the cluster namespace. |
| **PostInstall** | Stores kubeconfig + kubeadmin Secrets, ejects the ISO from the VM templates, then restarts the node VMs whose running instance still has it (`ejectISOFromRunningVMs`: the day-2 restart engine `restartNodes` with `goalEjectISO`, rolling by default, simultaneous for one node or with the restart-mode annotation; a failure fails the phase, and a re-run restarts only the nodes still holding the ISO), publishes optional host Routes, then runs the network self-test (below). After a failure with "no admin kubeconfig/kubeadmin password found", re-run PostInstall (once `<cluster>-installer-state` is usable), not an earlier phase: the cluster is installed but has no kubeconfig Secret yet, so it does not count as installed and an earlier phase replays the install (GenerateISO replaces the install state that holds its credentials, then MountISO wipes the masters for the new ISO). |
| **ConfigureStorage** (opt-in) | Nested storage — see below. Non-fatal: result on condition `StorageReady`. |
| **ConfigureVirtualization** (opt-in) | Installs OpenShift Virtualization in the nested cluster, patches the `kubevirt-csi` StorageProfile. Non-fatal: condition `VirtualizationReady`. The CNV Subscription (channel `stable`, Automatic approval), the StorageProfile's `claimPropertySets` and the class's `is-default-virt-class` annotation are set once; a re-run keeps what is there (it used to undo an admin's Manual approval, so a held-back CNV upgrade installed). |

## Node VM spec (`k8s.CreateVM`)

Tuned for nested OpenShift; `TestCreateVMNestedOpenShiftTuning` guards it.

- **Spread:** preferred pod anti-affinity per host (`kubernetes.io/hostname`) on `cluster` + `role` labels: two masters on one host lose etcd quorum with it. Preferred so small host clusters still fit.
- **Disk:** `ioThreadsPolicy: shared` + `dedicatedIOThread` on the root disk (etcd is fsync-latency bound). No `blockMultiQueue`.
- **No `networkInterfaceMultiqueue`:** KubeVirt creates one queue per vCPU with no cap; with CPU overcommit (requests are a fraction of the cores, `cpuAllocationRatio`) the extra vhost workers cause drops rather than throughput.
- `rng: {}`, `autoattachMemBalloon: false`.
- **`evictionStrategy: LiveMigrateIfPossible`:** a host drain migrates masters once they are migratable (after PostInstall's restart) and does not hang on them before (a cluster-wide `LiveMigrate` default would). Before that, the install PodDisruptionBudget keeps evictions away (below).

## Install PodDisruptionBudget (`installpdb.go`, `k8s/pdb.go`)

While the agent ISO (RWO) is attached, a node VM is not live-migratable, so an eviction is a VM restart: on hosts with a KubeDescheduler (`KubeVirtRelieveAndMigrate` profile) that restarted bootstrap hosts mid-bootstrap and masters mid-disk-write, and evicted phase Jobs (backoffLimit 1). The annotation `descheduler.alpha.kubernetes.io/prefer-no-eviction` does not help: virt-controller strips it from the pod.

- `<cluster>-install-no-evict`, labels `cluster` + `component: install-no-evict`, annotation `oct-shift-on-shift-virt/why` (who to ask). Integer `minAvailable: 1000000` (more pods than the namespace ever has) with `unhealthyPodEvictionPolicy: IfHealthyBudget`, selector `oct-shift-on-shift-virt/cluster=<cluster>`: node VMs, the bastion, phase Jobs, Ready or not. Not `maxUnavailable: 0` or a percentage: those make the disruption controller look up each pod's controller scale, and VirtualMachineInstances and Jobs have no scale subresource, so the budget did not hold (a descheduler still evicted a phase Job in testing).
- **Ensured** by the engine before every install phase from CreateVMs on (`installPDBPhase`; never for clones, whose disks have no ISO), so a resume, a retry after Failed or a deleted/edited PDB gets it back. A same-named PDB without the cluster label is refused, never adopted.
- **Released** after the last phase, before the Ready status write: only when every node VM's template **and** running instance are free of the ISO (`ISOState`: VMI `spec.volumes`, disks and `status.volumeStatus`; a stopped VM counts as free, a read error as holding it). Otherwise the PDB stays and the Ready message names the nodes; re-run PostInstall.
- **Deleted** before the Failed status write (`failInstall`) and at the start of teardown.
- Intended trade-off: host drains block while a cluster installs.
- **Nested virtualization** (`spec.virtualization`): `cpu.features` svm and vmx, both `optional`. KubeVirt's host-model CPU disables svm even on hosts with `kvm_amd nested=1`, so nested clusters got OpenShift Virtualization without `/dev/kvm`. libvirt turns the flag the host has into `require` and disables the other; no vendor detection, no node selector. ConfigureVirtualization reports `VirtualizationReady=True` only once a nested node advertises `devices.kubevirt.io/kvm`. Existing VMs are not changed: add the features to the VM and restart it, one master at a time.

## OpenShift release (`spec.ocpVersion`, `status.releaseVersion/releaseImage/installerImage`)

`spec.ocpVersion` is a minor (`5.0`, `4.22`) or an exact version (`4.22.14`, `5.0.0-rc.8`). `internal/release` resolves it through the OpenShift update graph (`RELEASE_GRAPH_URL`, default `api.openshift.com`; `RELEASE_ARCH`, default `amd64`): a minor is the newest GA release in `stable-X.Y`, then `fast-X.Y` (fast-5.0 also lists the 4.22 releases that upgrade into it; those are skipped); an exact version is looked up in stable, fast and candidate. With the graph unreachable only an exact GA version resolves, by tag in `quay.io/openshift-release-dev/ocp-release`. Results are cached 10 minutes.

- **OKD** clusters resolve differently (Quay tags, no graph): see "OKD" below.
- **Supported minors:** `release.SupportedMinors` = 5.0 and 4.22 (any release of them, e.g. `4.22.14`). `/api/v1/ocp-versions`, the wizard and Lab Defaults offer only these; the create API (400), a new cluster applied with `oc` (Failed before any phase) and the quick-cluster preview refuse other minors. Older minors only appeared to work while every cluster got 4.22.14; add one only with a real install test.
- **Create API** resolves once and refuses (400) an unknown or unpublished version.
- **Graph responses** are capped at 8 MiB (`maxGraphResponse`; real channels are ~150 KB).
- **GenerateISO** resolves once and records `status.releaseVersion` + `status.releaseImage` (payload by digest) before the Job; a re-run phase keeps them. The Job runs `oc adm release extract --command=openshift-install` from that payload (static binary, release pinned) with the `pull-secret.json` key of `<cluster>-install-config`, and writes `oc adm release info --image-for=installer` to the PVC; the orchestrator stores it in `status.installerImage`.
- **WaitBootstrap / WaitInstall** run in the cluster namespace, which has no internet, so they run that payload `installer` image (pulled by the kubelet with `<cluster>-pull-secret`). Clusters whose ISO was generated earlier have no `installerImage` and keep `sos-installer-helper:4.22`.
- Why: before this the version was whatever `openshift-install` was baked into `sos-installer-helper:4.22` when the image was built, so every cluster got 4.22.14 regardless of the wizard's choice.
- `GET /api/v1/ocp-versions` returns `items` (minors, newest first) and best-effort `latest` (`{"4.22":"4.22.22"}`) for the wizard and Lab Defaults labels.

## OKD (`spec.distribution`)

A nested cluster runs OpenShift (`distribution` empty or `OpenShift`, the default) or **OKD** (`distribution: OKD`), the community distribution. The field is set at creation and never changes (CEL rule on `spec` in `deploy/crd.yaml`: a cluster's ISO, install state and day-2 operator choice all depend on it). Code: `release.Distribution`, `NestedClusterSpec.Dist()`, `src/utils/distribution.ts`.

- **Releases:** OKD has no usable update graph (`amd64.origin.releases.ci.openshift.org/graph` ignores the channel and lists nightlies), so `release.ResolveFor` lists the tags of `quay.io/okd/scos-release` through Quay's REST API (`filter_tag_name=like:X.Y.`, paged, cached 10 minutes like the graph). A minor is the newest `X.Y.Z-okd-scos.N` tag (early candidates `okd-scos.ec.N` are never picked); an exact `X.Y.Z-okd-scos.N` is that tag. The image is pinned by the tag's manifest digest; a multi-arch tag (some older 4.22 releases are manifest lists) resolves to its `linux/<RELEASE_ARCH>` image through Quay's manifest API, a regular single-arch payload, and a list without that architecture is skipped for a minor. `OKD_RELEASE_REPO` overrides the repository (it must be on quay.io: tags are listed through Quay's API). `release.OKDSupportedMinors` = 5.0 and 4.22 (same rule as OpenShift: add a minor only with a real install test). `SupportedFor` refuses an OKD release name for OpenShift and the reverse, so a release is never looked up in the wrong place. `/api/v1/ocp-versions?distribution=OKD` serves the wizard and Lab Defaults.
- **Pull secret:** optional. Without one in the spec or `pullSecretRef`, CreateSecrets stores OKD's documented placeholder (`crd.OKDPlaceholderPullSecret`). The lab default pull secret is **never** used for OKD: it is the Red Hat pull secret kept for OpenShift clusters, and Red Hat registry credentials do not belong in a community cluster. A pull secret given for the cluster itself still wins (a private registry, for instance). OpenShift clusters still need one (the wizard and the quick card refuse otherwise).
- **Install:** the same agent-based flow; the OKD payload carries the installer, the agent-installer images, `network-tools` and the KubeVirt CSI images, all public. GenerateISO logs "installing OKD release".
- **Nested virtualization:** `configure-virtualization.sh` with `VIRT_DIST=OKD` installs the community **KubeVirt HyperConverged** operator (package `community-kubevirt-hyperconverged`, namespace `kubevirt-hyperconverged`, HyperConverged `kubevirt-hyperconverged`) from whichever catalog offers the package (its default channel; on OKD 5.0 that is the built-in `community-operators` catalog, channel `stable`, which works with the placeholder pull secret), with an **AllNamespaces** OperatorGroup (no `targetNamespaces`: the community CSV refuses Red Hat's OwnNamespace with `UnsupportedOperatorGroup`). When no catalog offers it within `OKD_CATALOG_WAIT` (300 s), it adds the public OperatorHub.io catalog (`operatorhubio-catalog`, `quay.io/operatorhubio/catalog:latest`, label `app.kubernetes.io/created-by: oct-shift-on-shift-virt`) and subscribes from it. That catalog stays in the nested cluster and follows `:latest`; the Subscription uses Automatic approval like Red Hat's `cnv.yaml`, so the operator upgrades as the catalog publishes (documented in the README; an admin's Manual approval survives re-runs). Not pinned by digest on purpose: a frozen catalog would never get fixes. The OpenShift path is unchanged (`cnv.yaml`, `openshift-cnv`). The UI names it "KubeVirt (community HyperConverged)" for OKD clusters.
- **Quick clusters and Express:** Lab Defaults `distribution` sets the quick clusters' distribution (its version list follows it); an Express clone inherits its master's distribution (`crd.ApplyMaster`).
- **OKD host:** Shift-on-Shift also runs *on* OKD with the community KubeVirt HyperConverged operator. The one host difference is where the golden images live: `bastionImageNamespace` uses `openshift-virtualization-os-images` when that namespace exists, else `kubevirt-os-images` (the community operator's; both bind `os-images.kubevirt.io:view` to every authenticated user, so any namespace may clone). It checks namespaces, which the orchestrator may read, not DataSources, which it may not. `BASTION_BASE_IMAGE_NAMESPACE` overrides it (on the preserve-env list). The wizard starts on OKD when the host's ClusterVersion says `okd` (`hostDistribution`), until the user picks a distribution or a version; Lab Defaults stay explicit.

## Network self-test (condition `NetworkReady`)

End of PostInstall, every cluster, non-fatal (`network_selftest.go`, `manifests/network/selftest-network.sh`, run by `runScriptJob` in the cluster namespace with the shared `kubevirtcsi/lib.sh`). Checks, in order, each failing with its own message: all nodes Ready; network operator Available and not Degraded; `openshift-dns` `ds/dns-default` rolled out with every pod Ready (4 min; fails naming the unready pod, its ready/containers and its last `dns` log lines); a client pod reaches a server pod on another schedulable node; `kubernetes.default.svc/readyz` by ClusterIP, then by name; a service created during the test answers by ClusterIP ("service routing broken"), its name resolves in the pod with `getent` ("DNS not following the API", this is what catches cluster DNS that stopped following the API), then HTTP by name (180 s window for the three). On a failure the script prints a bounded `DIAG ` block after the `FATAL` line: network operator conditions, on Cilium `cilium-dbg status --brief` and a 10 s `cilium-dbg monitor --type drop` sample filtered to `Policy denied` (from the agent on an unready dns pod's node), CoreDNS `error|Failed|timeout` lines, dns-default readiness. The Job is deleted, so `networkFailure` keeps the evidence: the tail of the block (3000 chars) goes to the orchestrator log, a short form after the FATAL message into the condition. Test pods use `network-tools` from the nested release payload (restricted pod security). Why: the installer's wait-for only needs every operator Available, and a Cilium test cluster reached Ready that way while new services never resolved. To re-run on a live cluster, patch `.status.phase` to `PostInstall`.

## Nested storage (`spec.storage`, `spec.virtualization`)

Upstream **kubevirt/csi-driver in split mode** (`orchestrator/internal/orchestrator/storage.go`, `manifests/kubevirtcsi/`):

- **Host side** (cluster namespace): controller Deployment (restricted-v2, non-root), SA `kubevirt-csi` with a namespace-scoped Role (DataVolumes, VM/VMI get, add/removevolume, VolumeSnapshots, PVC get/patch). The only cluster-scoped grant is the shared `oct-sos-kubevirt-csi-pv-reader` ClusterRole (`get persistentvolumes`, needed for expansion), bound per cluster.
- **Nested side**: node DaemonSet, `kubevirt-csi` default StorageClass, optional `kubevirt-csi-snapclass`. Applied by a Job in the cluster namespace (the orchestrator pod cannot reach nested IPs).
- **Images**: from the nested cluster's own release payload (`oc adm release info --image-for`), pinned by digest. No third-party registries.
- **Host class**: `spec.storage.infraStorageClassName`; empty means the host's default virtualization class, else its default class, resolved the first time. Re-runs read the class back from the controller's `driver-config` (`infraStorageClass`): resolving the default again recreated the nested `kubevirt-csi` StorageClass on a new host default.
- **Enforcement**: `infraStorageClassEnforcement` is set explicitly (upstream defaults to allow-all): exactly one host class, no host default. Snapshots need **both** the host `storageSnapshotMapping` and the nested class parameter `infraSnapshotClassName`; the host VolumeSnapshotClass is matched by driver (the host default class may belong to another driver).
- **Nodes** have no providerID, so they are annotated `csi.kubevirt.io/infra-vm-name/-namespace` (matched by InternalIP) **before** the node plugin starts.
- **Nested profile**: built from the host StorageProfile of the infra class (`nestedClaimPropertySets`). RWO Block + RWO Filesystem always (the driver never sets an infra volume mode, so they work on any host class); RWX Block only if the host class has RWX Block, because on a Filesystem-only host class a second hotplug of the same disk fails and pauses the first VM. The nested StorageClass carries `rwxBlock: "true"|"false"` for the same decision.
- **Quota**: ResourceQuota `<cluster>-storage` on `requests.storage` = existing non-CSI PVCs + allowance (default 100 GiB) + 180 GiB if virtualization is on. Recomputed on every run (day-2 virtualization adds its 180 GiB that way): change it through `spec.storage.allowanceGi`, a hand edit is reset. CDI imports through a same-size `prime-` PVC, so a disk counts twice while it imports: a nested cluster that runs Shift-on-Shift itself (its own VMs on `kubevirt-csi`) needs an allowance for its guests' root disks at that peak (found with OKD-on-OKD: three 120 GiB masters exceeded the 200 GiB allowance and two of the disks waited on the quota).
- **Self-test** Job: PVC → write → new pod (re-attach) → read → delete. `StorageReady=True` only after it passes.
- CDI has no StorageProfile defaults for `csi.kubevirt.io` (upstream kubevirt/containerized-data-importer#4323); the snapshotter RoleBinding is missing upstream (kubevirt/csi-driver#398) — both handled here.

## Network plugin (`spec.network.networkType`, `cniVersion`)

OVNKubernetes (default, empty) or the open-source **Calico** / **Cilium**, chosen on the wizard's Network step together with a version (latest or previous release). Code: `orchestrator/internal/cni/`.

- **Only OCP 4.22+**: the agent installer passes `networkType` to assisted-service, whose `network_type` enum gained `Calico`/`Cilium` in the 4.22 payload (4.18-4.21 accept only OVNKubernetes). `cni.Validate` (called from `ValidateNetwork`) and `networkPluginProblems` in `src/utils/network-check.ts` refuse older versions. Single-node would also need OVNKubernetes; the wizard has no SNO topology.
- **Manifests are embedded**, generated by `hack/update-cni-manifests.sh` (Calico: the release's `ocp.tgz`; Cilium: `helm template` with the OpenShift settings). The offered versions are the version directories under `manifests/<plugin>/`, newest first: keep two. Per-cluster values (`api-int` host, pod CIDR) are `__SOS_*__` placeholders or `*.yaml.tmpl` files we own.
- **GenerateISO** adds them to the `<cluster>-install-config` Secret as `cni-*.yaml` keys (~50 KB) and the Job copies them into `openshift/` (custom manifests) before every `agent create image` attempt.
- **Encapsulation is required**: nested nodes are on an OVN Layer2 network with port security, so packets with pod source addresses are dropped. Calico: our Installation CR sets VXLAN with BGP off (eBPF dataplane as upstream). Cilium: `routingMode=tunnel`, VXLAN.
- **No kube-proxy**: Calico eBPF and Cilium kube-proxy replacement reach the API through `api-int` (the bastion load balancer); both ship `Network.operator.openshift.io` with `deployKubeProxy: false`.
- **Calico DNS**: the tigera-operator runs host-network with `ClusterFirstWithHostNet`, i.e. cluster DNS, which cannot exist before Calico, so `api-int` never resolved (operator stuck in Init:Error). The update script pins its `dnsConfig` to `__SOS_DNS_IP__` = `status.dnsIPcUDN` (nested DNS on the bastion); the operator copies its DNS settings to calico-node. Do not use the load balancer IP instead: the API certificate covers `api-int` and 172.30.0.1, not that address. Cilium resolves through the node resolver and needs nothing.
- **Cilium and OpenShift's default NetworkPolicies**: OpenShift ships deny-all + allow policies in its own namespaces. Two of their conventions do not carry over to Cilium: egress to the host-network API servers is an `ipBlock` (Cilium matches node IPs only with `policyCIDRMatchMode=nodes`; without it CoreDNS lost its API watch and new services never resolved), and ingress from host-network pods uses the OVN-only label `policy-group.network.openshift.io/host-network` (the `sos-openshift-host-network` CiliumClusterwideNetworkPolicy allows `host`/`remote-node` ingress, `enableDefaultDeny: false`). Do not rely on `policyCIDRMatchMode=nodes` for the API servers: anything that rewrites `cilium-config` can drop it (seen on an Isovalent-managed cluster; then every CoreDNS pod started afterwards never synced, `Policy denied` to `host`/`kube-apiserver` :6443, while older replicas kept their connections), and Isovalent's enterprise agent refuses to start with CIDR match mode at all. So the `sos-openshift-apiserver-egress` CiliumClusterwideNetworkPolicy allows every endpoint's egress to the `kube-apiserver`/`host`/`remote-node` entities on TCP 6443 (by entity, not CIDR, so it works without `nodes` and survives cilium-config rewrites; `enableDefaultDeny: false`, so it only adds an allow; all endpoints because OpenShift's policy-carrying namespaces share no label and grow every release). `TestCiliumAllowsAPIServerEgressByEntity` guards it. `nodes` stays in the upstream manifests for the other OpenShift ipBlock rules that target node IPs (ports other than 6443). Check with `cilium-dbg monitor --type drop` in a cilium pod: a healthy cluster shows no `Policy denied`.
- **Third-party images** (quay.io/tigera, quay.io/calico, quay.io/cilium) are pulled by the nested cluster only; disconnected installs need OVN-Kubernetes. Nothing changes on the host cluster. Every image in the embedded manifests is pinned by digest (`tag@sha256:`, multi-arch index digest): the update script resolves Calico's tags with `oc image info` and fails on anything unpinned, and `TestEveryImagePinnedByDigest` guards the result. The component images the Tigera operator deploys itself (calico-node, typha, cni, …) are pinned by the generated `ImageSet` `calico-<version>` (`03-imageset.yaml`): its image list comes from the operator's own `pkg/components/calico.go` at the operator tag in the bundle (`hack/calico-images.py`), because the operator rejects unknown images and fails a component whose image is missing. FIPS variants are left out (same image name, one digest per name; the nested clusters do not run FIPS Calico). `TestCalicoImageSet` checks the name and digests. Digests come from `skopeo inspect --raw` + `skopeo manifest-digest` (multi-arch index).

## Bastion

One VM per cluster (CentOS Stream 9 DataSource): nested DNS, MCS relay, SSH as `core`. With *Graphical bastion* it also installs Xfce + lightdm (EPEL) and a Firefox policy whose homepage is the nested console. The desktop installs from the `sos-desktop-install` oneshot unit, which waits for DNS (resolv.conf is 127.0.0.1 and `dns.py` only arrives with DeployDNS) and retries until it succeeds. USB tablet input keeps the cursor aligned in the VM console.

## Security constraints (do not regress)

- Never change the host cluster's nodes, MachineConfigs or shared operators' configuration.
- Nothing privileged on the host; no new SCC grants beyond the per-cluster `anyuid` bindings, which teardown removes (a leftover binding grants anyuid to whoever recreates that namespace + SA).
- The orchestrator can only grant what it holds (RBAC escalation prevention). `oc auth can-i` false-negatives on `subresources.kubevirt.io`; test a Role with a server-side dry run instead.
- Credentials written by Jobs go straight into Secrets — never `oc apply` a Secret (the token would land in the last-applied annotation) and never print tokens to logs.
- `GET /clusters/{name}/kubeconfig` and `/kubeadmin` read the Secrets **with the caller's token** (`readCredential`, `k8s.GetSecretDataAsUser`), never the orchestrator's ServiceAccount: only users who can `get secrets` in the cluster's namespace get them, whatever `AUTH_MODE` is (a refusal is a 403 the Manage tab shows). Both routes are also `Sensitive` in the backend-security-kit table (`sensitiveRoutes`), so the kit enforces their checks (`get` on the NestedCluster, `get secrets` in its namespace) in audit mode too. `GET /clusters/{name}` and the create responses drop `spec.pullSecret`, `spec.sshPrivateKey` and `spec.bastion.password`, the `kubectl.kubernetes.io/last-applied-configuration` annotation (a cluster created with `oc apply` holds the same secrets there) and `metadata.managedFields` (`redactSpec`). The patches that clear those spec fields once they are in Secrets also remove that annotation (`clearSpecPatch`), and every live watch event runs `scrubStoredSecrets`: once CreateSecrets has run and every secret found is in its Secret, one patch clears what is left in the spec or the annotation (clusters applied before this, or `oc apply` run again on an installed cluster); nothing to clear, no request. Request bodies are capped at 1 MiB (413).

## Network settings guardrails

Two kinds of addresses, easy to mix up: the **internal VIPs** (`spec.network.apiVIP/ingressVIP`, base+10/+11 of the internal cUDN subnet, set automatically by the wizard) and the **external IPs** (`spec.externalAccess.apiIP/ingressIP`, free addresses on a reachable VLAN, always typed in by the user, plus the VLAN `gateway` and `prefixLength`; the bastion takes them, see below).

`crd.(*NestedClusterSpec).ValidateNetwork()` (`orchestrator/internal/crd/validate.go`) refuses settings that can only produce a broken cluster: blank or invalid external IPs (they made the annotation `"ips":["/24"]` and the HAProxy pod never started), external IPs equal to the internal VIPs or inside the internal, pod or service networks, the same address twice, addresses in different VLAN subnets or on the network/broadcast address, no NAD, an internal network smaller than /24 or overlapping the pod/service networks. It runs in the create API (HTTP 400 with the reasons) and at the start of a new cluster's reconcile (so `oc apply` is covered); existing clusters are never re-checked. The wizard runs the same rules (`src/utils/network-check.ts`): Next stays disabled on Network and External Access, and Deploy is blocked while any problem remains. Keep the two in step.

**Host node network** (`crd.(*NestedClusterSpec).CheckHostNetwork`, `orchestrator/internal/crd/hostnetwork.go`): the internal network must not contain a host node's `InternalIP`/`ExternalIP`, nor overlap the node network OVN-Kubernetes publishes in `k8s.ovn.org/node-primary-ifaddr`. Why: OVN-Kubernetes requires UDN subnets not to overlap the node network; on a host that was itself a nested cluster on `10.100.0.0/16`, a cluster with the default subnet had working DNS but no egress from its cUDN, so the agent's connectivity check failed and assisted-service never started. Node addresses are read at runtime (`k8s.HostNodeAddresses`, ClusterRole `nodes` get/list); it runs in `createNestedCluster` (400 naming the node address and a free range) and at the start of a new cluster's reconcile, like ValidateNetwork, and is skipped (logged) when nodes cannot be listed. `GET /api/v1/host-network` returns the addresses plus `suggestedCudnSubnet`, the first free entry of a fixed candidate list that starts with the default `10.100.0.0/16` and skips the nested pod/service networks (`crd.FreeCUDNSubnet`). The quick cluster (`BuildQuickSpec`) and the wizard's untouched default use that suggestion; the wizard's `hostNetworkProblem` blocks Next/Deploy and is skipped if the endpoint fails.

## Bastion load balancer (`status.loadBalancer: bastion`)

New clusters get no HAProxy pods. The bastion VM (`bastion.go`, `bastionlb.go`) has a second NIC (`external`, bridge binding, MAC pinned by `externalMAC(cluster)`) on the selected external network, copied into the cluster namespace (`externalNADInClusterNs`). It works the same on Linux-bridge and OVN localnet networks: the guest sets its own addresses, so the NAD needs no IPAM.

- **cloud-init:** `sos-external.sh` finds the NIC by MAC and uses NetworkManager to set `apiIP/prefix` and `ingressIP/prefix`, `ipv4.never-default`, a table-100 default route via `externalAccess.gateway`, and rules `from <apiIP>/<ingressIP> lookup 100` (rp_filter 2). Replies to any client outside the VLAN leave through the VLAN gateway; everything else keeps the cluster network's default route. Nothing lab-specific: no address ranges are hardcoded.
- **Balancer:** `lb.py` (Python, ships in the cloud image; no package install, works disconnected) is the old MCS relay generalised: 6443/22623/22624 to the masters, 443/80 to every node, 12262/12264 kept. Round-robin, next backend on a refused or timed-out connect (2 s), connect timeout cleared afterwards so watches survive. VM to VM traffic is allowed, so MCS needs no relay hop.
- **Health checks:** forwarding stays L4 pass-through; separate per-backend probes defined in `/etc/sos-lb.json` (`checks` + `frontend_checks`, rendered by `configJSON()`): API `https://<master>:6443/readyz`, MCS `https://<master>:22623/healthz` (also gates 12262) and `http://<master>:22624/healthz` (also gates 12264), all every 5 s, timeout 5 s, rise 2, fall 3; Ingress `http://<node>:1936/healthz/ready` for 80 and 443 (10 s, timeout 5 s, rise 2, fall 2). Only HTTP 200 is healthy, TLS not verified. Listeners bind before the first probe; backends start healthy. Healthy backends are tried first (round-robin), then the others, keeping the per-connection fallthrough. Only transitions go to the `sos-lb` journal (a compact cluster has one node failing 1936 for good). **Fail-open:** with no healthy backend, all are used (logged once), so the gradual agent-based install is never blocked. Logic tested by `bastionlb_py_test.go` (runs lb.py under local `python3`). lb.py only reaches a bastion through cloud-init at VM creation.
- **DNS:** `api`, `api-int` and `*.apps` resolve to the bastion's cluster address (`useBastionAsLoadBalancer` sets `APIVIPCUDN`/`IngressVIPCUDN` to it). With `platform: none` that is the standard single-LB setup.
- **DeployDNS job** also checks that both external addresses are on the bastion and that 6443/22623/22624/443/80 listen (`LB_EXTERNAL_IPS`), and fails with the bastion's journal otherwise.
- **Why not pods:** the pods' default route pointed at the cluster network, so clients outside the VLAN never got replies, and on Linux-bridge NADs (no IPAM) they got no static address at all. Fixing that in pods needs NET_ADMIN; a VM has its own routing table.
- `GetVMIIP` prefers the `default` interface so the external address is never taken for the bastion's cluster address. Clusters without the marker (created earlier) keep the HAProxy-pod path unchanged.

## Lab defaults and the quick compact cluster

One profile of lab defaults in the Secret `sos-lab-defaults` (operator namespace): `pullSecret`, `sshPublicKey`, `settings.json` (`baseDomain`, `ocpVersion`, `storageClassName`, `ipPool`, `masterCores/MemoryGi/DiskGi`). Admins write it from the **Lab Defaults** tab through the Kubernetes API with their own permissions (only changed keys are patched; the pull secret is write-only). The orchestrator only reads it.

- `GET /api/v1/defaults`: what is set (`pullSecretSet`, SSH key + fingerprint, settings); **never the pull secret**.
- `createSecrets`: empty `pullSecret`/`sshKey` in a cluster are filled from the lab defaults (pull secret: spec > `pullSecretRef` > lab defaults > legacy `pull-secret`; for OKD: spec > `pullSecretRef` > OKD placeholder). A pull secret sent in the spec is copied into the cluster's Secret and then **removed from the NestedCluster object** (`clearSpecPullSecret`); later phases read the Secret. `sshPrivateKey` is handled the same way (`clearSpecSSHPrivateKey`); sent without a public key, its public half is derived and stored with it (the lab defaults' SSH key is not used then: it would not match the private key). The SSH key Secret is always `<cluster>-ssh-key` (`sshSecretNameFor`); `spec.sshKeyRef` is refused (create API 400, a new CR applied with `oc` goes Failed).
- **Quick compact cluster** (Install tab card): `GET /api/v1/quick-clusters/preview?name=` returns the exact plan (`crd.BuildQuickSpec`: 3 masters at the default size, two free addresses from the default pool, wizard network defaults) or the reasons it cannot be created; `POST /api/v1/quick-clusters` takes **only the name** and creates through the same path as the wizard (`createNestedCluster`: network checks, address availability, pool membership).
- The wizard blocks Deploy only when there is no pull secret in the form or the lab defaults.
- Profile extras: `bastionGraphical` (desktop on quick clusters by default), `nestedStorage` / `nestedStorageClass` / `nestedStorageAllowanceGi` (KubeVirt CSI) and `nestedVirtualization` (implies storage). The quick request may override only `sshPublicKey`, `graphical`, `desktopUsername` and `desktopPassword` (`crd.ApplyQuickOverrides`; desktop credentials only with a desktop; the password goes to the `-bastion-password` Secret and is cleared from the CR as in the wizard). The card pre-fills the SSH key from the profile and sends it only when edited.
- PowerOn is safe to repeat after an orchestrator restart: VMs that are Starting/Running count as started, and KubeVirt's "VM is already running" is success (`k8s.vmAlreadyStarted`).

Delete: the confirmation needs the cluster name typed. The API's status write before deleting is retried on conflict and never blocks the delete (a conflict during an install used to return "failed to initiate deletion" and delete nothing; `TestDeleteSurvivesStatusConflict`). A delete that interrupts an install is logged as "reconciliation cancelled", not as phase errors.

## IP pools (`IPPool`, IP Pools tab)

`ippools.octools.io` (`deploy/crd.yaml`, namespaced, lives in `oct-shift-on-shift-virt`): `nadName` (always `default/<name>`: pools are shared, so they never reference a NAD in a project namespace; enforced by the CRD pattern, `Validate()` and the form), `prefixLength`, `addresses` (single IPv4 or ranges `a-b`, at most 4096), optional `gateway`/`description`. Usage is never stored: an address is in use while a NestedCluster on the same NAD references it (`crd.ExternalAddressUse`), so deleting a cluster frees its addresses.

- **IP Pools tab** (`src/components/IPPoolsTab/`): lists pools with usage from `GET /api/v1/ippools` (orchestrator), and creates or deletes pools through the Kubernetes API **with the user's own RBAC** (cluster admins by default). The orchestrator only reads pools (`ippools` get/list/watch).
- **Wizard:** External Access has an "Address source" choice. A pool fills `nadName`/`prefixLength` and offers its free addresses (first two preselected); the CR records `externalAccess.ipPool`.
- **Create API:** refuses (409) external addresses another cluster already uses on the same NAD (`CheckAddressesFree`, also for manual entries), and when `ipPool` is set, network/prefix/addresses that do not match the pool (`CheckPool`).

## Teardown

`DeleteCluster` removes VMs, Jobs, the API Route (operator namespace), ISO snapshots/PVCs, cluster-scoped bindings (anyuid, CSI pv-reader), then stops everything in the cluster namespace and waits for its pods to be gone (below), force-deletes the namespace **only if this cluster created it**, and deletes the cUDN last (label `oct-shift-on-shift-virt/cluster=<name>`, `k8s.NamespaceOwnedBy`). Create refuses an existing namespace it does not own (API 409 before anything is created; `CreateNamespace` also refuses) and system namespaces (`openshift*`, `kube-*`, `default`, the operator namespace; `crd.ValidateClusterNamespace`). Before this, a CR naming an existing namespace adopted it, and deleting the cluster wiped it. The cleanup finalizer is released on both deletion paths; a 2-minute resync re-drives any stranded deletion (one with no teardown running in this orchestrator).

**Pods, then namespace, then cUDN** (`teardown.go`). In a namespace it owns, teardown deletes every VM, VMI, Deployment, DataVolume and Job (background propagation), then every remaining pod, and polls until no pod is left (`namespaceDrainTimeout`, 6 minutes; pods recreated meanwhile are deleted again; pods are never force-deleted). Only then is the namespace deleted, and the cUDN only once the namespace is gone. If pods are still there at the timeout, teardown fails with the pod names (phase Failed, "Deletion failed: ..."), keeps the namespace and the cUDN, and the 2-minute resync retries. In a namespace it did not create, only objects labelled `oct-shift-on-shift-virt/cluster=<name>` are stopped and waited for, and the cUDN is kept while any other pod remains there. Why: OVN-Kubernetes keeps the default-network IPs of primary-UDN pods in the nftables set `udn-pod-default-ips-v4` on every node and drops host traffic to them; deleting the cUDN and the namespace in the same second while pods were still terminating left those IPs in the set (OCPBUGS-153526), and host traffic to regular pods that later reused them (kube-apiserver to openshift-apiserver/oauth) was dropped until ovnkube-node restarted. This is a mitigation; the fix belongs in OVN-Kubernetes. A finished pod in the namespace also keeps its IP in the set until the pod object is deleted, so ConfigureNodes deletes its Job once its logs are read (the `RENDEZVOUS_IP` / `INSTALLER_ARGS_RESULT` lines go to the orchestrator log first; nothing reads that pod later) and its TTL is 1 hour (was one week) for failed runs.

Snapshots shared into the cluster namespace (the agent ISO, an Express clone's golden disks) are backed by cluster-scoped VolumeSnapshotContents named `<snapshot>-<first 8 hex of the NestedCluster UID>-content` (`snapshotContentName`), so every install gets new names. A MountISO re-run keeps an existing pair bound to the same handle, whatever its content is called (clusters built before keep `<cluster>-iso-content`), ready or not (it then waits for it); only a wrong `volumeSnapshotRef` UID, a wrong handle or a snapshot/content being deleted gets a new pair. Otherwise the pair is swept and redone. The contents are `deletionPolicy: Retain`: the backend snapshot is the source snapshot's (the ISO's in the operator namespace, an Express master's golden snapshot) and the source's own content deletes it, so deleting a copy needs no CSI call and no snapshotter secret. ISO copies were Delete up to 0.7.0, without the deletion-secret annotations only dynamically created contents get: on ceph-csi the sidecar could never delete them ("provided secret is empty"), the VolumeSnapshot waited for its content, and every teardown sat out the 2-minute wait plus the stuck-namespace path (about 7 minutes). Copying those annotations was rejected: a copy's delete would then destroy the backend snapshot the source still uses. Teardown and that sweep use `k8s.DeleteClonedSnapshots`: switch the contents still Delete (earlier copies) to Retain, then delete the VolumeSnapshots, then every content whose `volumeSnapshotRef` points at them (any name), wait once until all are gone (5 s polls; a failed delete does not stop the others), and remove the finalizers of a content still terminating after the grace period with its snapshot gone (the CSI sidecar never finishes a bound content whose VolumeSnapshot it did not see being deleted; `releaseContent`, shared with the stuck-namespace path, logs its `snapshotHandle`). Before this, such a leftover kept the fixed name taken and a redeploy under the same name failed at MountISO. Teardown logs the ISO source snapshot's content when it is `Retain` (a Retain VolumeSnapshotClass keeps that backend snapshot after teardown; `k8s.RetainedContent`). Per-cluster ClusterRoleBindings (anyuid, pv-reader) are named after the cluster: one left by an earlier cluster that binds another ServiceAccount is replaced, not reused.

The cUDN is named exactly `spec.clusterName` (do not rename it: existing clusters depend on it) and carries the same label. `CreateCUDN` reuses an existing cUDN only if it has `oct-shift-on-shift-virt/cluster=<name>`, is not terminating and its `namespaceSelector` selects the cluster's namespace (`k8s.CUDNProblem`); otherwise CreateNetwork fails with the reason ("a network named X already exists and isn't managed by Shift-on-Shift; choose another cluster name", "belongs to nested cluster Y", "still being deleted", "is for namespace Z"). The create API checks the same before anything is created (`cudnConflict`: 409 with the same message; an existing NestedCluster of that name is reported first as "a cluster named X already exists") and the quick-cluster preview lists it as a problem. `DeleteCUDN` deletes only a labelled one and logs and skips anything else, so tearing down cluster `lab` never deletes an admin's own cUDN `lab` (`TestCUDNNotOursIsNeitherAdoptedNorDeleted`, `TestDeleteClusterKeepsForeignCUDN`). Every cUDN this tool has created carries the label.

**Uninstall** (`docs/uninstall.md`, `hack/uninstall.sh`, dry run unless `--yes`): remove the plugin entry from `spec.plugins` (no new clusters from the console), delete the NestedClusters and wait for the finalizers, repeating the delete on every check (orchestrator must be running; checked before anything changes), stop the orchestrator, then the CRDs, cluster RBAC (bindings first; per-cluster bindings by the label, everything else by exact name), the ConsolePlugin, the namespace. A new cluster-scoped object or name must be added there too; `TestUninstallScriptMatchesCode` and `TestUninstallOrder` (fake `oc`) cover it.

Deletion bookkeeping (`engine.go`): every reconcile has its own `reconcileRun` entry, and every teardown clears the `deleting` mark when it ends, whichever path started it (Deleting phase or finalizer). A live (non-deleting) event clears a stale mark. Before this, a cluster deleted and re-created with the same name could not be deleted again until its install timed out. Covered by `engine_delete_test.go`.

## VM power state (`vms` in the cluster API)

The phase means "installed", not "running": Ready stays Ready when the VMs are stopped (day-2 storage, Express masters and host routes gate on `PhaseReady`, so never derive the phase from power). Since 0.8.2 the API reports the VMs' live power state instead (`internal/api/vmpower.go`):

- `GET /api/v1/clusters` items and `GET /api/v1/clusters/{name}` (top level, beside `spec`/`status`; it is not stored in the CR) carry `vms`: `{"total": 4, "running": 0, "states": {"Stopped": 4}}`. `states` counts by KubeVirt `printableStatus`; a VM without one yet counts as `NoStatus` (KubeVirt's own `Unknown` means the VM's node is unreachable). `running` counts `Running` and `Migrating`. A cluster without VMs has `total: 0` (known), unlike a missing `vms` (unknown). List items also carry `clusterNamespace` (`spec.namespace`).
- A cluster's VMs are those in `spec.namespace` with label `oct-shift-on-shift-virt/cluster=<spec.clusterName>` (`k8s.ClusterLabel`): the rule Express uses for a cluster's VMs (`clusterVMs`), which `ListVMs` implements. Masters, workers, the bastion.
- Cost: the list makes one label-selected VM list across all namespaces, grouped by namespace and label (`k8s.ListAllClusterVMs`), and skips it when no listed cluster is Ready (the Masters tab polls the list); the detail makes one list in the cluster's namespace. Both reads time out after 5 s. No extra RBAC (the ClusterRole already lists VMs).
- A failed VM read leaves `vms` out (unknown); the request still succeeds. The failure is a warning at most once a minute, debug otherwise.
- **Security:** `vms` is read with the orchestrator's ServiceAccount and served behind the same permission check as the cluster routes, so it returns counts by state only, never VM names. Keep it that way: anything more specific belongs behind the user's own RBAC.
- The Manage tab (`VMPowerStatus.tsx`, `vmPowerIssue` is a small pure function) adds a second Label to a **Ready** cluster only, never to other phases (a master keeps its VMs stopped), and nothing when `vms` is absent: nothing when all run; red `No VMs` (total 0); red `VM error` (any state outside the known set, `Unknown` included); blue `Starting` (Starting, Provisioning, WaitingForVolumeBinding, WaitingForReceiver, NoStatus); blue `Stopping` (Stopping, Terminating); grey `Stopped` (all Stopped); grey `Not running` (none running, Stopped and Paused mixed); orange `Partly running (r/t)`. The explanation is the tooltip; the detail page also shows an inline alert with the per-state counts.

## Key code files

| File | What it does |
| --- | --- |
| `orchestrator/internal/orchestrator/steps.go` | Phase dispatch and most phase implementations, `DeleteCluster`. |
| `orchestrator/internal/orchestrator/engine.go` | Watch/reconcile loop, finalizer handling, deletion resync. |
| `orchestrator/internal/orchestrator/bastion.go` | Bastion VM, cloud-init user-data, DNS push. |
| `orchestrator/internal/orchestrator/configurenodes.go` | ConfigureNodes Job, node-guard, ops ServiceAccount. |
| `orchestrator/internal/orchestrator/storage.go` | ConfigureStorage / ConfigureVirtualization. |
| `orchestrator/internal/orchestrator/expose.go` | Optional edge proxy + passthrough Routes. |
| `orchestrator/internal/k8s/vm.go` | VM spec (l2bridge, RWX Block disks, ISO attach/eject). |
| `orchestrator/internal/crd/types.go` | Spec/status types, phase constants, `PhaseOrder`. |
| `orchestrator/internal/api/handlers.go` | REST API used by the UI. |
| `orchestrator/internal/cni/` | Calico / Cilium manifests (embedded) and validation; `GET /api/v1/network-plugins`. |

## RBAC

`deploy/install.yaml` ClusterRole `oct-shift-on-shift-virt-orchestrator` is the source of truth; the release bundle (`deploy/bundle.yaml`) is rendered from it. The orchestrator grants itself nothing at runtime: add any new permission there. Older builds created `sos-orchestrator-supplemental-v1`/`-v2` (ClusterRole + binding) at every start; every rule is in the base role (`TestBaseRoleCoversLegacySupplementalRules`), and the orchestrator now deletes exactly those two names at start (best effort, logged). Storage added: `subresources.kubevirt.io` add/removevolume (update), `persistentvolumes` get, `roles`/`rolebindings`, `resourcequotas`. Host network check added: `nodes` get/list (read-only). Auth log usernames: `authentication.k8s.io` `tokenreviews` create (the kit's `IdentifyUsers`, set in `cmd/main.go`; `TestBaseRoleAllowsTokenReviews`).

## Build

```bash
yarn install && yarn build
cd orchestrator && go vet ./... && go test ./...
```

`orchestrator/Containerfile` is the multi-stage build; `Containerfile.prebuilt` and `Containerfile.prebuilt.local` copy a binary built locally with `go build`. `orchestrator/build-push-rollout.sh` is a development helper: it builds that binary, pushes a development image and restarts the Deployment on the current `oc` context. Edit the image name in it to a repository of your own before using it, and use it only against your own cluster (CONTRIBUTING.md has the general way to try an orchestrator build). Test images on the cluster, not with local `podman run`.

## OpenShift and extension versions

Two axes in the catalog: git tag **`v0.x.x`** (semver) and optional branch **`ocp-X.Y`** when PatternFly or APIs diverge. Image tags **always** `<semver>-ocp<major.minor>` (e.g. `0.2.0-ocp4.22`). **Always publish both** `<semver>-ocp4.21` and `<semver>-ocp4.22` (same digest if bits match) — for the plugin **and** the orchestrator. Never overwrite a published tag.

- Git: `main` tracks the newest supported minor (currently **4.22**).
- PatternFly 6 on 4.22; do not mix PF majors on one branch.

## Navigation

This plugin **does not** register the Community Tools section or hubs. Open from the storefront **Compute** tile or `/community-tools/compute/shift-on-shift-virt`.

## No environment-specific hardcoding

Never bake in lab hostnames, StorageClasses, NAD names, VLANs, CIDRs, or similar. All cluster-specific values come from user input in the wizard or are read from the cluster at runtime. See the guide's rule ([8.6](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#86-no-environment-hardcoding)).

## PatternFly 6

Import from `@patternfly/react-core` ^6. Do **not** import PatternFly CSS. Prefix new CSS `sos-`. Include `CommunityDisclaimer` on tool pages.

## Companion images

| Image | Current version | Quay repo |
| --- | --- | --- |
| `oct-shift-on-shift-virt-orchestrator` | **0.9.0** | `quay.io/openshift-community-tools/oct-shift-on-shift-virt-orchestrator` |
| `sos-installer-helper` | **4.22** | `quay.io/openshift-community-tools/sos-installer-helper` (Jobs: `oc`, `openshift-install`, `python3`) |
| `sos-ssh-helper` | **1.0.0** | `quay.io/openshift-community-tools/sos-ssh-helper` (SSH Jobs; override `SSH_HELPER_IMAGE`). Must stay public: run `hack/check-images-public.sh` before releases. |

## Do-not-break list

Do **not** change unless you are deliberately migrating a live cluster:

- Route: `/community-tools/compute/shift-on-shift-virt`
- Plugin ID `oct-shift-on-shift-virt`
- CRD `nestedclusters.octools.io`

## Releasing

From 0.8.1 on, Shift-on-Shift Virt is a **module-owned release**: this repository publishes its own install bundle, `deploy/bundle.yaml`, at its `v<version>` tag, and the storefront catalog rows point at that commit. **A release needs no storefront release:** no storefront version bump, image or tag, only a catalog pull request with the new rows. The steps follow the guide, [3.7](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#37-release-images-bundle-tag-catalog-pull-request); the storefront side is in its AGENTS.md ("Module-owned bundles").

- **The bundle:** `deploy/bundle.yaml` is generated by the storefront's `scripts/render-module-bundle.sh` from `deploy/crd.yaml`, `deploy/install.yaml`. It joins them in the order below and pins every container image to `tag@sha256` (the lookup is anonymous, so it also proves the images are public). Never edit it by hand: change the manifests and render again at the next release. Between releases it stays at the last release, while `deploy/` on `main` may move ahead.
- **The rows** (one per OpenShift minor) keep the plain combined tag in `image` and add `gitRef: v<version>`, `deployURL` (the raw GitHub URL of `deploy/bundle.yaml` at the 40-hex commit the tag names), `deploySHA256` (the file's sha256) and `minStorefront: "1.7.0"`. Both rows share the bundle, so the `-ocp4.21` and `-ocp4.22` plugin tags must be the same build (the render script refuses otherwise).
- **The storefront's copy is frozen:** its `catalog/deploy/oct-shift-on-shift-virt.yaml` stays at 0.8.0, which the older rows still install from. Never regenerate it or bump its image.
- **A published release never changes:** never move a tag and never change a published row; fix a mistake with a new version.
- **Module CI** (the `module-bundle` job in `.github/workflows/ci.yml`, the storefront's reusable `module-bundle.yml`; the guide's [4.1](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#41-without-a-cluster)): on every pull request it checks `deploy/` against `spec.security` in the storefront's `catalog/tools/oct-shift-on-shift-virt.yaml` and the module rules, so a change beyond the declaration fails here, not in the catalog pull request. If the tool really needs more, widen `spec.security` in a storefront catalog pull request first, then rerun. On a `v*` tag it also checks the release bundle (committed, pinned, public, the tag's version, no drift from its sources) and puts its sha256 and the catalog rows in the job summary. Locally, from a storefront checkout: `yarn check-module --tool oct-shift-on-shift-virt --module <this repository>` (add `--tag v<x.y.z>` with the tag checked out).

**Steps (maintainers):**

1. **Bump** the version: `package.json` in both places, the plugin image in `deploy/install.yaml`, and the `oct-shift-on-shift-virt-orchestrator` tag only when that image changes, README and this file.
2. **Publish images:** `oct-shift-on-shift-virt:<version>-ocp4.22` and `-ocp4.21` on one digest, public. Never overwrite a published tag. `oct-shift-on-shift-virt-orchestrator` is published only when its code changes; a release that doesn't change it keeps its published tag (never re-push it), and the render pins that tag by digest.
3. **Render** from a clean checkout (needs git, Python 3 with PyYAML and `skopeo`; no credentials), listing the manifests in this order every release:

   ```bash
   <storefront>/scripts/render-module-bundle.sh --tool oct-shift-on-shift-virt --version <x.y.z> \
     deploy/crd.yaml deploy/install.yaml
   ```

   It writes `deploy/bundle.yaml` and prints its sha256. It never builds, pushes, commits or tags.
4. **Commit** `deploy/bundle.yaml` alone, open a pull request and squash-merge it.
5. **Tag** `v<x.y.z>` (annotated) on the squash commit and push the tag. Never create a branch with that name. Module CI runs on the tag and must pass; its summary shows the sha256 and the rows.
6. **Render again** with the same command, with `main` checked out at that commit: it prints the two catalog rows.
7. **Catalog pull request** in the storefront, from the checkout you rendered with: add the rows at the top of `versions` in `catalog/tools/oct-shift-on-shift-virt.yaml` (keep the older rows), run `python3 scripts/gen-catalog.py`, `yarn security-check --strict --local-bundles`, `scripts/validate-catalog.sh` and `yarn verify` (guide, 3.7, step 7). Then a maintainer seeds the public API; clusters on storefront 1.7.0 or later see the release within their one-hour sync.

**Limits of the storefront's apply engine** for anything in the bundle: never change an existing binding's `roleRef` or a Deployment's selector, use only kinds the storefront can apply, and put nothing in a namespace a cluster may lack. On update the bundle wins, except for the guide's preserve list ([section 5](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#5-updating-an-existing-extension)); objects a release drops stay on clusters.

## How releases reach clusters

- From 0.8.1 on, clusters install and update this tool from the release's own `deploy/bundle.yaml` ("Releasing" above), on storefront 1.7.0 or later, without a storefront update. 0.8.0 and older install from the storefront's frozen `catalog/deploy/oct-shift-on-shift-virt.yaml`.
- The orchestrator Deployment uses `strategy: Recreate`: two orchestrators must never drive the same clusters at once (MountISO, teardown sweeps). `TestOrchestratorRecreatesOnUpdate` guards it. A deleted pod is still replaced at once by its ReplicaSet, so the old one may overlap briefly then.
- Storefront updates converge the CRD and RBAC. Current storefronts replace the orchestrator Deployment's spec with the bundle's, keeping replicas, container resources an admin changed, and the values of the env vars named in its `communitytools.io/preserve-env` annotation (the settings admins tune per cluster: `AUTH_MODE`, edge proxy, bastion/DNS base images, release graph). A new admin-tunable env var goes on that list; `TestOrchestratorPreservesAdminEnv` checks that every listed name is one the orchestrator reads. Older storefronts only added new env vars and never changed existing values.
- Development builds: `orchestrator/build-push-rollout.sh` restarts the orchestrator on the **current `oc` context** (check it first); the plugin runs from a separate development tag. Never push dev builds to a published `<semver>-ocp<minor>` tag.

## Upstream items to track

- **kubevirt/csi-driver #398** (split-mode controller cannot patch VolumeSnapshotContents) is fixed upstream by #399. Keep our workaround ClusterRoleBinding `kubevirt-csi-controller-snapshotter` (in `manifests/kubevirtcsi/nested.yaml.tmpl`) until a csi-driver release with that fix is in the OpenShift payload we pull images from.
- **kubevirt/containerized-data-importer #4323** (no StorageProfile defaults for `csi.kubevirt.io`) is open; the proposal there is RWO defaults plus an `rwxBlock` StorageClass opt-in. ConfigureVirtualization writes the nested StorageProfile itself and the nested StorageClass already carries `rwxBlock`, so nothing changes here if it lands.

## Known limitations

- Nested ingress/apps are not exposed through host Routes (the nested router dispatches on Host); use DNS or the bastion desktop.
- Masters are not live-migratable until one restart after PostInstall ejects the ISO.
- Re-generating a cluster's ISO (a GenerateISO re-run) needs a CSI driver that deletes a snapshot while volumes restored from it exist (ceph RBD does): GenerateISO deletes `<cluster>-iso-block-snap` and MountISO creates the new ISO's under the same name, so on a driver that refuses, the old one stays terminating and MountISO fails after waiting 3 minutes for it.
- Live migration of a master holding a hot-plugged nested volume, and online resize through the automated install, are not yet validated (milestone M2 in the maintainers' plan; expected to work, not tested).

## Verify

```bash
yarn install
yarn verify   # ts-check, check-i18n, check-repo, build (same as CI)
cd orchestrator && go vet ./... && go test ./...
```

`yarn check-i18n --fix` adds missing translation keys. Contributor workflow and the maintainer-only release steps: [CONTRIBUTING.md](CONTRIBUTING.md).

Do not `oc apply` or push images unless asked.
