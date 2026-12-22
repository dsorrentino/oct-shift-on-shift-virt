package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

// The bastion clones its base image from whichever golden-image namespace the
// host's virtualization operator created: OpenShift Virtualization's first,
// then community KubeVirt's (OKD hosts); the env var overrides both.
func TestBastionImageNamespace(t *testing.T) {
	ns := func(name string) runtime.Object { return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}} }
	cases := []struct {
		name, env, want, wantErr string
		objs                     []runtime.Object
	}{
		{name: "OpenShift Virtualization", want: "openshift-virtualization-os-images",
			objs: []runtime.Object{ns("openshift-virtualization-os-images")}},
		{name: "community KubeVirt (OKD)", want: "kubevirt-os-images",
			objs: []runtime.Object{ns("kubevirt-os-images")}},
		{name: "both prefer OpenShift", want: "openshift-virtualization-os-images",
			objs: []runtime.Object{ns("kubevirt-os-images"), ns("openshift-virtualization-os-images")}},
		{name: "override", env: "my-images", want: "my-images",
			objs: []runtime.Object{ns("openshift-virtualization-os-images")}},
		{name: "none", wantErr: "BASTION_BASE_IMAGE_NAMESPACE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("BASTION_BASE_IMAGE_NAMESPACE", c.env)
			s := NewStepExecutor(&k8s.Client{Clientset: fake.NewSimpleClientset(c.objs...)}, logging.New())
			got, err := s.bastionImageNamespace(context.Background())
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want error mentioning %q, got %q, %v", c.wantErr, got, err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}
