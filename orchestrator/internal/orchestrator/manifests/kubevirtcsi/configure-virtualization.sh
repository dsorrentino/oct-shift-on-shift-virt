#!/bin/bash
# Installs OpenShift Virtualization (OKD: the community KubeVirt HyperConverged
# operator) inside the nested cluster and makes the kubevirt-csi class usable by
# CDI (findings F21/F23 in the storage plan).
# Env: VIP DOMAIN INFRA_VSC(optional) NESTED_CPS(JSON claimPropertySets)
#      VIRT_DIST(OpenShift|OKD, default OpenShift). Mounts: /nested/kubeconfig, /m.
. /m/lib.sh

if [ "${VIRT_DIST:-OpenShift}" = OKD ]; then
  NS=kubevirt-hyperconverged; SUB=community-kubevirt-hyperconverged; PRODUCT="KubeVirt (community HyperConverged)"
else
  NS=openshift-cnv; SUB=kubevirt-hyperconverged; PRODUCT="OpenShift Virtualization"
fi

# OKD has no Red Hat catalog: subscribe to the community package from whichever
# catalog in the cluster offers it. OKD's default catalogs can need a Red Hat
# pull secret; without one, add the public OperatorHub.io catalog and use that.
okd_subscription() {
  local pm src srcns ch
  pkg() { $N get packagemanifest community-kubevirt-hyperconverged -n openshift-marketplace --ignore-not-found \
    -o jsonpath='{.status.catalogSource} {.status.catalogSourceNamespace} {.status.defaultChannel}'; }
  pkg_ok() { [ -n "$(pkg)" ]; }
  # OKD_CATALOG_WAIT: how long the default catalogs get to offer the package (tests shorten it).
  if ! poll "${OKD_CATALOG_WAIT:-300}" pkg_ok; then
    # It stays in the nested cluster and follows :latest (with the Automatic
    # approval below, the operator upgrades as OperatorHub.io publishes).
    echo "OK no catalog offers community-kubevirt-hyperconverged; adding the OperatorHub.io catalog (quay.io/operatorhubio/catalog:latest)"
    cat <<YAML | $N apply -f - >/dev/null
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata: {name: operatorhubio-catalog, namespace: openshift-marketplace, labels: {app.kubernetes.io/created-by: oct-shift-on-shift-virt}}
spec: {sourceType: grpc, image: quay.io/operatorhubio/catalog:latest, displayName: Community Operators (OperatorHub.io), publisher: OperatorHub.io}
YAML
    poll 900 pkg_ok || fatal "the community KubeVirt package did not appear in any catalog within 15 minutes (check CatalogSource operatorhubio-catalog in openshift-marketplace)"
  fi
  pm=$(pkg) && [ -n "$pm" ] || fatal "cannot read the community-kubevirt-hyperconverged package manifest"
  read -r src srcns ch <<<"$pm"
  [ -n "$src" ] && [ -n "$srcns" ] && [ -n "$ch" ] || fatal "the community-kubevirt-hyperconverged package manifest is incomplete: '$pm'"
  echo "OK community-kubevirt-hyperconverged from catalog $src ($srcns), channel $ch"
  # The community operator supports only the AllNamespaces install mode (an
  # OperatorGroup with no targetNamespaces); Red Hat's cnv.yaml uses
  # OwnNamespace, which the community CSV refuses (UnsupportedOperatorGroup).
  cat <<YAML | $N apply -f - >/dev/null
apiVersion: v1
kind: Namespace
metadata: {name: $NS}
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata: {name: kubevirt-hyperconverged-group, namespace: $NS}
spec: {}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata: {name: $SUB, namespace: $NS}
spec: {channel: "$ch", name: community-kubevirt-hyperconverged, source: $src, sourceNamespace: $srcns, installPlanApproval: Automatic}
YAML
}

# Created once, with the defaults (channel stable or the community package's
# default, Automatic approval). A re-run keeps an existing Subscription as it
# is: `oc apply` reset its channel and installPlanApproval, so an admin's Manual
# approval was undone and a held-back upgrade installed.
sub=$($N get subscription $SUB -n $NS --ignore-not-found -o name) ||
  fatal "cannot read the $PRODUCT subscription"
if [ -n "$sub" ]; then
  echo "OK $PRODUCT subscription exists (channel and approval kept)"
elif [ "${VIRT_DIST:-OpenShift}" = OKD ]; then
  okd_subscription
  echo "OK $PRODUCT subscription created"
else
  $N apply -f /m/cnv.yaml >/dev/null
  echo "OK $PRODUCT subscription created"
fi

csv_ok() {
  local csv
  csv=$($N get subscription $SUB -n $NS -o jsonpath='{.status.installedCSV}')
  [ -n "$csv" ] && [ "$($N get csv "$csv" -n $NS -o jsonpath='{.status.phase}')" = Succeeded ]
}
poll 1800 csv_ok || fatal "the $PRODUCT operator did not install within 30 minutes (check Subscription $SUB in $NS)"
echo "OK operator installed"

poll 300 $N get crd hyperconvergeds.hco.kubevirt.io || fatal "HyperConverged CRD missing"
cat <<YAML | $N apply -f - >/dev/null
apiVersion: hco.kubevirt.io/v1beta1
kind: HyperConverged
metadata: {name: kubevirt-hyperconverged, namespace: $NS}
spec: {}
YAML
hco_ok() { [ "$($N get hyperconverged kubevirt-hyperconverged -n $NS -o jsonpath='{.status.conditions[?(@.type=="Available")].status}')" = True ]; }
poll 1800 hco_ok || fatal "HyperConverged did not become Available within 30 minutes"
echo "OK HyperConverged available"

# CDI ships no profile defaults for csi.kubevirt.io (upstream CDI#4323).
poll 300 $N get storageprofile kubevirt-csi || fatal "StorageProfile kubevirt-csi never appeared"
# NESTED_CPS comes from the host profile of the infra class (finding F25):
# RWX Block only when the host class supports it, RWO always. Set once: a
# re-run keeps claimPropertySets that are there (an admin may have changed
# them), and likewise the default virtualization class annotation (an admin
# may have set it to false to make another class the default).
cps=$($N get storageprofile kubevirt-csi -o jsonpath='{.spec.claimPropertySets}') || fatal "cannot read StorageProfile kubevirt-csi"
if [ -z "$cps" ]; then
  patch=$(python3 -c 'import json,os
spec={"claimPropertySets": json.loads(os.environ["NESTED_CPS"])}
if not os.environ.get("INFRA_VSC"): spec["cloneStrategy"]="copy"
print(json.dumps({"spec": spec}))')
  $N patch storageprofile kubevirt-csi --type=merge -p "$patch" >/dev/null
  echo "OK StorageProfile kubevirt-csi set to $NESTED_CPS"
else
  echo "OK StorageProfile kubevirt-csi keeps its claimPropertySets"
fi
virt=$($N get storageclass kubevirt-csi -o jsonpath='{.metadata.annotations.storageclass\.kubevirt\.io/is-default-virt-class}') ||
  fatal "cannot read StorageClass kubevirt-csi"
if [ -z "$virt" ]; then
  $N annotate storageclass kubevirt-csi storageclass.kubevirt.io/is-default-virt-class=true >/dev/null
  echo "OK kubevirt-csi is the default virtualization class"
fi
# OpenShift Virtualization installs without hardware virtualization but its VMs
# cannot start, so VirtualizationReady waits for /dev/kvm on a nested node
# (virt-handler advertises devices.kubevirt.io/kvm once it runs). Without it
# the host did not pass svm/vmx through: clusters created before the VM spec
# asked for them, or a host with nested virtualization off in kvm_amd/kvm_intel.
kvm_nodes() { $N get nodes -o jsonpath='{range .items[*]}{.status.allocatable.devices\.kubevirt\.io/kvm}{"\n"}{end}' | grep -c -v -E '^0?$'; }
kvm_ok() { [ "$(kvm_nodes)" -gt 0 ]; }
poll 600 kvm_ok || fatal "$PRODUCT is installed but no nested node offers /dev/kvm, so VMs cannot start. The nested VMs need the host CPU's svm/vmx flag (spec.domain.cpu.features) and nested virtualization enabled on the host's KVM module"
echo "OK /dev/kvm on $(kvm_nodes) nested node(s)"
echo "VIRT_OK"
