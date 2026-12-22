package release

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeQuay serves Quay's tag API for okd/scos-release, two pages per minor,
// and its manifest API for the multi-arch tags (4.22.0-okd-scos.8 has an
// amd64 image, .12 only arm64).
func fakeQuay(t *testing.T, calls *int) *httptest.Server {
	t.Helper()
	tags := []quayTag{
		{"5.0.0-okd-scos.9", "sha256:09", false}, {"5.0.0-okd-scos.10", "sha256:10", false},
		{"5.0.0-okd-scos.ec.4", "sha256:e4", false}, {"5.0.0-okd-scos.2", "sha256:02", false},
		{"4.22.0-okd-scos.10", "sha256:422", false}, {"4.22.0-okd-scos.8", "sha256:multi", true},
		{"4.22.0-okd-scos.12", "sha256:armonly", true},
	}
	lists := map[string]string{
		"sha256:multi": `{"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json","manifests":[` +
			`{"digest":"sha256:multiamd64","platform":{"architecture":"amd64","os":"linux"}},` +
			`{"digest":"sha256:multiarm64","platform":{"architecture":"arm64","os":"linux","variant":"v8"}}]}`,
		"sha256:armonly": `{"manifests":[{"digest":"sha256:armonlyarm64","platform":{"architecture":"arm64","os":"linux"}}]}`,
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if digest, ok := strings.CutPrefix(r.URL.Path, "/repository/okd/scos-release/manifest/"); ok {
			data, found := lists[digest]
			if !found {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"digest": digest, "is_manifest_list": true, "manifest_data": data})
			return
		}
		if r.URL.Path != "/repository/okd/scos-release/tag/" {
			http.NotFound(w, r)
			return
		}
		prefix := strings.TrimPrefix(r.URL.Query().Get("filter_tag_name"), "like:")
		var match []quayTag
		for _, tg := range tags {
			if strings.HasPrefix(tg.Name, prefix) {
				match = append(match, tg)
			}
		}
		page := r.URL.Query().Get("page")
		half := len(match) / 2
		body := map[string]any{"tags": match[:half], "has_additional": true}
		if page == "2" {
			body = map[string]any{"tags": match[half:], "has_additional": false}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
}

func okdResolver(srv *httptest.Server) *Resolver {
	return &Resolver{HTTP: srv.Client(), TTL: time.Minute, OKDRepo: DefaultOKDRepo, QuayAPI: srv.URL}
}

func TestResolveOKDMinorPicksNewestGAAcrossPages(t *testing.T) {
	calls := 0
	srv := fakeQuay(t, &calls)
	defer srv.Close()
	r := okdResolver(srv)
	rel, err := r.ResolveFor(context.Background(), OKD, "5.0")
	if err != nil {
		t.Fatal(err)
	}
	// .10 beats .9 numerically; the early candidate ec.4 is never picked.
	if rel.Version != "5.0.0-okd-scos.10" || rel.Image != "quay.io/okd/scos-release@sha256:10" {
		t.Fatalf("got %+v", rel)
	}
	if calls != 2 {
		t.Fatalf("want 2 pages fetched, got %d", calls)
	}
	if _, err := r.ResolveFor(context.Background(), OKD, "5.0.0-okd-scos.2"); err != nil || calls != 2 {
		t.Fatalf("second lookup of the minor must come from the cache (err %v, calls %d)", err, calls)
	}
}

func TestResolveOKDExactAndMissing(t *testing.T) {
	calls := 0
	srv := fakeQuay(t, &calls)
	defer srv.Close()
	r := okdResolver(srv)
	rel, err := r.ResolveFor(context.Background(), OKD, "4.22.0-okd-scos.10")
	if err != nil || rel.Image != "quay.io/okd/scos-release@sha256:422" {
		t.Fatalf("got %+v, %v", rel, err)
	}
	if _, err := r.ResolveFor(context.Background(), OKD, "4.22.0-okd-scos.99"); err == nil || !strings.Contains(err.Error(), "not a published release") {
		t.Fatalf("want not published, got %v", err)
	}
}

func TestResolveOKDRefusesNonQuayRepo(t *testing.T) {
	r := &Resolver{HTTP: http.DefaultClient, TTL: time.Minute, OKDRepo: "registry.example.com/okd/scos-release", QuayAPI: "http://127.0.0.1:1"}
	if _, err := r.ResolveFor(context.Background(), OKD, "5.0"); err == nil || !strings.Contains(err.Error(), "quay.io") {
		t.Fatalf("want quay.io error, got %v", err)
	}
}

func TestSupportedFor(t *testing.T) {
	for _, c := range []struct {
		d  Distribution
		v  string
		ok bool
	}{
		{OpenShift, "4.22", true},
		{OpenShift, "4.22.14", true},
		{OpenShift, "5.0.0-okd-scos.10", false}, // an OKD release under OpenShift
		{OKD, "5.0", true},
		{OKD, "4.22.0-okd-scos.10", true},
		{OKD, "5.1.0-okd-scos.ec.4", false}, // 5.1 not supported
		{OKD, "4.22.14", false},             // an OpenShift release name under OKD
		{OKD, "4.21", false},
	} {
		err := SupportedFor(c.d, c.v)
		if (err == nil) != c.ok {
			t.Errorf("SupportedFor(%s, %q) = %v, want ok=%v", c.d, c.v, err, c.ok)
		}
	}
}

func TestParseDistribution(t *testing.T) {
	for in, want := range map[string]Distribution{"": OpenShift, "OpenShift": OpenShift, "OKD": OKD, " OKD ": OKD} {
		got, err := ParseDistribution(in)
		if err != nil || got != want {
			t.Errorf("ParseDistribution(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseDistribution("okd"); err == nil {
		t.Error("lowercase okd must be refused (the CRD enum is case-sensitive)")
	}
}

// Older OKD 4.22 tags are multi-arch manifest lists: they resolve to their
// linux/amd64 image. A list without one is refused by name and skipped for a
// minor (here the newest 4.22 tag, .12, is arm64 only).
func TestResolveOKDManifestLists(t *testing.T) {
	calls := 0
	srv := fakeQuay(t, &calls)
	defer srv.Close()
	r := okdResolver(srv)
	rel, err := r.ResolveFor(context.Background(), OKD, "4.22.0-okd-scos.8")
	if err != nil || rel.Version != "4.22.0-okd-scos.8" || rel.Image != "quay.io/okd/scos-release@sha256:multiamd64" {
		t.Fatalf("the list's amd64 image: got %+v, %v", rel, err)
	}
	before := calls
	if rel, err := r.ResolveFor(context.Background(), OKD, "4.22.0-okd-scos.8"); err != nil || rel.Image != "quay.io/okd/scos-release@sha256:multiamd64" || calls != before {
		t.Fatalf("the second lookup must come from the caches: %+v, %v, %d more calls", rel, err, calls-before)
	}
	if _, err := r.ResolveFor(context.Background(), OKD, "4.22.0-okd-scos.12"); err == nil || !strings.Contains(err.Error(), "no linux/amd64 image") {
		t.Fatalf("want no linux/amd64 image, got %v", err)
	}
	if rel, err := r.ResolveFor(context.Background(), OKD, "4.22"); err != nil || rel.Version != "4.22.0-okd-scos.10" || rel.Image != "quay.io/okd/scos-release@sha256:422" {
		t.Fatalf("the minor skips the arm64-only .12 and picks .10: got %+v, %v", rel, err)
	}

	// On arm64 (RELEASE_ARCH) the same list gives its arm64 image.
	arm := okdResolver(srv)
	arm.Arch = "arm64"
	if rel, err := arm.ResolveFor(context.Background(), OKD, "4.22.0-okd-scos.12"); err != nil || rel.Image != "quay.io/okd/scos-release@sha256:armonlyarm64" {
		t.Fatalf("arm64: got %+v, %v", rel, err)
	}
}

// When the newest tag of a minor is a manifest list, its amd64 image is used
// (not an older single-arch release).
func TestResolveOKDNewestIsManifestList(t *testing.T) {
	calls := 0
	srv := fakeQuay(t, &calls)
	defer srv.Close()
	r := okdResolver(srv)
	r.okdCache = map[string]cachedTags{"4.22": {fetched: time.Now(), tags: []quayTag{
		{"4.22.0-okd-scos.7", "sha256:07", false}, {"4.22.0-okd-scos.8", "sha256:multi", true},
	}}}
	if rel, err := r.ResolveFor(context.Background(), OKD, "4.22"); err != nil || rel.Version != "4.22.0-okd-scos.8" || rel.Image != "quay.io/okd/scos-release@sha256:multiamd64" {
		t.Fatalf("got %+v, %v", rel, err)
	}
}
