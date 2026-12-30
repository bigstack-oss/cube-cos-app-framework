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
	appsv1 "k8s.io/api/apps/v1"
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

	addonStart int // add-on reads after the nodes are done before RKE2 starts renewing
	addonLag   int // add-on reads the renewal then takes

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

	case strings.HasPrefix(r.URL.Path, "/k8s/clusters/c-m-1/apis/"):
		renewing := false
		if strings.HasSuffix(r.URL.Path, "/jobs") && f.addonStart+f.addonLag > 0 {
			if f.addonStart > 0 {
				f.addonStart--
			} else {
				f.addonLag--
				renewing = true
			}
		}
		if !strings.HasSuffix(r.URL.Path, "/jobs") {
			fmt.Fprint(w, `{"items":[]}`)
			return
		}
		complete := "True"
		if renewing {
			complete = "False"
		}
		fmt.Fprintf(w, `{"items":[{"metadata":{"name":"helm-install-rke2-coredns","labels":{"helmcharts.helm.cattle.io/chart":"rke2-coredns"}},"status":{"conditions":[{"type":"Complete","status":%q}]}},
			{"metadata":{"name":"helm-install-rke2-runtimeclasses","labels":{"helmcharts.helm.cattle.io/chart":"rke2-runtimeclasses"}}},
			{"metadata":{"name":"somebody-elses"}}]}`, complete)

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
		{"add-ons renewed after the nodes are done",
			// the first read is the check before the upgrade
			fakeRancher{version: "v1.32.4+rke2r1", kubelets: on("v1.32.4+rke2r1"), tags: both("v1.33.13-rke2r2"), addonStart: 3, addonLag: 4},
			"snapshot 1,v1.33.13+rke2r2", ""},
		{"no next minor while add-ons are still renewed",
			fakeRancher{version: "v1.33.13+rke2r2", kubelets: on("v1.33.13+rke2r2"), tags: both("v1.34.13-rke2r1"), addonLag: 4},
			"", ""},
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
			if left := tt.fake.addonStart + tt.fake.addonLag; tt.wantErr == "" && left > 0 {
				t.Fatalf("returned with %d add-on reads left", left)
			}
		})
	}
}

func TestAddonRolledOut(t *testing.T) {
	deployments := []struct {
		name   string
		status string
		want   bool
	}{
		{"rolled out", `{"observedGeneration":2,"replicas":2,"updatedReplicas":2,"conditions":[{"type":"Available","status":"True"}]}`, true},
		{"one replica has no node", `{"observedGeneration":2,"replicas":2,"updatedReplicas":2,"unavailableReplicas":1,"conditions":[{"type":"Available","status":"True"}]}`, true},
		{"the old replica holds the host port", `{"observedGeneration":2,"replicas":3,"updatedReplicas":2,"conditions":[{"type":"Available","status":"True"}]}`, false},
		{"new replicas not made yet", `{"observedGeneration":2,"replicas":1,"updatedReplicas":1,"conditions":[{"type":"Available","status":"True"}]}`, false},
		{"not available", `{"observedGeneration":2,"replicas":2,"updatedReplicas":2,"conditions":[{"type":"Available","status":"False"}]}`, false},
		{"change not taken up", `{"observedGeneration":1,"replicas":2,"updatedReplicas":2,"conditions":[{"type":"Available","status":"True"}]}`, false},
	}
	for _, tt := range deployments {
		t.Run("deployment "+tt.name, func(t *testing.T) {
			d := appsv1.Deployment{}
			err := json.Unmarshal([]byte(`{"metadata":{"generation":2},"spec":{"replicas":2},"status":`+tt.status+`}`), &d)
			if err != nil {
				t.Fatal(err)
			}
			if got := isDeploymentRolledOut(d); got != tt.want {
				t.Fatalf("rolled out = %v, want %v", got, tt.want)
			}
		})
	}

	daemonSets := []struct {
		name   string
		status string
		want   bool
	}{
		{"rolled out", `{"observedGeneration":2,"desiredNumberScheduled":4,"updatedNumberScheduled":4,"numberAvailable":4}`, true},
		{"one node to go", `{"observedGeneration":2,"desiredNumberScheduled":4,"updatedNumberScheduled":3,"numberAvailable":4}`, false},
		{"one pod down", `{"observedGeneration":2,"desiredNumberScheduled":4,"updatedNumberScheduled":4,"numberAvailable":3}`, false},
		{"change not taken up", `{"observedGeneration":1,"desiredNumberScheduled":4,"updatedNumberScheduled":4,"numberAvailable":4}`, false},
	}
	for _, tt := range daemonSets {
		t.Run("daemonset "+tt.name, func(t *testing.T) {
			d := appsv1.DaemonSet{}
			err := json.Unmarshal([]byte(`{"metadata":{"generation":2},"status":`+tt.status+`}`), &d)
			if err != nil {
				t.Fatal(err)
			}
			if got := isDaemonSetRolledOut(d); got != tt.want {
				t.Fatalf("rolled out = %v, want %v", got, tt.want)
			}
		})
	}

	if !isRke2Addon(map[string]string{"meta.helm.sh/release-name": "rke2-cilium"}) || isRke2Addon(map[string]string{"meta.helm.sh/release-name": "cinder-csi"}) || isRke2Addon(nil) {
		t.Fatal("only rke2- releases are RKE2 add-ons")
	}
}
