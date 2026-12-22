package orchestrator

import (
	"context"
	"testing"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// runCreateSecrets runs CreateSecrets for c1 without a pull secret in the spec
// and returns the stored pull secret (nil when none was created) and the error.
func runCreateSecrets(t *testing.T, distribution string, objs ...runtime.Object) ([]byte, error) {
	t.Helper()
	return runCreateSecretsWith(t, distribution, nil, objs...)
}

// runCreateSecretsWith is runCreateSecrets with the spec changed by mutate
// first (an explicit pull secret, for instance).
func runCreateSecretsWith(t *testing.T, distribution string, mutate func(*crd.NestedClusterSpec), objs ...runtime.Object) ([]byte, error) {
	t.Helper()
	const crNs = "oct-shift-on-shift-virt"
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": crd.Group + "/" + crd.Version, "kind": crd.Kind,
		"metadata": map[string]interface{}{"name": "c1", "namespace": crNs},
		"spec":     map[string]interface{}{"clusterName": "c1", "namespace": "c1-ns", "sshKey": "ssh-ed25519 AAAA test"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nestedClusterGVR: "NestedClusterList"}, obj)
	cs := fake.NewSimpleClientset(objs...)
	s := NewStepExecutor(&k8s.Client{Clientset: cs, DynamicClient: dyn}, logging.New())
	nc := &crd.NestedCluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: crNs},
		Spec: crd.NestedClusterSpec{ClusterName: "c1", Namespace: "c1-ns", SSHKey: "ssh-ed25519 AAAA test", Distribution: distribution}}
	if mutate != nil {
		mutate(&nc.Spec)
	}
	err := s.createSecrets(context.Background(), nc)
	sec, gerr := cs.CoreV1().Secrets("c1-ns").Get(context.Background(), "c1-pull-secret", metav1.GetOptions{})
	if gerr != nil {
		return nil, err
	}
	return sec.Data[".dockerconfigjson"], err
}

func TestCreateSecretsOKDPlaceholder(t *testing.T) {
	got, err := runCreateSecrets(t, "OKD")
	if err != nil {
		t.Fatalf("OKD without any pull secret must not fail: %v", err)
	}
	if string(got) != crd.OKDPlaceholderPullSecret {
		t.Fatalf("pull secret = %q, want OKD's placeholder", got)
	}
}

const testRedHatPull = `{"auths":{"quay.io":{"auth":"eDp5"}}}`

func labDefaultsWithPullSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: crd.LabDefaultsSecret, Namespace: "oct-shift-on-shift-virt"},
		Data: map[string][]byte{crd.LabDefaultsPullSecret: []byte(testRedHatPull)}}
}

// The lab default is the Red Hat pull secret kept for OpenShift clusters: an
// OKD cluster gets the placeholder even when the lab has one.
func TestCreateSecretsOKDIgnoresLabPullSecret(t *testing.T) {
	got, err := runCreateSecrets(t, "OKD", labDefaultsWithPullSecret())
	if err != nil || string(got) != crd.OKDPlaceholderPullSecret {
		t.Fatalf("OKD with a lab pull secret: got %q, %v; want OKD's placeholder", got, err)
	}
}

func TestCreateSecretsOpenShiftUsesLabPullSecret(t *testing.T) {
	got, err := runCreateSecrets(t, "", labDefaultsWithPullSecret())
	if err != nil || string(got) != testRedHatPull {
		t.Fatalf("OpenShift with a lab pull secret: got %q, %v", got, err)
	}
}

// A pull secret given for the cluster itself still wins for OKD.
func TestCreateSecretsOKDExplicitPullSecret(t *testing.T) {
	const own = `{"auths":{"registry.example.com":{"auth":"b3du"}}}`
	got, err := runCreateSecretsWith(t, "OKD", func(s *crd.NestedClusterSpec) { s.PullSecret = own }, labDefaultsWithPullSecret())
	if err != nil || string(got) != own {
		t.Fatalf("OKD with spec.pullSecret: got %q, %v", got, err)
	}
	ref := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "my-pull", Namespace: "oct-shift-on-shift-virt"},
		Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{".dockerconfigjson": []byte(own)}}
	got, err = runCreateSecretsWith(t, "OKD", func(s *crd.NestedClusterSpec) { s.PullSecretRef.Name = "my-pull" }, labDefaultsWithPullSecret(), ref)
	if err != nil || string(got) != own {
		t.Fatalf("OKD with pullSecretRef: got %q, %v", got, err)
	}
}

func TestCreateSecretsOpenShiftStillNeedsPullSecret(t *testing.T) {
	if _, err := runCreateSecrets(t, ""); err == nil {
		t.Fatal("OpenShift without any pull secret must still fail (no placeholder)")
	}
}
