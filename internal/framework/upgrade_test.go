package framework

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	bshttp "github.com/bigstack-oss/bigstack-dependency-go/pkg/http"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/rancher"
	"github.com/bigstack-oss/cube-cos-app-framework/internal/configs"
	"github.com/bigstack-oss/cube-cos-app-framework/internal/definition/base"
)

// fakeRancher serves the Rancher and registry calls of an upgrade for one cluster.
type fakeRancher struct {
	sync.Mutex
	version    string   // spec.kubernetesVersion
	kubelets   []string // what each node runs
	managedBy  string
	offered    []string
	tags       map[string][]string
	generation int
	snapshot   string // phase the snapshot ends in
	lag        int    // status reads before the nodes follow the spec
	ingress    string // machineGlobalConfig's ingress-controller, as JSON
	changeTo   string // somebody else sets this version once the upgrade is under way

	patches []string
}

func (f *fakeRancher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()

	switch {
	case r.Method == http.MethodPatch:
		if r.Header.Get("Content-Type") != "application/merge-patch+json" {
			http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
			return
		}
		// the API server answers in JSON, never in the patch's own media type
		if r.Header.Get("Accept") != "application/json" {
			http.Error(w, "not acceptable", http.StatusNotAcceptable)
			return
		}
		body := downstreamCluster{}
		json.NewDecoder(r.Body).Decode(&body)
		if v := body.Spec.KubernetesVersion; v != "" {
			f.version = v
			f.patches = append(f.patches, v)
		} else {
			f.generation = body.Spec.RkeConfig.EtcdSnapshotCreate.Generation
			f.patches = append(f.patches, fmt.Sprintf("snapshot %d", f.generation))
		}
		fmt.Fprint(w, `{}`)

	case strings.HasPrefix(r.URL.Path, provisioningClusters):
		if len(f.patches) > 1 && f.changeTo != "" {
			f.version = f.changeTo
		}
		if f.lag--; f.lag < 0 {
			for i := range f.kubelets {
				f.kubelets[i] = f.version
			}
		}
		fmt.Fprintf(w, `{"metadata":{"generation":2,"labels":{"managedBy":%q}},"spec":{"kubernetesVersion":%q,"rkeConfig":{"etcdSnapshotCreate":{"generation":%d},"machineGlobalConfig":{"ingress-controller":%s}}},
			"status":{"clusterName":"c-m-1","observedGeneration":2,"conditions":[{"type":"Updated","status":"True"},{"type":"Ready","status":"True"}]}}`,
			f.managedBy, f.version, f.generation, cmp.Or(f.ingress, "null"))

	case strings.HasPrefix(r.URL.Path, rkeControlPlanes):
		fmt.Fprintf(w, `{"status":{"etcdSnapshotCreate":{"generation":%d},"etcdSnapshotCreatePhase":%q}}`, f.generation, f.snapshot)

	case r.URL.Path == "/v3/clusters/c-m-1/nodes":
		nodes := []string{}
		for i, kubelet := range f.kubelets {
			nodes = append(nodes, fmt.Sprintf(`{"hostname":"n%d","state":"active","info":{"kubernetes":{"kubeletVersion":%q}}}`, i, kubelet))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(nodes, ","))

	case r.URL.Path == "/v1-rke2-release/releases":
		data := []string{}
		for _, v := range f.offered {
			data = append(data, fmt.Sprintf(`{"version":%q}`, v))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(data, ","))

	case strings.HasPrefix(r.URL.Path, "/v2/"):
		image := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/"), "/tags/list")
		tags, found := f.tags[image]
		if !found {
			http.Error(w, `{"errors":[{"code":"NAME_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(ImageResp{Name: image, Tags: tags})

	default:
		http.NotFound(w, r)
	}
}

func newUpgradeHelper(t *testing.T, f *fakeRancher) *Helper {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())

	interval, vip := upgradePollInterval, base.DataCenterVip
	upgradePollInterval, base.DataCenterVip = time.Millisecond, u.Hostname()
	t.Cleanup(func() { upgradePollInterval, base.DataCenterVip = interval, vip })

	r, err := rancher.NewHelper(rancher.Url(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	c, err := bshttp.NewHelper()
	if err != nil {
		t.Fatal(err)
	}

	h := &Helper{Rancher: r, http: c, Spec: configs.DefaultSpec}
	h.Spec.Framework.Name = "fw"
	h.Spec.Rancher.Url = server.URL
	h.Spec.Kubernetes.Registry.Port = port
	return h
}

func TestUpgradeKubernetes(t *testing.T) {
	offered := []string{"v1.32.4+rke2r1", "v1.33.9+rke2r1", "v1.33.13+rke2r1", "v1.33.13+rke2r2", "v1.33.14-rc1+rke2r1", "v1.34.13+rke2r1", "v1.37.3+rke2r1"}
	both := func(tags ...string) map[string][]string {
		return map[string][]string{rke2UpgradeImages[0]: tags, rke2UpgradeImages[1]: tags}
	}
	on := func(v string) []string { return []string{v, v} }

	tests := []struct {
		name    string
		fake    fakeRancher
		patches string
		wantErr string
	}{
		{"one minor up, newest patch and revision",
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), tags: both("v1.33.9-rke2r1", "v1.33.13-rke2r1", "v1.33.13-rke2r2", "v1.34.13-rke2r1"), lag: 5, generation: 3},
			"snapshot 4,v1.33.13+rke2r2", ""},
		{"newest the registry holds, not newest offered",
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), tags: both("v1.33.9-rke2r1")},
			"snapshot 1,v1.33.9+rke2r1", ""},
		{"an image missing leaves the cluster alone",
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), tags: map[string][]string{rke2UpgradeImages[0]: {"v1.33.13-rke2r2"}}},
			"", "local registry holds no v1.33"},
		{"no higher minor offered",
			fakeRancher{version: "v1.34.13+rke2r1", kubelets: on("v1.34.13+rke2r1")},
			"", ""},
		{"an earlier upgrade is finished, not stacked on",
			fakeRancher{version: "v1.33.13+rke2r2", kubelets: []string{"v1.33.13+rke2r2", "v1.32.4+rke2r1"}, tags: both("v1.34.13-rke2r1"), lag: 4},
			"", ""},
		{"a failed snapshot stops before the version changes",
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), tags: both("v1.33.13-rke2r2"), snapshot: "Failed"},
			"snapshot 1", "etcd snapshot of fw failed"},
		{"version changed by somebody else",
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), tags: both("v1.33.13-rke2r2"), lag: 9, changeTo: "v1.33.9+rke2r1"},
			"snapshot 1,v1.33.13+rke2r2", "changed to v1.33.9+rke2r1 meanwhile"},
		{"v1.37 is refused with ingress-nginx only",
			fakeRancher{version: "v1.36.7+rke2r1", kubelets: on("v1.36.7+rke2r1"), tags: both("v1.37.3-rke2r1")},
			"", "add traefik first"},
		{"v1.37 with both ingress controllers",
			fakeRancher{version: "v1.36.7+rke2r1", kubelets: on("v1.36.7+rke2r1"), tags: both("v1.37.3-rke2r1"), ingress: `["ingress-nginx","traefik"]`},
			"snapshot 1,v1.37.3+rke2r1", ""},
		{"not an appctl framework",
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), managedBy: "somebody"},
			"", "not a framework created by appctl"},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			tt.fake.offered = offered
			if tt.fake.managedBy == "" {
				tt.fake.managedBy = "cubecosAppControl"
			}
			if tt.fake.snapshot == "" {
				tt.fake.snapshot = "Finished"
			}

			err := newUpgradeHelper(t, &tt.fake).UpgradeKubernetes()
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if got := strings.Join(tt.fake.patches, ","); got != tt.patches {
				t.Fatalf("patches = %q, want %q", got, tt.patches)
			}
			if tt.wantErr == "" && tt.fake.lag >= 0 {
				t.Fatal("returned before the nodes followed the spec")
			}
		})
	}
}
