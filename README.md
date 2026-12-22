# Shift-on-Shift Virt (OpenShift Community Tools)

**Community project. Not officially supported by Red Hat.**

Standalone OpenShift Console plugin that deploys full, standalone OpenShift clusters on KubeVirt virtual machines — OpenShift-on-OpenShift, not HyperShift. A wizard collects the cluster definition; an orchestrator drives an agent-based install end to end and hands back a kubeconfig.

- **Plugin ID:** `oct-shift-on-shift-virt`
- **Version:** `0.9.0`
- **Image:** `quay.io/openshift-community-tools/oct-shift-on-shift-virt:0.9.0-ocp4.22`, `:0.9.0-ocp4.21` and `:0.9.0-ocp5.0` (`<semver>-ocp<major.minor>`, one digest; always publish every supported minor)
- **Orchestrator image:** `quay.io/openshift-community-tools/oct-shift-on-shift-virt-orchestrator:0.9.0-ocp4.22`, `:0.9.0-ocp4.21` and `:0.9.0-ocp5.0` (companion)
- **Git branch:** `main` tracks the newest supported minor (4.22); an `ocp-X.Y` branch is cut only when PatternFly or console APIs diverge

Validated on OpenShift **4.22** (PatternFly 6), installing nested OpenShift 4.22. Open from **Community Tools → Compute** after the storefront ([oct-storefront](https://github.com/openshift-community-tools/oct-storefront)) and this plugin are enabled.

## Features

- **IP Pools** — admins list the free addresses of an external VLAN once; the wizard then offers them, shows which are free, and the orchestrator refuses an address another cluster already uses.
- **Install wizard** — Cluster Basics, Topology, VM Sizing, Node Naming, Network, External Access, Storage, Credentials (including the optional graphical bastion), then Review & Edit Configs for the generated `install-config` / `agent-config`.
- **Latest OpenShift releases** — pick OpenShift 5.0 or 4.22 and the cluster installs the newest release of that version when the install starts (e.g. 4.22 → 4.22.22), looked up in the OpenShift update graph; an exact release such as `4.22.14` also works through the API. The wizard shows which release each version currently means. Older minors are not offered (not tested with this tool).
- **OpenShift or OKD** — choose the distribution per cluster (wizard) or for quick clusters (Lab Defaults). OKD, the community distribution, installs OKD 5.0 or 4.22 (the newest `X.Y.0-okd-scos.N` release from `quay.io/okd/scos-release`) and needs no Red Hat pull secret; its optional nested virtualization is the community KubeVirt HyperConverged operator.
- **Fully automated agent-based install** — no manual steps on the nested nodes; progress, a deployment log and per-node lifecycle are shown on the cluster page.
- **Network plugin choice** — OVN-Kubernetes (default), or open-source **Calico** or **Cilium** (latest or previous release) for nested OpenShift 4.22 and later. Their images come from the public upstream registries, so this needs internet access; Red Hat does not support these combinations.
- **Isolated networking** — each nested cluster gets its own namespace on a Layer2 primary user-defined network, with deterministic node addresses reserved up front.
- **One bastion VM per cluster** — nested DNS, the Machine Config Server relay and SSH access. Optionally an XFCE desktop whose browser opens straight on the nested console.
- **Live-migratable masters** — VMs use the `l2bridge` network binding and RWX Block root disks.
- **Host routes (optional)** — publish the nested API, console and login through the host cluster's router with a per-cluster CA, no extra DNS needed.
- **Credentials on the cluster page** — download the kubeconfig, reveal the kubeadmin password, copy an `oc login` command.
- **Nested storage (optional)** — the KubeVirt CSI driver gives the nested cluster a default `kubevirt-csi` StorageClass backed by one host StorageClass, with snapshots when the host has a matching VolumeSnapshotClass. All images come from the nested release payload. A storage quota on the cluster namespace caps host usage.
- **Nested OpenShift Virtualization (optional)** — installed and configured to use nested storage, so the nested cluster can run VMs. Plan for ~180 GiB of extra host storage for its boot images.
- **Add storage or virtualization later** — a Ready cluster's page offers both as day-2 actions, with a rolling or all-at-once restart of the nodes for virtualization.
- **Clean teardown** — deleting a cluster removes its VMs, disks, snapshots and namespace.

## Routes

- `/community-tools/compute/shift-on-shift-virt` — Install and Manage tabs
- `/community-tools/compute/shift-on-shift-virt/cluster/:name` — cluster detail

## Architecture

| Component | Description |
| --- | --- |
| Console plugin (`src/`, `console-extensions.json`) | Install wizard, cluster list and detail page. PatternFly 6. |
| Plugin nginx (`Containerfile`, `deploy/`) | Serves the webpack `dist/`. ConsolePlugin **oct-shift-on-shift-virt**. |
| Orchestrator (`orchestrator/`) | Go service behind the console proxy (`/api/proxy/plugin/oct-shift-on-shift-virt/orchestrator`). Watches `NestedCluster` resources and drives the install phases. |
| `NestedCluster` CRD (`deploy/crd.yaml`) | `octools.io/v1alpha1`. Spec, phase, phase history, per-node status, credential references. |
| Per-cluster namespace | Master VMs, the bastion VM, the user-defined network, two HAProxy pods (API and ingress VIPs), ISO disks. |
| Edge proxy (optional) | One shared pod in the plugin namespace that routes nested API traffic by TLS SNI. |

### Install phases

`CreateNamespace → CreateNetwork → CreateSecrets → CreateVMs → CollectIPs → MCSRelay → DeployHAProxy → DeployDNS → GenerateISO → MountISO → PowerOn → ConfigureNodes → WaitBootstrap → WaitInstall → PostInstall → PublishRoutes → ConfigureStorage → ConfigureVirtualization → Ready`

PublishRoutes and the last two run only when selected in the wizard. They are non-fatal: a failure is reported on the `HostRoutesReady` / `StorageReady` / `VirtualizationReady` condition and the cluster still reaches Ready.

Each phase is idempotent and the current phase is stored on the resource, so the orchestrator resumes after a restart.

## Requirements

- **OpenShift Virtualization** (on an OKD host: the community KubeVirt HyperConverged operator), with the `l2bridge` network binding plugin registered:
  `oc get kubevirt -A -o jsonpath='{.items[0].spec.configuration.network.binding}'`
- A **StorageClass that binds ReadWriteMany Block volumes** (nested root disks; needed for live migration).
- An **external network** (a NetworkAttachmentDefinition) plus two free static addresses on it, for the nested API and ingress VIPs.
- The `centos-stream9` DataSource in `openshift-virtualization-os-images`, or `kubevirt-os-images` on an OKD host (bastion base image; override with `BASTION_BASE_IMAGE` and `BASTION_BASE_IMAGE_NAMESPACE`).
- A Red Hat **pull secret** (OpenShift clusters only; OKD needs none) and an SSH public key. The orchestrator generates its own automation key pair; your key stays authorised on the nodes.
- Capacity for the masters you size in the wizard, plus the bastion (1 vCPU / 2 GiB, or 2 vCPU / 4 GiB with the desktop).

## Nested storage and virtualization (optional)

Two checkboxes on the wizard's Storage step:

- **Persistent storage for the nested cluster** — installs the KubeVirt CSI driver in split mode. The nested cluster gets a default `kubevirt-csi` StorageClass. Each nested PVC becomes a DataVolume on the host StorageClass you pick, hot-plugged into the node VM that needs it.
- **OpenShift Virtualization in the nested cluster** — also installs OpenShift Virtualization from `redhat-operators` and points CDI at `kubevirt-csi`. Implies storage. On **OKD** clusters it installs the community KubeVirt HyperConverged operator instead, from the cluster's own catalogs (`community-operators` on OKD 5.0 and 4.22). If no catalog offers it, Shift-on-Shift adds the public OperatorHub.io catalog (`operatorhubio-catalog`, `quay.io/operatorhubio/catalog:latest`), which stays in the nested cluster. Both subscriptions use Automatic approval, so the operator upgrades as its catalog publishes new versions; set the Subscription to Manual to hold upgrades (re-runs keep that).

Requirements on the host:

- KubeVirt **hot-plug volumes** (`HotplugVolumes`) enabled — the default with current OpenShift Virtualization.
- Any StorageClass works for nested RWO volumes (Block or Filesystem). Nested **RWX Block**, and so live migration of VMs inside the nested cluster, is offered only when the selected host class supports **RWX Block** (its CDI StorageProfile says so). A Filesystem-only class such as CephFS gives RWO only: sharing one file-backed disk between two nested nodes fails and pauses the VM that had it.
- Optional: a VolumeSnapshotClass for the same provisioner, which enables nested snapshots and smart clones.

What it does on the host, and nothing more:

- A controller Deployment in the cluster namespace, non-root, with a namespace-scoped Role. The one cluster-scoped grant is `get persistentvolumes`, used for volume expansion.
- The nested cluster can use **only** the selected host class.
- A ResourceQuota on the namespace caps its total storage: the VM disks plus the allowance from the wizard, plus 100 GiB for the image registry, plus 180 GiB for virtualization boot images.
- The nested **image registry** is enabled on a 100 GiB `kubevirt-csi` volume (one replica), so builds (e.g. catalog items with Source-to-Image) work. A registry you configured yourself is left alone. Express clones get their own registry volume the same way.

Results appear on the cluster page (`StorageReady`, `VirtualizationReady`). A failure there never fails the cluster install.

### Adding them to a deployed cluster

A Ready cluster's page (Manage) offers **Add nested storage** and **Add OpenShift Virtualization** for whatever it doesn't have working yet. The rules are the wizard's: storage can be added alone; virtualization needs storage, so it adds storage first when the cluster has none.

- The dialog pre-selects the host StorageClass (default virtualization class, else the default class) and shows what the request adds to the storage quota: the allowance (nested volumes, at least 1 GiB), 100 GiB for the image registry and 180 GiB for virtualization boot images. Existing storage settings are kept.
- **Virtualization restarts every node VM**: the host CPU's `svm`/`vmx` flag only reaches a VM when it starts. Choose **Rolling** (default: one node at a time, drained first, workers before masters, waiting for each node to be Ready and etcd/kube-apiserver to settle; the cluster stays available) or **All nodes at once** (no drain, faster on larger clusters; the cluster and its API are down until every node is back). A single-node cluster always restarts and is unavailable meanwhile. The dialog requires an acknowledgement.
- The cluster runs phase `EnableStorage` (storage only) or `EnableVirtualization`, keeps its URLs and credentials available, and returns to Ready with the result in `StorageReady` / `VirtualizationReady`. A failed attempt can be repeated.
- Measured on a 3-master compact cluster with ODF RBD: storage about 2–4 minutes; virtualization on top of it with a rolling restart about 20 minutes (about 5 minutes per node, then the install); virtualization directly on a fresh cluster with all nodes at once about 22 minutes, storage included.
- API: `POST /api/v1/clusters/{name}/enable-storage` with `{"virtualization": bool, "infraStorageClassName": "...", "allowanceGi": n, "restartMode": "rolling" | "simultaneous"}` (all optional; storage only by default). Needs `update` on the NestedCluster, like make-master.

## Shift-on-Shift Express (clone from a master)

Cloning skips the install: a clone's console is up in about 8 minutes and `oc login` is reliable after about 15, versus about 60 minutes for a normal install (measured on a 3-node compact cluster with ODF RBD storage).

- **Make a master** (Masters tab): pick a Ready cluster. It is shut down and its disks are snapshotted; it stays as a template and is no longer usable as a cluster. Prepare it first (operators, content): clones start from its current state. The master itself must not use nested storage or virtualization; clones get them instead (next point).
- **Clone** (quick cluster card on the Install tab, "How to create it"): the clone gets its own namespace, external addresses from the IP pool, host routes, admin certificate, kubeadmin password, cluster ID and service-account issuer. Clones always use host routes and keep the master's internal name, sizing and OpenShift release. Nested storage and OpenShift Virtualization (from the lab defaults) are added to the clone after it is ready, exactly as on a normal install.
- **Isolation**: a clone is usable at Ready. A background job then removes the last trust it shares with the master and its sibling clones (the old service-account issuer and the master's client-auth CAs); the `Isolated` condition turns True about 1.5 hours later. Serving and kubelet CAs stay shared with the master for now (copies of them allow posing as a server, not logging in).
- **Refresh a master** every few days (Masters tab, possible while it has no clones): it boots, renews its certificates and takes new snapshots (about 20 minutes). Clones of an old master spend about 15 extra minutes renewing certificates on first boot.
- A master cannot be deleted while it has clones. Deleting a clone never deletes the master's snapshots.
- Needs a StorageClass with a VolumeSnapshotClass (snapshots are shared into the clone's namespace through a `Retain` VolumeSnapshotContent, so cloning needs no cross-namespace permissions).

## Accessing a nested cluster

The cluster page shows the options that apply once the cluster is Ready.

1. **DNS** — create `api.<cluster>.<baseDomain>` and `*.apps.<cluster>.<baseDomain>` A records pointing at the external API and ingress IPs. Everything works natively: `oc`, console, OAuth, valid certificates.
2. **Host routes (API, console and login; recommended)** — tick *Publish the API and console through this cluster's routes* on the External Access step (or *Host routes on quick clusters* in Lab Defaults). The PublishRoutes phase creates passthrough Routes `<cluster>-api`, `<cluster>-console` and `<cluster>-oauth` in the plugin namespace, pointing at the bastion's external addresses, and configures the nested cluster to answer on those names (`componentRoutes` for console and OAuth, a named certificate on the API server). Certificates come from a per-cluster CA; download it from the cluster page and log in with `oc login <API URL> --certificate-authority=<cluster>-ca.crt`. Trust the CA in your browser to avoid the warning. Needs the external addresses to come from an IP pool (so a host Route can only point at addresses an admin set aside), the bastion load balancer (0.3.0+), and an external VLAN that the host nodes can reach. Other `*.apps` applications of the nested cluster still need DNS.
3. **Edge proxy (API only, legacy, optional)** — set `EDGE_PROXY_VLAN_IP` and `EDGE_PROXY_NAD` on the orchestrator. Each cluster then gets a passthrough Route to its API. Use `--insecure-skip-tls-verify`: the nested certificate does not carry the route hostname.
4. **Bastion desktop** — enable *Graphical bastion* in the wizard, then open **Virtualization → VirtualMachines → `<cluster>-bastion` → Console**. The bastion resolves the nested zone, so its browser reaches the nested console directly. The login is stored in the `<cluster>-bastion-password` Secret.

### Publishing applications (host routes)

With host routes on, any route of the nested cluster can be published under the host cluster's `*.apps` too, with the host router's own (already trusted) certificate and no DNS:

```
oc annotate route <name> -n <namespace> sos.octools.io/publish-host-route=true
```

Or tick **Also publish all application routes** when creating the cluster (wizard, quick cluster card, or the lab default): every route outside the `openshift-*` and `kube-*` namespaces is then published automatically, including routes created later; a single route opts out with `sos.octools.io/publish-host-route=false`.

Within about two minutes the orchestrator creates an edge route `<cluster>-<route>-<hash>` on the host, a sibling route with that name in the nested cluster, and a split-DNS record so the name also works inside. The URL is written to the route (`sos.octools.io/host-url`) and listed on the cluster page. Removing the annotation (or the route) removes them. Edge and reencrypt routes only (passthrough cannot be served); the hop from the host router to the nested cluster is plain HTTP on the external VLAN (console, OAuth and API stay end-to-end TLS). Wildcard routes are not possible: the host router refuses them by default.

## Configuration

Orchestrator environment variables (all optional unless noted):

| Variable | Purpose |
| --- | --- |
| `DNS_MODE` | `vm` runs nested DNS on the bastion. **Required** — other values select a legacy pod-based DNS. |
| `EDGE_PROXY_VLAN_IP`, `EDGE_PROXY_NAD` | Enable the API host route. Static address and `<namespace>/<name>` of the external NAD. Both empty = off. |
| `EDGE_PROXY_IMAGE` | Edge proxy image (default HAProxy). |
| `BASTION_BASE_IMAGE` | DataSource for the bastion (default `centos-stream9`). |
| `BASTION_BASE_IMAGE_NAMESPACE` | Namespace of that DataSource (default: `openshift-virtualization-os-images` if it exists, else `kubevirt-os-images`). |
| `SSH_HELPER_IMAGE` | Image for in-namespace SSH jobs. |

## Known limitations

- **Host routes cover the console, login and API only.** Other nested applications need DNS or the bastion desktop.
- **Host drains are blocked while a cluster installs.** The node VMs boot from the agent ISO, a ReadWriteOnce volume, so they cannot live-migrate while it is attached, and an eviction (a node drain, or a descheduler such as the KubeVirt *relieve and migrate* profile) would restart them and break the install. From CreateVMs on, each cluster therefore gets a PodDisruptionBudget `<cluster>-install-no-evict` (no eviction of any of the cluster's pods). At the end of PostInstall the ISO is removed from the VM templates and the node VMs are restarted (one at a time, drained first, like the rolling virtualization restart; all at once for a single node), so they drop the ISO and become live-migratable. The PDB is deleted only after every node VM is verified free of the ISO, just before the cluster turns Ready, and also when the install fails or the cluster is deleted. If a drain waits on this PDB, talk to whoever is deploying that cluster. Clusters installed before this release still hold the ISO until their VMs restart; re-running PostInstall restarts them the same way.
- A bastion with a second (external) NIC has not been tested for live migration.
- Route hostnames are generated by the router (`<cluster>-api-<namespace>.<appsDomain>`); long cluster names can exceed the 63-character DNS label limit, in which case HostRoutesReady reports it.

## Install

Use the storefront **Add** action, or apply manually (cluster-admin; do not apply unless asked):

```bash
oc apply -f deploy/crd.yaml
oc apply -f deploy/install.yaml
```

Then enable `oct-shift-on-shift-virt` in `consoles.operator.openshift.io/cluster` `spec.plugins`. **Add success is not Ready** — confirm both the plugin and `sos-orchestrator` Deployments are Running.

## Upgrade and downgrade

Update through the storefront: it brings the matching orchestrator, CRD and permissions.

**Downgrading to 0.7.0:** 0.8.0 and later give the ISO's (and an Express clone's) cluster-scoped VolumeSnapshotContents per-install names, `<snapshot>-<8 hex>-content`, while 0.7.0's teardown looks for fixed names. A cluster created after the upgrade and deleted after the downgrade leaves those contents behind. They are `Retain` copies, so deleting them deletes no backend snapshot. Once the cluster is gone, remove them by the namespace they point into. The command only deletes a content whose VolumeSnapshot is gone, or is another one with the same name (its UID is not the one the content is bound to; one not bound yet is kept), so a cluster created again in that namespace keeps its own:

```bash
NS=<namespace of the deleted cluster>
oc get volumesnapshotcontent --no-headers \
  -o custom-columns=NAME:.metadata.name,NS:.spec.volumeSnapshotRef.namespace,SNAP:.spec.volumeSnapshotRef.name,UID:.spec.volumeSnapshotRef.uid \
  | awk -v ns="$NS" '$2 == ns' | grep -E -- '^[^ ]+-[0-9a-f]{8}-content ' \
  | while read -r name ns snap uid; do
      live=$(oc get volumesnapshot -n "$ns" "$snap" --ignore-not-found -o jsonpath='{.metadata.uid}') || continue
      if [ -z "$live" ] || { [ "$uid" != "<none>" ] && [ "$uid" != "$live" ]; }; then
        oc delete volumesnapshotcontent "$name"
      fi
    done
```

## Uninstall

The storefront's **Remove** only disables the console plugin. To remove everything (the nested clusters, the orchestrator, the CRDs and the cluster-wide permissions), follow [docs/uninstall.md](docs/uninstall.md): `hack/uninstall.sh` lists what it would delete, and `hack/uninstall.sh --yes` deletes it. Do not just delete the `oct-shift-on-shift-virt` project. That leaves the nested clusters and a cluster-wide binding behind.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md): setup, `yarn verify`, testing on your own cluster, the project rules and what maintainers do at release.

Do **not** hardcode environment-specific values: StorageClass names, VLANs, CIDRs, NAD names, lab domains, node names or cluster URLs. The wizard collects them, or the orchestrator reads them from the cluster; optional overrides default to empty. See the guide's rule ([8.6](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#86-no-environment-hardcoding)). Do not commit pull secrets, kubeconfigs or tokens.

## Build

```bash
yarn install
yarn build

cd orchestrator
go vet ./... && go test ./...
CGO_ENABLED=0 go build -o sos-orchestrator ./cmd
```

`orchestrator/build-push-rollout.sh` builds, pushes and rolls out the orchestrator in one step — it pushes images and restarts a deployment, so only run it against your own registry and cluster.
