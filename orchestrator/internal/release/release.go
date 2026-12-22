// Package release turns the OpenShift version picked in the wizard ("4.22",
// "5.0" or an exact "4.22.22") into a release payload pinned by digest.
//
// Minor versions resolve to the newest release in the stable-X.Y channel of
// the OpenShift update graph (the same data `oc adm upgrade` uses), falling
// back to fast-X.Y while a new minor has no stable release yet. Before this,
// the version came from whatever openshift-install binary was baked into the
// helper image, so "4.22" installed 4.22.14 long after 4.22.22 shipped, and
// the wizard's choice was ignored altogether.
//
// OKD (the community distribution) has no usable update graph, so its
// releases are resolved from the tags of quay.io/okd/scos-release instead:
// "5.0" is the newest X.Y.Z-okd-scos.N tag of that minor, pinned by digest.
package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultGraphURL is the public OpenShift update graph (Cincinnati).
const DefaultGraphURL = "https://api.openshift.com/api/upgrades_info/v1/graph"

// fallbackRepo is where an exact version is looked up by tag when the graph
// cannot be reached.
const fallbackRepo = "quay.io/openshift-release-dev/ocp-release"

// Distribution is what a nested cluster runs: OpenShift (the default) or OKD.
type Distribution string

const (
	OpenShift Distribution = "OpenShift"
	OKD       Distribution = "OKD"
)

// ParseDistribution accepts "" (OpenShift), "OpenShift" and "OKD".
func ParseDistribution(s string) (Distribution, error) {
	switch strings.TrimSpace(s) {
	case "", string(OpenShift):
		return OpenShift, nil
	case string(OKD):
		return OKD, nil
	}
	return "", fmt.Errorf("unknown distribution %q: use OpenShift or OKD", s)
}

// Product is the name shown to users: "OpenShift" or "OKD".
func (d Distribution) Product() string {
	if d == OKD {
		return "OKD"
	}
	return "OpenShift"
}

// VirtProduct names what "add virtualization" installs in a nested cluster of
// this distribution: Red Hat's OpenShift Virtualization, or on OKD the
// community KubeVirt HyperConverged operator. Every user-facing message about
// nested virtualization uses it.
func (d Distribution) VirtProduct() string {
	if d == OKD {
		return "KubeVirt (community HyperConverged)"
	}
	return "OpenShift Virtualization"
}

// DefaultOKDRepo holds the OKD (SCOS) release payloads. It must be on quay.io:
// tags are listed through Quay's API.
const DefaultOKDRepo = "quay.io/okd/scos-release"

// okdGARe matches an OKD release's pre-release part: "okd-scos.10" (GA);
// "okd-scos.ec.4" is an early candidate and never picked for a minor.
var okdGARe = regexp.MustCompile(`^okd-scos\.\d+$`)

// Release is a resolved OpenShift release.
type Release struct {
	Version string `json:"version"`
	// Image is the release payload, pinned by digest when it came from the
	// graph (tag only for the offline fallback).
	Image string `json:"image"`
}

// SupportedMinors are the OpenShift minors this tool installs, newest first:
// the only ones tested end to end. Older minors only appeared to work while
// every cluster got the helper image's 4.22.14 regardless of the choice; add
// a minor here only together with a real install test.
var SupportedMinors = []string{"5.0", "4.22"}

// OKDSupportedMinors are the OKD minors this tool installs, newest first.
// Same rule as SupportedMinors: add one only together with a real install test.
var OKDSupportedMinors = []string{"5.0", "4.22"}

// SupportedMinorsFor returns the minors offered for a distribution.
func SupportedMinorsFor(d Distribution) []string {
	if d == OKD {
		return OKDSupportedMinors
	}
	return SupportedMinors
}

// SupportedFor accepts a supported minor of the distribution, or a release of
// one in that distribution's naming: "4.22.14" for OpenShift,
// "4.22.0-okd-scos.10" for OKD. An OKD version for OpenShift (or the reverse)
// is refused, so a release is never looked up in the wrong place.
func SupportedFor(d Distribution, requested string) error {
	if d != OKD {
		if v, err := Parse(requested); err == nil && strings.HasPrefix(v.Pre, "okd") {
			return fmt.Errorf("%s is an OKD release: choose the OKD distribution for it", strings.TrimSpace(requested))
		}
		return Supported(requested)
	}
	v, err := Parse(requested)
	if err != nil {
		return err
	}
	if v.HasPatch && !strings.HasPrefix(v.Pre, "okd-scos.") {
		return fmt.Errorf("OKD %s is not an OKD release name: use X.Y (latest release of that minor) or X.Y.Z-okd-scos.N", strings.TrimSpace(requested))
	}
	for _, m := range OKDSupportedMinors {
		if v.MinorString() == m {
			return nil
		}
	}
	return fmt.Errorf("OKD %s is not supported by Shift-on-Shift Virt: choose %s (or a release of them, e.g. %s.0-okd-scos.1)",
		strings.TrimSpace(requested), strings.Join(OKDSupportedMinors, " or "), OKDSupportedMinors[len(OKDSupportedMinors)-1])
}

// Supported accepts a supported OpenShift minor or any release of one ("4.22.14").
func Supported(requested string) error {
	v, err := Parse(requested)
	if err != nil {
		return err
	}
	for _, m := range SupportedMinors {
		if v.MinorString() == m {
			return nil
		}
	}
	return fmt.Errorf("OpenShift %s is not supported by Shift-on-Shift Virt: choose %s (or a release of them, e.g. %s.1)",
		strings.TrimSpace(requested), strings.Join(SupportedMinors, " or "), SupportedMinors[len(SupportedMinors)-1])
}

// maxGraphResponse caps what is read from the update graph (real channels
// are ~150 KB).
const maxGraphResponse = 8 << 20

var versionRe = regexp.MustCompile(`^(\d+)\.(\d+)(?:\.(\d+)(?:-([0-9A-Za-z.-]+))?)?$`)

// Version is a parsed OpenShift version.
type Version struct {
	Major, Minor, Patch int
	Pre                 string // "rc.3", "ec.1"; empty for GA
	HasPatch            bool   // false for "4.22"
}

// Parse accepts "X.Y", "X.Y.Z" and "X.Y.Z-pre".
func Parse(s string) (Version, error) {
	m := versionRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return Version{}, fmt.Errorf("invalid OpenShift version %q: use X.Y (latest release of that minor) or X.Y.Z", s)
	}
	v := Version{Pre: m[4]}
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		v.Patch, _ = strconv.Atoi(m[3])
		v.HasPatch = true
	}
	return v, nil
}

// MinorString is "X.Y".
func (v Version) MinorString() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

// Less orders versions numerically; a pre-release sorts before its GA.
func Less(a, b Version) bool {
	if a.Major != b.Major {
		return a.Major < b.Major
	}
	if a.Minor != b.Minor {
		return a.Minor < b.Minor
	}
	if a.Patch != b.Patch {
		return a.Patch < b.Patch
	}
	if a.Pre == b.Pre {
		return false
	}
	if a.Pre == "" || b.Pre == "" {
		return a.Pre != "" // GA is newer than any pre-release
	}
	return preLess(a.Pre, b.Pre)
}

func preLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		if ea == nil && eb == nil {
			return na < nb
		}
		return pa[i] < pb[i]
	}
	return len(pa) < len(pb)
}

// Resolver looks releases up in the update graph, with a short cache so the
// wizard's version list does not query the graph on every page load.
type Resolver struct {
	GraphURL string
	Arch     string
	HTTP     *http.Client
	TTL      time.Duration
	// OKDRepo is the quay.io repository with OKD release payloads; QuayAPI is
	// Quay's REST API base (tests point it at a fake server).
	OKDRepo string
	QuayAPI string

	mu       sync.Mutex
	cache    map[string]cachedChannel
	okdCache map[string]cachedTags
	// okdPlatform caches the single-arch digest picked from a multi-arch
	// manifest list ("<list digest>/<arch>"); manifests never change.
	okdPlatform map[string]string
}

type cachedTags struct {
	tags    []quayTag
	fetched time.Time
}

type quayTag struct {
	Name   string `json:"name"`
	Digest string `json:"manifest_digest"`
	// ManifestList: a multi-arch tag (older OKD 4.22 releases). The install
	// uses its linux/<Arch> image, a regular single-arch release payload
	// (okdPlatformDigest), as the graph serves for OpenShift.
	ManifestList bool `json:"is_manifest_list"`
}

type cachedChannel struct {
	nodes   []graphNode
	fetched time.Time
}

type graphNode struct {
	Version string `json:"version"`
	Payload string `json:"payload"`
}

// NewFromEnv builds a resolver; RELEASE_GRAPH_URL and RELEASE_ARCH override
// the public graph and amd64 (e.g. a mirrored update service).
func NewFromEnv() *Resolver {
	r := &Resolver{
		GraphURL: DefaultGraphURL,
		Arch:     "amd64",
		HTTP:     &http.Client{Timeout: 15 * time.Second},
		TTL:      10 * time.Minute,
		OKDRepo:  DefaultOKDRepo,
		QuayAPI:  "https://quay.io/api/v1",
	}
	if repo := strings.TrimSpace(os.Getenv("OKD_RELEASE_REPO")); repo != "" {
		r.OKDRepo = repo
	}
	if u := strings.TrimSpace(os.Getenv("RELEASE_GRAPH_URL")); u != "" {
		r.GraphURL = u
	}
	if a := strings.TrimSpace(os.Getenv("RELEASE_ARCH")); a != "" {
		r.Arch = a
	}
	return r
}

// Default is the process-wide resolver (API and install phases share its cache).
var Default = NewFromEnv()

func (r *Resolver) channel(ctx context.Context, name string) ([]graphNode, error) {
	r.mu.Lock()
	if c, ok := r.cache[name]; ok && time.Since(c.fetched) < r.TTL {
		r.mu.Unlock()
		return c.nodes, nil
	}
	r.mu.Unlock()

	q := url.Values{"channel": {name}, "arch": {r.Arch}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.GraphURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying the OpenShift update graph (%s): %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenShift update graph (%s): HTTP %d", name, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGraphResponse+1))
	if err != nil {
		return nil, fmt.Errorf("reading the OpenShift update graph (%s): %w", name, err)
	}
	if len(raw) > maxGraphResponse {
		return nil, fmt.Errorf("OpenShift update graph (%s): response larger than %d bytes", name, maxGraphResponse)
	}
	var body struct {
		Nodes []graphNode `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decoding the OpenShift update graph (%s): %w", name, err)
	}
	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[string]cachedChannel{}
	}
	r.cache[name] = cachedChannel{nodes: body.Nodes, fetched: time.Now()}
	r.mu.Unlock()
	return body.Nodes, nil
}

// Resolve returns the release to install for a requested version.
//
//	"4.22"    newest GA release in stable-4.22 (fast-4.22 if stable is empty)
//	"4.22.22" that release (stable, fast, then candidate channel)
//
// When the graph is unreachable an exact GA version still resolves by tag in
// quay.io/openshift-release-dev/ocp-release; a minor version cannot.
func (r *Resolver) Resolve(ctx context.Context, requested string) (Release, error) {
	want, err := Parse(requested)
	if err != nil {
		return Release{}, err
	}
	minor := want.MinorString()

	if !want.HasPatch {
		var lastErr error
		for _, ch := range []string{"stable-" + minor, "fast-" + minor} {
			nodes, err := r.channel(ctx, ch)
			if err != nil {
				lastErr = err
				continue
			}
			if rel, ok := newestGA(nodes, want); ok {
				return rel, nil
			}
		}
		if lastErr != nil {
			return Release{}, fmt.Errorf("cannot resolve the latest OpenShift %s release: %w", minor, lastErr)
		}
		return Release{}, fmt.Errorf("no OpenShift %s release is available yet (channels stable-%s and fast-%s are empty)", minor, minor, minor)
	}

	exact := strings.TrimSpace(requested)
	reachable := false
	var lastErr error
	for _, ch := range []string{"stable-" + minor, "fast-" + minor, "candidate-" + minor} {
		nodes, err := r.channel(ctx, ch)
		if err != nil {
			lastErr = err
			continue
		}
		reachable = true
		for _, n := range nodes {
			if n.Version == exact && n.Payload != "" {
				return Release{Version: n.Version, Image: n.Payload}, nil
			}
		}
	}
	if !reachable && want.Pre == "" {
		return Release{Version: exact, Image: fmt.Sprintf("%s:%s-%s", fallbackRepo, exact, archSuffix(r.Arch))}, nil
	}
	if !reachable {
		return Release{}, fmt.Errorf("cannot resolve OpenShift %s: %w", exact, lastErr)
	}
	return Release{}, fmt.Errorf("OpenShift %s is not a published release (not in the stable, fast or candidate %s channels)", exact, minor)
}

// newestGA picks the newest non-pre-release node of want's minor.
func newestGA(nodes []graphNode, want Version) (Release, bool) {
	var best *Version
	var rel Release
	for _, n := range nodes {
		v, err := Parse(n.Version)
		if err != nil || v.Pre != "" || !v.HasPatch || n.Payload == "" {
			continue
		}
		// fast-5.0 also lists the 4.22 releases that upgrade into it.
		if v.Major != want.Major || v.Minor != want.Minor {
			continue
		}
		if best == nil || Less(*best, v) {
			vv := v
			best = &vv
			rel = Release{Version: n.Version, Image: n.Payload}
		}
	}
	return rel, best != nil
}

// Latest resolves several minor versions, best effort: minors that cannot be
// resolved are left out. Used to show "4.22 (4.22.22)" in the wizard.
func (r *Resolver) Latest(ctx context.Context, minors []string) map[string]string {
	out := map[string]string{}
	for _, m := range minors {
		if rel, err := r.Resolve(ctx, m); err == nil {
			out[m] = rel.Version
		}
	}
	return out
}

// ResolveFor resolves a version of a distribution: OpenShift through the
// update graph (Resolve), OKD through the release repository's tags.
func (r *Resolver) ResolveFor(ctx context.Context, d Distribution, requested string) (Release, error) {
	if d != OKD {
		return r.Resolve(ctx, requested)
	}
	return r.resolveOKD(ctx, requested)
}

// LatestFor is Latest for a distribution.
func (r *Resolver) LatestFor(ctx context.Context, d Distribution, minors []string) map[string]string {
	out := map[string]string{}
	for _, m := range minors {
		if rel, err := r.ResolveFor(ctx, d, m); err == nil {
			out[m] = rel.Version
		}
	}
	return out
}

//	"5.0"                newest X.Y.Z-okd-scos.N tag of 5.0 (early candidates skipped)
//	"5.0.0-okd-scos.10"  that tag
//
// The image is pinned by digest: the tag's own, or for a multi-arch tag the
// digest of its linux/<Arch> image (okdPlatformDigest).
func (r *Resolver) resolveOKD(ctx context.Context, requested string) (Release, error) {
	want, err := Parse(requested)
	if err != nil {
		return Release{}, err
	}
	minor := want.MinorString()
	tags, err := r.okdTags(ctx, minor)
	if err != nil {
		return Release{}, fmt.Errorf("cannot resolve OKD %s: %w", strings.TrimSpace(requested), err)
	}
	repo := strings.TrimSuffix(r.OKDRepo, "/")
	if want.HasPatch {
		exact := strings.TrimSpace(requested)
		for _, t := range tags {
			if t.Name == exact && t.Digest != "" {
				digest, err := r.okdPlatformDigest(ctx, t)
				if err != nil {
					return Release{}, fmt.Errorf("OKD %s: %w", exact, err)
				}
				return Release{Version: t.Name, Image: repo + "@" + digest}, nil
			}
		}
		return Release{}, fmt.Errorf("OKD %s is not a published release (no such tag in %s)", exact, repo)
	}
	// GA tags of the minor, newest first; the first with an image for this
	// architecture wins (a multi-arch tag without one is skipped).
	type candidate struct {
		v Version
		t quayTag
	}
	var cands []candidate
	for _, t := range tags {
		v, err := Parse(t.Name)
		if err != nil || !v.HasPatch || !okdGARe.MatchString(v.Pre) || t.Digest == "" {
			continue
		}
		if v.Major != want.Major || v.Minor != want.Minor {
			continue
		}
		cands = append(cands, candidate{v, t})
	}
	sort.SliceStable(cands, func(i, j int) bool { return Less(cands[j].v, cands[i].v) })
	for _, c := range cands {
		digest, err := r.okdPlatformDigest(ctx, c.t)
		if errors.Is(err, errNoPlatformImage) {
			continue
		}
		if err != nil {
			return Release{}, fmt.Errorf("cannot resolve OKD %s: %w", minor, err)
		}
		return Release{Version: c.t.Name, Image: repo + "@" + digest}, nil
	}
	return Release{}, fmt.Errorf("no OKD %s release is available yet (no X.Y.Z-okd-scos.N tag of %s in %s)", minor, minor, repo)
}

// errNoPlatformImage: a multi-arch tag has no image for this architecture.
var errNoPlatformImage = errors.New("no image for this architecture")

// digestRe guards the digest put into the manifest API path.
var digestRe = regexp.MustCompile(`^sha256:[A-Za-z0-9]+$`)

// okdPlatformDigest is the digest to install for tag t: its own for a
// single-arch image; for a multi-arch manifest list, the digest of its
// linux/<Arch> image (read from Quay's manifest API). That image is a regular
// single-arch release payload. Cached for good: manifests never change.
func (r *Resolver) okdPlatformDigest(ctx context.Context, t quayTag) (string, error) {
	if !t.ManifestList {
		return t.Digest, nil
	}
	arch := r.Arch
	if arch == "" {
		arch = "amd64"
	}
	key := t.Digest + "/" + arch
	r.mu.Lock()
	if d, ok := r.okdPlatform[key]; ok {
		r.mu.Unlock()
		return d, nil
	}
	r.mu.Unlock()
	if !digestRe.MatchString(t.Digest) {
		return "", fmt.Errorf("tag %s has an unexpected digest %q", t.Name, t.Digest)
	}
	path, err := quayRepoPath(r.OKDRepo)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimSuffix(r.QuayAPI, "/")+"/repository/"+path+"/manifest/"+t.Digest, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("reading the manifest list of %s: %w", t.Name, err)
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxGraphResponse+1))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("reading the manifest list of %s: HTTP %d", t.Name, resp.StatusCode)
	}
	if rerr != nil || len(raw) > maxGraphResponse {
		return "", fmt.Errorf("reading the manifest list of %s: response unreadable or too large", t.Name)
	}
	var body struct {
		ManifestData string `json:"manifest_data"`
	}
	var list struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", fmt.Errorf("decoding the manifest list of %s: %w", t.Name, err)
	}
	if err := json.Unmarshal([]byte(body.ManifestData), &list); err != nil {
		return "", fmt.Errorf("decoding the manifest list of %s: %w", t.Name, err)
	}
	for _, m := range list.Manifests {
		if m.Platform.OS == "linux" && m.Platform.Architecture == arch && digestRe.MatchString(m.Digest) {
			r.mu.Lock()
			if r.okdPlatform == nil {
				r.okdPlatform = map[string]string{}
			}
			r.okdPlatform[key] = m.Digest
			r.mu.Unlock()
			return m.Digest, nil
		}
	}
	return "", fmt.Errorf("%w: the multi-architecture image %s has no linux/%s image", errNoPlatformImage, t.Name, arch)
}

// quayRepoPath turns quay.io/<org>/<repo> into <org>/<repo> for Quay's API.
func quayRepoPath(repo string) (string, error) {
	repo = strings.TrimSuffix(repo, "/")
	path, ok := strings.CutPrefix(repo, "quay.io/")
	if !ok || strings.Count(path, "/") != 1 {
		return "", fmt.Errorf("OKD_RELEASE_REPO %q must be a quay.io/<org>/<repo> repository", repo)
	}
	return path, nil
}

// okdTags lists the release repository's active tags of a minor ("5.0.*"),
// through Quay's REST API, cached for TTL.
func (r *Resolver) okdTags(ctx context.Context, minor string) ([]quayTag, error) {
	r.mu.Lock()
	if c, ok := r.okdCache[minor]; ok && time.Since(c.fetched) < r.TTL {
		r.mu.Unlock()
		return c.tags, nil
	}
	r.mu.Unlock()

	repo := strings.TrimSuffix(r.OKDRepo, "/")
	path, err := quayRepoPath(repo)
	if err != nil {
		return nil, err
	}
	var all []quayTag
	for page := 1; page <= 20; page++ {
		q := url.Values{"limit": {"100"}, "page": {strconv.Itoa(page)}, "onlyActiveTags": {"true"},
			"filter_tag_name": {"like:" + minor + "."}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			strings.TrimSuffix(r.QuayAPI, "/")+"/repository/"+path+"/tag/?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := r.HTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("listing %s tags: %w", repo, err)
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxGraphResponse+1))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("listing %s tags: HTTP %d", repo, resp.StatusCode)
		}
		if rerr != nil {
			return nil, fmt.Errorf("reading %s tags: %w", repo, rerr)
		}
		if len(raw) > maxGraphResponse {
			return nil, fmt.Errorf("listing %s tags: response larger than %d bytes", repo, maxGraphResponse)
		}
		var body struct {
			Tags          []quayTag `json:"tags"`
			HasAdditional bool      `json:"has_additional"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, fmt.Errorf("decoding %s tags: %w", repo, err)
		}
		all = append(all, body.Tags...)
		if !body.HasAdditional {
			break
		}
	}
	r.mu.Lock()
	if r.okdCache == nil {
		r.okdCache = map[string]cachedTags{}
	}
	r.okdCache[minor] = cachedTags{tags: all, fetched: time.Now()}
	r.mu.Unlock()
	return all, nil
}

func archSuffix(arch string) string {
	switch arch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return arch
	}
}
