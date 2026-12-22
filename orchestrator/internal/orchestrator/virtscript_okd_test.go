package orchestrator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeOKDOC answers configure-virtualization.sh as a nested OKD cluster. With
// FAKE_CATALOG=true a catalog already offers community-kubevirt-hyperconverged;
// otherwise the package appears only after the OperatorHub.io CatalogSource is
// applied (FAKE_STATE marks that).
const fakeOKDOC = `#!/bin/bash
[ "$1" = --kubeconfig ] && shift 2
args="$*"
case "$args" in
  "config view"*) echo nested ;;
  "config set"*) ;;
  "get --raw /readyz") echo ok ;;
  "get subscription community-kubevirt-hyperconverged -n kubevirt-hyperconverged --ignore-not-found -o name") ;;
  "get packagemanifest community-kubevirt-hyperconverged -n openshift-marketplace"*)
    if [ "$FAKE_CATALOG" = true ]; then printf 'community-operators openshift-marketplace stable'
    elif [ -f "$FAKE_STATE" ]; then printf 'operatorhubio-catalog openshift-marketplace stable'; fi ;;
  "get subscription community-kubevirt-hyperconverged -n kubevirt-hyperconverged -o jsonpath="*) printf kubevirt-hyperconverged-v1 ;;
  "get csv kubevirt-hyperconverged-v1 -n kubevirt-hyperconverged "*) printf Succeeded ;;
  "get crd "*|"get storageprofile kubevirt-csi") ;;
  "get hyperconverged kubevirt-hyperconverged -n kubevirt-hyperconverged "*) printf True ;;
  "get storageprofile kubevirt-csi -o jsonpath="*) ;;
  "get storageclass kubevirt-csi -o jsonpath="*) ;;
  "get nodes "*) echo 1 ;;
  "apply -f -") body=$(cat); echo "APPLY $body" >>"$FAKE_LOG"
    case "$body" in *operatorhubio-catalog*) touch "$FAKE_STATE" ;; esac ;;
  apply*|patch*|annotate*|create*|delete*) echo "$args" >>"$FAKE_LOG" ;;
  *) echo "fake oc: unexpected: $args" >&2; exit 1 ;;
esac
exit 0
`

func runOKDVirtScript(t *testing.T, catalog bool) string {
	t.Helper()
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	paths := strings.NewReplacer("/m/", dir+"/m/", "/nested/", dir+"/nested/", "/tmp", dir+"/tmp")
	files := map[string]string{"nested/kubeconfig": "fake", "bin/oc": fakeOKDOC}
	for _, f := range []string{"lib.sh", "configure-virtualization.sh", "cnv.yaml"} {
		files["m/"+f] = paths.Replace(mustReadCSI(f))
	}
	// lib.sh's poll sleeps between tries; make it fast for the test.
	files["m/lib.sh"] = strings.ReplaceAll(files["m/lib.sh"], "sleep ", "sleep 0 || sleep ")
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(filepath.Join(dir, "tmp"), 0o755)
	cmd := exec.Command("bash", filepath.Join(dir, "m", "configure-virtualization.sh"))
	cat := "false"
	if catalog {
		cat = "true"
	}
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
		"VIP=192.0.2.10", "DOMAIN=lab.example.com", "INFRA_VSC=snap", "VIRT_DIST=OKD", "OKD_CATALOG_WAIT=1",
		`NESTED_CPS=[{"accessModes":["ReadWriteOnce"],"volumeMode":"Block"}]`,
		"FAKE_LOG="+filepath.Join(dir, "oc.log"), "FAKE_STATE="+filepath.Join(dir, "catalog-added"), "FAKE_CATALOG="+cat)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "VIRT_OK") {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "oc.log"))
	return string(log)
}

// OKD: subscribe to the community package from the catalog that offers it,
// never Red Hat's cnv.yaml; add OperatorHub.io only when no catalog has it.
func TestConfigureVirtualizationOKD(t *testing.T) {
	withCatalog := runOKDVirtScript(t, true)
	for _, want := range []string{"name: community-kubevirt-hyperconverged", "source: community-operators", `channel: "stable"`, "namespace: kubevirt-hyperconverged"} {
		if !strings.Contains(withCatalog, want) {
			t.Errorf("with a catalog: no %q in\n%s", want, withCatalog)
		}
	}
	// The community CSV supports only AllNamespaces: no targetNamespaces.
	if strings.Contains(withCatalog, "targetNamespaces") {
		t.Errorf("the community operator refuses an OwnNamespace OperatorGroup:\n%s", withCatalog)
	}
	if strings.Contains(withCatalog, "operatorhubio-catalog") || strings.Contains(withCatalog, "redhat-operators") || strings.Contains(withCatalog, "cnv.yaml") {
		t.Errorf("with a catalog: must not add OperatorHub.io or use Red Hat's catalog:\n%s", withCatalog)
	}
	without := runOKDVirtScript(t, false)
	if !strings.Contains(without, "kind: CatalogSource") || !strings.Contains(without, "source: operatorhubio-catalog") {
		t.Errorf("without a catalog: must add OperatorHub.io and subscribe from it:\n%s", without)
	}
}
