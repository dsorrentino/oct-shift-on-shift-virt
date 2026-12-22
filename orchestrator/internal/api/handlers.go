package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/cni"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/crd"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/installer"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/k8s"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/logging"
	"github.com/OOsemka/oct-shift-on-shift-virt/orchestrator/internal/release"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
)

var nestedClusterGVR = schema.GroupVersionResource{
	Group:    crd.Group,
	Version:  crd.Version,
	Resource: crd.Resource,
}

var storageClassGVR = schema.GroupVersionResource{
	Group:    "storage.k8s.io",
	Version:  "v1",
	Resource: "storageclasses",
}

var nadGVR = schema.GroupVersionResource{
	Group:    "k8s.cni.cncf.io",
	Version:  "v1",
	Resource: "network-attachment-definitions",
}

type Server struct {
	client *k8s.Client
	logger *logging.Logger
	mux    *http.ServeMux
	// vmWarn throttles the warning for a failing VM power read.
	vmWarn warnThrottle
}

func NewServer(client *k8s.Client, logger *logging.Logger) *Server {
	s := &Server{
		client: client,
		logger: logger.WithComponent("api"),
		mux:    http.NewServeMux(),
		vmWarn: warnThrottle{interval: time.Minute},
	}
	s.registerRoutes()
	return s
}

func (s *Server) registerRoutes() {
	for _, rt := range s.Routes() {
		s.mux.HandleFunc(rt.Pattern, rt.Handler)
	}
}

// Route is one API route. Routes is the single list the mux and the permission
// table (permissions.go) are built from, so they can't drift apart.
type Route struct {
	Pattern string
	Handler http.HandlerFunc
}

func (s *Server) Routes() []Route {
	return []Route{
		{"GET /api/v1/clusters", s.listClusters},
		{"GET /api/v1/clusters/{name}", s.getCluster},
		{"POST /api/v1/clusters", s.createCluster},
		{"DELETE /api/v1/clusters/{name}", s.deleteCluster},
		{"GET /api/v1/clusters/{name}/status", s.getClusterStatus},
		{"GET /api/v1/clusters/{name}/nodes", s.getClusterNodes},
		{"GET /api/v1/clusters/{name}/kubeconfig", s.getKubeconfig},
		{"GET /api/v1/clusters/{name}/kubeadmin", s.getKubeadmin},
		{"GET /api/v1/clusters/{name}/external-ca", s.getExternalCA},
		{"POST /api/v1/clusters/{name}/make-master", s.makeMaster},
		{"GET /api/v1/masters", s.listMasters},
		{"POST /api/v1/clusters/{name}/refresh-master", s.refreshMaster},
		{"POST /api/v1/clusters/{name}/enable-storage", s.enableStorage},
		{"GET /api/v1/clusters/{name}/logs", s.getClusterLogs},
		{"POST /api/v1/clusters/preview-config", s.previewConfig},
		{"GET /api/v1/storageclasses", s.listStorageClasses},
		{"GET /api/v1/nads", s.listNADs},
		{"GET /api/v1/ippools", s.listIPPools},
		{"GET /api/v1/defaults", s.getLabDefaults},
		{"GET /api/v1/quick-clusters/preview", s.previewQuickCluster},
		{"POST /api/v1/quick-clusters", s.createQuickCluster},
		{"GET /api/v1/ocp-versions", s.listOCPVersions},
		{"GET /api/v1/network-plugins", s.listNetworkPlugins},
		{"GET /api/v1/host-network", s.getHostNetwork},
		{"GET /healthz", s.healthz},
	}
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func (s *Server) writeError(w http.ResponseWriter, status int, msg string) {
	s.writeJSON(w, status, map[string]string{"error": msg})
}

// maxRequestBody bounds every request body. The largest real one, a wizard
// spec with install-config overrides, pull secret and SSH keys, is tens of KB;
// a NestedCluster object can't exceed about 1.5 MB in etcd anyway.
const maxRequestBody = 1 << 20

// readBody reads the request body up to maxRequestBody. On failure it writes
// 413 (too large) or 400 and returns false.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body larger than %d bytes", maxRequestBody))
		} else {
			s.writeError(w, http.StatusBadRequest, "failed to read request body")
		}
		return nil, false
	}
	return body, true
}

// redactSpec drops the write-only secrets from a NestedCluster before it is
// returned. The orchestrator moves them into Secrets and clears them from the
// object, but they are present until it has done so. A cluster created with
// `oc apply` also holds them in the last-applied annotation, so that goes too,
// with managedFields (bookkeeping no client of this API needs).
func redactSpec(obj *unstructured.Unstructured) map[string]interface{} {
	out := obj.DeepCopy().Object
	unstructured.RemoveNestedField(out, "spec", "pullSecret")
	unstructured.RemoveNestedField(out, "spec", "sshPrivateKey")
	unstructured.RemoveNestedField(out, "spec", "bastion", "password")
	unstructured.RemoveNestedField(out, "metadata", "annotations", crd.LastAppliedAnnotation)
	unstructured.RemoveNestedField(out, "metadata", "managedFields")
	return out
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) listClusters(w http.ResponseWriter, r *http.Request) {
	list, err := s.client.DynamicClient.Resource(nestedClusterGVR).
		Namespace("").List(r.Context(), metav1.ListOptions{})
	if err != nil {
		s.logger.Error("failed to list clusters", "error", err.Error())
		s.writeError(w, http.StatusInternalServerError, "failed to list clusters")
		return
	}

	type clusterItem struct {
		Name        string `json:"name"`
		Namespace   string `json:"namespace"`
		Phase       string `json:"phase"`
		ConsoleURL  string `json:"consoleURL"`
		APIEndpoint string `json:"apiEndpoint"`
		OCPVersion  string `json:"ocpVersion"`
		// Distribution is "OKD" for OKD clusters (empty = OpenShift).
		Distribution string `json:"distribution,omitempty"`
		Topology     string `json:"topology"`
		CreatedAt    string `json:"createdAt"`
		// Express: the master a clone came from, and why a cluster cannot
		// become a master ("" if it can).
		CloneOf       string `json:"cloneOf,omitempty"`
		MasterRefusal string `json:"masterRefusal,omitempty"`
		// ClusterNamespace is spec.namespace, where the cluster's VMs live
		// (Namespace is the NestedCluster's own).
		ClusterNamespace string `json:"clusterNamespace,omitempty"`
		// VMs: live power state of the cluster's VMs; absent when unknown,
		// and when no listed cluster is Ready (nothing shows it then).
		VMs *VMPower `json:"vms,omitempty"`
	}

	// One VM list for all clusters, grouped by owner (not one per cluster).
	var power map[vmOwner]*VMPower
	if anyReady(list.Items) {
		power = s.allVMPower(r.Context())
	}
	var items []clusterItem
	for _, item := range list.Items {
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		consoleURL, _, _ := unstructured.NestedString(item.Object, "status", "consoleURL")
		apiEndpoint, _, _ := unstructured.NestedString(item.Object, "status", "apiEndpoint")
		ocpVersion, _, _ := unstructured.NestedString(item.Object, "spec", "ocpVersion")
		distribution, _, _ := unstructured.NestedString(item.Object, "spec", "distribution")
		topology, _, _ := unstructured.NestedString(item.Object, "spec", "topology")

		items = append(items, clusterItem{
			Name:             item.GetName(),
			Namespace:        item.GetNamespace(),
			Phase:            phase,
			ConsoleURL:       consoleURL,
			APIEndpoint:      apiEndpoint,
			OCPVersion:       ocpVersion,
			Distribution:     distribution,
			Topology:         topology,
			CreatedAt:        item.GetCreationTimestamp().Format("2006-01-02T15:04:05Z"),
			ClusterNamespace: clusterSecretNamespace(&item),
			VMs:              vmPowerFor(power, clusterVMOwner(&item)),
		})
		if nc, err := toNestedCluster(&item); err == nil {
			last := &items[len(items)-1]
			if nc.IsClone() {
				last.CloneOf = nc.Spec.Source.Master
			}
			last.MasterRefusal = nc.MasterRefusal()
		}
	}

	s.writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

func (s *Server) getCluster(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}
	out := redactSpec(obj)
	// Top level, next to the object's own fields: it is read live from the
	// VMs, not stored in the NestedCluster. Absent when unknown.
	if p := s.clusterVMPower(r.Context(), obj); p != nil {
		out["vms"] = p
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) createCluster(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}

	var spec crd.NestedClusterSpec
	if err := json.Unmarshal(body, &spec); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// Refuse settings that can only produce a broken cluster, before anything
	// is created (the wizard checks the same things; this covers every client).
	if err := spec.ValidateNetwork(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, code, err := s.createNestedCluster(r.Context(), spec)
	if err != nil {
		s.writeError(w, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, redactSpec(created))
}

// createNestedCluster is the single create path (wizard and quick cluster):
// network checks, address availability and pool membership, then the CR.
func (s *Server) createNestedCluster(ctx context.Context, spec crd.NestedClusterSpec) (*unstructured.Unstructured, int, error) {
	if err := crd.ValidateClusterNamespace(spec.Namespace); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if err := spec.CheckSSHKeyRef(); err != nil {
		return nil, http.StatusBadRequest, err
	}
	// A clone must name a real master and keep its internal layout; the
	// orchestrator would otherwise clone disks that do not fit the spec.
	if spec.Source != nil {
		m, err := s.getMaster(ctx, spec.Source.Master)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		want := spec
		if err := crd.ApplyMaster(&want, m); err != nil {
			return nil, http.StatusBadRequest, err
		}
		if want.Network != spec.Network || want.Masters != spec.Masters || want.StorageClassName != spec.StorageClassName ||
			*want.Source != *spec.Source || !spec.ExternalAccess.HostRoutes ||
			want.Dist() != spec.Dist() || want.OCPVersion != spec.OCPVersion {
			return nil, http.StatusBadRequest, fmt.Errorf("a clone must keep the master's distribution, version, network, sizing and storage class, and use host routes")
		}
	}
	// A second create of the same cluster: say so, before the namespace and
	// network checks (they would blame that cluster's own objects).
	if existing, err := s.existingCluster(ctx, spec.ClusterName); err != nil {
		return nil, http.StatusInternalServerError, err
	} else if existing != nil {
		phase, _, _ := unstructured.NestedString(existing.Object, "status", "phase")
		if existing.GetDeletionTimestamp() != nil || phase == string(crd.PhaseDeleting) {
			return nil, http.StatusConflict, fmt.Errorf("a cluster named %q is still being deleted; wait until it is gone", spec.ClusterName)
		}
		return nil, http.StatusConflict, fmt.Errorf("a cluster named %q already exists", spec.ClusterName)
	}
	// The cluster gets its own namespace: refuse one that already exists
	// unless this cluster created it, so a later delete cannot wipe it.
	if ns, err := s.client.Clientset.CoreV1().Namespaces().Get(ctx, spec.Namespace, metav1.GetOptions{}); err == nil {
		if !k8s.NamespaceOwnedBy(ns.Labels, spec.ClusterName) {
			return nil, http.StatusConflict, fmt.Errorf("namespace %q already exists; nested clusters need a new namespace of their own", spec.Namespace)
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, http.StatusInternalServerError, fmt.Errorf("checking namespace %q: %w", spec.Namespace, err)
	}
	if code, err := s.cudnConflict(ctx, spec.ClusterName, spec.Namespace); err != nil {
		return nil, code, err
	}
	if err := spec.ValidateNetwork(); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if code, err := s.checkHostNetwork(ctx, &spec); err != nil {
		return nil, code, err
	}
	// The version must be one the tool supports and must exist now
	// (GenerateISO resolves it again and pins the result); otherwise it
	// would only fail an hour into the install.
	dist, err := release.ParseDistribution(spec.Distribution)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if err := release.SupportedFor(dist, spec.OCPVersion); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if _, err := release.Default.ResolveFor(ctx, dist, spec.OCPVersion); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if code, err := s.checkAddressAvailability(ctx, &spec); err != nil {
		return nil, code, err
	}

	ncNamespace := clusterNamespace

	nc := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": crd.Group + "/" + crd.Version,
			"kind":       crd.Kind,
			"metadata": map[string]interface{}{
				"name":      spec.ClusterName,
				"namespace": ncNamespace,
			},
		},
	}

	var specMap map[string]interface{}
	specBytes, _ := json.Marshal(spec)
	json.Unmarshal(specBytes, &specMap)
	nc.Object["spec"] = specMap

	created, err := s.client.DynamicClient.Resource(nestedClusterGVR).
		Namespace(ncNamespace).Create(ctx, nc, metav1.CreateOptions{})
	if err != nil {
		s.logger.Error("failed to create cluster", "error", err.Error(), "cluster", spec.ClusterName)
		if strings.Contains(err.Error(), "already exists") {
			return nil, http.StatusConflict, fmt.Errorf("a cluster named %q already exists", spec.ClusterName)
		}
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to create cluster: %w", err)
	}

	s.logger.Info("cluster created", "cluster", spec.ClusterName, "namespace", ncNamespace)
	return created, 0, nil
}

// existingCluster returns the NestedCluster with that name, or nil.
func (s *Server) existingCluster(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	if name == "" {
		return nil, nil
	}
	obj, err := s.client.DynamicClient.Resource(nestedClusterGVR).Namespace(clusterNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checking cluster %q: %w", name, err)
	}
	return obj, nil
}

// cudnConflict refuses a cluster name whose network can't be the cluster's:
// the ClusterUserDefinedNetwork is cluster-wide and named after the cluster,
// so a same-named one that isn't this cluster's would only stop the install
// at CreateNetwork, with the same message (k8s.CUDNProblem).
func (s *Server) cudnConflict(ctx context.Context, name, namespace string) (int, error) {
	if name == "" {
		return 0, nil // no name yet: refused for that elsewhere
	}
	existing, err := s.client.GetCUDN(ctx, name)
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("checking network %q: %w", name, err)
	}
	if err := k8s.CUDNProblem(existing, name, namespace); err != nil {
		return http.StatusConflict, err
	}
	return 0, nil
}

// markDeleting sets the Deleting phase in an object's status (in memory).
func markDeleting(obj *unstructured.Unstructured) {
	statusMap, _, _ := unstructured.NestedMap(obj.Object, "status")
	if statusMap == nil {
		statusMap = map[string]interface{}{}
	}
	statusMap["phase"] = string(crd.PhaseDeleting)
	statusMap["message"] = "Deletion requested"
	obj.Object["status"] = statusMap
}

func (s *Server) deleteCluster(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}
	// A master's snapshots back its clones: delete the clones first.
	if items, merr := s.masters(r.Context()); merr == nil {
		for _, m := range items {
			if m.Name == name && m.Clones > 0 {
				s.writeError(w, http.StatusConflict, fmt.Sprintf("%s is a master with %d clone(s); delete them first", name, m.Clones))
				return
			}
		}
	}

	// Status first, so the UI reflects the request immediately. This is
	// cosmetic and must never stop the deletion: during an install the
	// orchestrator updates the status constantly, so the write can conflict.
	// Retry against the latest version, and delete regardless. (A conflict
	// here used to return "failed to initiate deletion" and delete nothing.)
	ns := obj.GetNamespace()
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur, gerr := s.client.DynamicClient.Resource(nestedClusterGVR).Namespace(ns).Get(r.Context(), name, metav1.GetOptions{})
		if gerr != nil {
			return gerr
		}
		markDeleting(cur)
		_, uerr := s.client.DynamicClient.Resource(nestedClusterGVR).Namespace(ns).UpdateStatus(r.Context(), cur, metav1.UpdateOptions{})
		return uerr
	}); err != nil {
		s.logger.Info("could not mark cluster as Deleting; deleting anyway", "cluster", name, "error", err.Error())
	}

	// Then actually delete the object. Marking the phase alone tore down the
	// cluster's resources but left the CR behind forever, showing "Deleting"
	// with no deletionTimestamp (chris-sos-odf lingered for an hour that way,
	// and removing its finalizer by hand did nothing because there was no
	// deletion in flight to unblock). The real Delete sets a deletionTimestamp,
	// which drives the sos.octools.io/cleanup finalizer -> DeleteCluster ->
	// finalizer release -> the object disappears. That path is already proven.
	if err := s.client.DynamicClient.Resource(nestedClusterGVR).
		Namespace(ns).Delete(r.Context(), name, metav1.DeleteOptions{}); err != nil {
		s.logger.Error("failed to delete cluster object", "error", err.Error())
		s.writeError(w, http.StatusInternalServerError, "failed to delete cluster")
		return
	}

	s.logger.Info("cluster deletion requested", "cluster", name)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "deleting"})
}

func (s *Server) getClusterStatus(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}
	status, _, _ := unstructured.NestedMap(obj.Object, "status")
	s.writeJSON(w, http.StatusOK, status)
}

func (s *Server) getClusterNodes(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}
	nodes, _, _ := unstructured.NestedSlice(obj.Object, "status", "nodes")
	s.writeJSON(w, http.StatusOK, map[string]interface{}{"nodes": nodes})
}

func (s *Server) getKubeconfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}

	secretRef, _, _ := unstructured.NestedString(obj.Object, "status", "kubeconfigSecretRef")
	ns := clusterSecretNamespace(obj)
	if secretRef == "" {
		s.writeError(w, http.StatusNotFound, "kubeconfig not yet available")
		return
	}

	data, ok := s.readCredential(w, r, ns, secretRef, "kubeconfig", "kubeconfig")
	if !ok {
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"kubeconfig": string(data)})
}

// readCredential reads a nested cluster's admin credential with the caller's
// own token, never the orchestrator's ServiceAccount: the API server lets
// through exactly the users who could read the Secret themselves, in every
// auth mode. On failure it writes the response and returns false.
func (s *Server) readCredential(w http.ResponseWriter, r *http.Request, ns, secret, key, what string) ([]byte, bool) {
	data, err := s.client.GetSecretDataAsUser(r.Context(), auth.UserToken(r.Context()), ns, secret, key)
	switch {
	case err == nil:
		return data, true
	case errors.Is(err, k8s.ErrNoUserToken), apierrors.IsUnauthorized(err):
		s.writeError(w, http.StatusUnauthorized, "reading the "+what+" needs your login token")
	case apierrors.IsForbidden(err):
		// "message" too: the console shows it instead of a generic 403 text.
		msg := fmt.Sprintf("you are not allowed to read the %s: it needs get secrets in namespace %s", what, ns)
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": msg, "message": msg})
	case apierrors.IsNotFound(err):
		s.writeError(w, http.StatusNotFound, what+" not found in "+ns+"/"+secret)
	default:
		s.writeError(w, http.StatusInternalServerError, "failed to read "+what+" from "+ns+"/"+secret+": "+err.Error())
	}
	return nil, false
}

// getExternalCA returns the public CA certificate that signs the host-route
// certificates (externalAccess.hostRoutes). Only ca.crt is read; the CA key
// stays in the Secret.
func (s *Server) getExternalCA(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}
	cluster, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterName")
	if cluster == "" {
		cluster = obj.GetName()
	}
	data, err := s.client.GetSecretData(r.Context(), clusterSecretNamespace(obj), cluster+"-external-access", "ca.crt")
	if err != nil || len(data) == 0 {
		s.writeError(w, http.StatusNotFound, "no host-route CA for this cluster (host routes not enabled or not published yet)")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"caCert": string(data)})
}

func (s *Server) getKubeadmin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}

	secretRef, _, _ := unstructured.NestedString(obj.Object, "status", "kubeadminSecretRef")
	ns := clusterSecretNamespace(obj)
	if secretRef == "" {
		s.writeError(w, http.StatusNotFound, "kubeadmin password not yet available")
		return
	}

	data, ok := s.readCredential(w, r, ns, secretRef, "password", "kubeadmin password")
	if !ok {
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"password": string(data)})
}

func (s *Server) getClusterLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	obj, err := s.findCluster(r, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "cluster not found")
		return
	}

	history, _, _ := unstructured.NestedSlice(obj.Object, "status", "phaseHistory")
	s.writeJSON(w, http.StatusOK, map[string]interface{}{"phases": history})
}

func (s *Server) previewConfig(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}

	var spec crd.NestedClusterSpec
	if err := json.Unmarshal(body, &spec); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var hosts []installer.HostConfig
	nodes := buildNodeList(spec)
	for _, n := range nodes {
		hosts = append(hosts, installer.HostConfig{
			Name: n.Name,
			Role: n.Role,
		})
	}

	installCfg := installer.GenerateInstallConfig(spec, hosts, "<PULL_SECRET>", "<SSH_KEY>")
	agentCfg := installer.GenerateAgentConfig(spec, hosts)

	s.writeJSON(w, http.StatusOK, map[string]string{
		"installConfig": installCfg,
		"agentConfig":   agentCfg,
	})
}

func (s *Server) listStorageClasses(w http.ResponseWriter, r *http.Request) {
	list, err := s.client.DynamicClient.Resource(storageClassGVR).
		List(r.Context(), metav1.ListOptions{})
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "failed to list storage classes")
		return
	}

	names := make([]string, 0, len(list.Items))
	for _, sc := range list.Items {
		names = append(names, sc.GetName())
	}

	s.writeJSON(w, http.StatusOK, map[string]interface{}{"items": names})
}

func (s *Server) listNADs(w http.ResponseWriter, r *http.Request) {
	type nadItem struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}

	var items []nadItem
	namespacesParam := r.URL.Query().Get("namespaces")

	if namespacesParam != "" {
		seen := map[string]bool{}
		for _, ns := range strings.Split(namespacesParam, ",") {
			ns = strings.TrimSpace(ns)
			if ns == "" || seen[ns] {
				continue
			}
			seen[ns] = true
			list, err := s.client.DynamicClient.Resource(nadGVR).
				Namespace(ns).List(r.Context(), metav1.ListOptions{})
			if err != nil {
				continue
			}
			for _, nad := range list.Items {
				items = append(items, nadItem{
					Name:      nad.GetName(),
					Namespace: nad.GetNamespace(),
				})
			}
		}
	} else {
		list, err := s.client.DynamicClient.Resource(nadGVR).
			Namespace("").List(r.Context(), metav1.ListOptions{})
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "failed to list NADs")
			return
		}
		for _, nad := range list.Items {
			items = append(items, nadItem{
				Name:      nad.GetName(),
				Namespace: nad.GetNamespace(),
			})
		}
	}

	if items == nil {
		items = []nadItem{}
	}
	s.writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

// listOCPVersions returns the supported minors of a distribution
// (?distribution=OKD; OpenShift by default), newest first, and, best effort,
// the release each one installs today:
// {"items":["5.0","4.22"],"latest":{"5.0":"5.0.1","4.22":"4.22.22"}}.
func (s *Server) listOCPVersions(w http.ResponseWriter, r *http.Request) {
	dist, err := release.ParseDistribution(r.URL.Query().Get("distribution"))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	versions := release.SupportedMinorsFor(dist)

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	s.writeJSON(w, http.StatusOK, map[string]interface{}{
		"distribution": dist,
		"items":        versions,
		"latest":       release.Default.LatestFor(ctx, dist, versions),
	})
}

// listNetworkPlugins returns the network plugin choices (OVN-Kubernetes,
// Calico, Cilium) with their versions, newest first, for the wizard.
func (s *Server) listNetworkPlugins(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]interface{}{"items": cni.Plugins()})
}

func (s *Server) findCluster(r *http.Request, name string) (*unstructured.Unstructured, error) {
	list, err := s.client.DynamicClient.Resource(nestedClusterGVR).
		Namespace("").List(r.Context(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].GetName() == name {
			return &list.Items[i], nil
		}
	}
	return nil, &notFoundError{name: name}
}

func buildNodeList(spec crd.NestedClusterSpec) []crd.NodeNameEntry {
	if len(spec.NodeNames) > 0 {
		return spec.NodeNames
	}
	var nodes []crd.NodeNameEntry
	for i := 0; i < spec.Masters.Count; i++ {
		nodes = append(nodes, crd.NodeNameEntry{
			Name: fmt.Sprintf("%s-master-%d", spec.ClusterName, i),
			Role: "master",
		})
	}
	for i := 0; i < spec.Workers.Count; i++ {
		nodes = append(nodes, crd.NodeNameEntry{
			Name: fmt.Sprintf("%s-worker-%d", spec.ClusterName, i),
			Role: "worker",
		})
	}
	return nodes
}

type notFoundError struct {
	name string
}

func (e *notFoundError) Error() string {
	return "cluster not found: " + e.name
}

// clusterSecretNamespace returns the namespace the per-cluster Secrets
// actually live in. PostInstall writes kubeconfig/kubeadmin into the
// CLUSTER's namespace (spec.namespace), not the namespace holding the CR, so
// reading them with obj.GetNamespace() always missed and surfaced as a flat
// 500 behind the console's Download Kubeconfig / Copy Kubeadmin Password
// buttons.
func clusterSecretNamespace(obj *unstructured.Unstructured) string {
	if ns, _, _ := unstructured.NestedString(obj.Object, "spec", "namespace"); ns != "" {
		return ns
	}
	return obj.GetNamespace()
}
