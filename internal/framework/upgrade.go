package framework

import (
	"cmp"
	"encoding/json"
	"fmt"
	nethttp "net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/rancher"
	"github.com/bigstack-oss/cube-cos-app-framework/internal/definition/base"
	log "go-micro.dev/v5/logger"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	provisioningClusters = "/apis/provisioning.cattle.io/v1/namespaces/fleet-default/clusters/"
	rkeControlPlanes     = "/apis/rke.cattle.io/v1/namespaces/fleet-default/rkecontrolplanes/"
)

var (
	upgradePollInterval = 10 * time.Second
	snapshotTimeout     = 10 * time.Minute

	// Nodes upgrade one at a time and each re-imports its preloaded images, which
	// keeps it NotReady for 7 to 10 minutes.
	upgradeBaseTimeout = 30 * time.Minute
	upgradeNodeTimeout = 15 * time.Minute

	// RKE2 starts to renew its add-ons some seconds after a node reports the new version,
	// so nothing may be pending for this many polls in a row.
	upgradeSettledPolls = 3

	// release candidates (v1.36.7-rc1+rke2r1) do not match
	rke2VersionFormat = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)\+rke2r(\d+)$`)

	// what a node pulls to change its RKE2 version
	rke2UpgradeImages = []string{"rancher/system-agent-installer-rke2", "rancher/rke2-runtime"}
)

type rke2Version struct {
	major, minor, patch, revision int
	raw                           string
}

type downstreamCluster struct {
	Metadata struct {
		Labels     map[string]string `json:"labels"`
		Generation int               `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		KubernetesVersion string `json:"kubernetesVersion"`
		RkeConfig         struct {
			EtcdSnapshotCreate  snapshotRequest `json:"etcdSnapshotCreate"`
			MachineGlobalConfig struct {
				// a string or a list, as RKE2 accepts both
				IngressController json.RawMessage `json:"ingress-controller"`
			} `json:"machineGlobalConfig"`
		} `json:"rkeConfig"`
	} `json:"spec"`
	Status struct {
		ClusterName        string `json:"clusterName"`
		ObservedGeneration int    `json:"observedGeneration"`
		Conditions         []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

type snapshotRequest struct {
	Generation int `json:"generation"`
}

type controlPlane struct {
	Status struct {
		EtcdSnapshotCreate      snapshotRequest `json:"etcdSnapshotCreate"`
		EtcdSnapshotCreatePhase string          `json:"etcdSnapshotCreatePhase"`
	} `json:"status"`
}

type downstreamNode struct {
	Hostname string `json:"hostname"`
	State    string `json:"state"`
	Info     struct {
		Kubernetes struct {
			KubeletVersion string `json:"kubeletVersion"`
		} `json:"kubernetes"`
	} `json:"info"`
}

// UpgradeKubernetes moves the framework's cluster up one RKE2 minor, to the newest
// release that Rancher offers and the local registry holds. Rancher accepts any version
// here, a lower one included, so the target is checked on this side.
func (h *Helper) UpgradeKubernetes() error {
	name := h.Spec.Framework.Name
	cluster, err := h.getDownstreamCluster(name)
	if err != nil {
		return err
	}
	if cluster.Metadata.Labels["managedBy"] != "cubecosAppControl" {
		return fmt.Errorf("upgrade: cluster %s is not a framework created by appctl", name)
	}

	current, err := parseRke2Version(cluster.Spec.KubernetesVersion)
	if err != nil {
		return err
	}

	nodes, err := h.listDownstreamNodes(cluster.Status.ClusterName)
	if err != nil {
		return err
	}

	// An earlier upgrade may still be running, so finish that one instead of stacking
	// the next minor on top of it.
	pending, err := h.pendingUpgrade(cluster, current)
	if err != nil {
		return err
	}
	if pending != "" {
		log.Infof("upgrade: %s is not settled on %s yet (%s), waiting for it before anything else", name, current.raw, pending)
		err = h.waitKubernetesOn(name, current, len(nodes))
		if err != nil {
			return err
		}
		log.Infof("upgrade: %s is Ready on %s, run the upgrade again to go further", name, current.raw)
		return nil
	}

	offered, err := h.listOfferedRke2Versions()
	if err != nil {
		return err
	}
	candidates := nextMinorVersions(current, offered)
	if len(candidates) == 0 {
		log.Infof("upgrade: %s stays on %s, this Rancher offers no v%d.%d release", name, current.raw, current.major, current.minor+1)
		return nil
	}

	// RKE2 v1.37 does not start with ingress-nginx as the only ingress controller, and a
	// cluster from before v1.36 has just that unless its config names traefik.
	ingress := string(cluster.Spec.RkeConfig.MachineGlobalConfig.IngressController)
	if current.minor == 36 && !strings.Contains(ingress, "traefik") {
		return fmt.Errorf(
			"upgrade: %s runs ingress-nginx only, which RKE2 v1.37 does not start with; add traefik first, see https://docs.rke2.io/reference/ingress_migration",
			name,
		)
	}

	target, err := h.newestVersionInRegistry(candidates)
	if err != nil {
		return err
	}

	log.Infof("upgrade: taking an etcd snapshot of %s", name)
	err = h.snapshotEtcd(name, cluster.Spec.RkeConfig.EtcdSnapshotCreate.Generation+1)
	if err != nil {
		return err
	}

	log.Infof("upgrade: moving %s from %s to %s", name, current.raw, target.raw)
	err = h.patchDownstreamCluster(name, map[string]any{"kubernetesVersion": target.raw})
	if err != nil {
		return err
	}
	err = h.waitKubernetesOn(name, target, len(nodes))
	if err != nil {
		return err
	}

	log.Infof("upgrade: %s is Ready on %s", name, target.raw)
	return nil
}

func parseRke2Version(raw string) (rke2Version, error) {
	m := rke2VersionFormat.FindStringSubmatch(raw)
	if m == nil {
		return rke2Version{}, fmt.Errorf("upgrade: %q is not an RKE2 release version", raw)
	}

	n := [4]int{}
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}

	return rke2Version{major: n[0], minor: n[1], patch: n[2], revision: n[3], raw: raw}, nil
}

// nextMinorVersions returns the releases one minor above current, newest first.
func nextMinorVersions(current rke2Version, offered []string) []rke2Version {
	next := []rke2Version{}
	for _, raw := range offered {
		v, err := parseRke2Version(raw)
		if err == nil && v.major == current.major && v.minor == current.minor+1 {
			next = append(next, v)
		}
	}

	slices.SortFunc(next, func(a, b rke2Version) int {
		return cmp.Or(cmp.Compare(b.patch, a.patch), cmp.Compare(b.revision, a.revision))
	})
	return next
}

// newestVersionInRegistry picks the first candidate the local registry can serve. The
// nodes have no other source on an air-gapped site, and an upgrade whose images are
// missing leaves the first node down.
func (h *Helper) newestVersionInRegistry(candidates []rke2Version) (rke2Version, error) {
	held := map[string][]string{}
	for _, image := range rke2UpgradeImages {
		tags, err := h.listRegistryTags(image)
		if err != nil {
			return rke2Version{}, err
		}
		held[image] = tags
	}

	for _, candidate := range candidates {
		tag := strings.ReplaceAll(candidate.raw, "+", "-")
		missing := slices.ContainsFunc(rke2UpgradeImages, func(image string) bool {
			return !slices.Contains(held[image], tag)
		})
		if !missing {
			return candidate, nil
		}
	}

	return rke2Version{}, fmt.Errorf(
		"upgrade: the local registry holds no v%d.%d release Rancher offers (newest offered is %s, needs %s)",
		candidates[0].major, candidates[0].minor, candidates[0].raw, strings.Join(rke2UpgradeImages, " and "),
	)
}

func (h *Helper) listRegistryTags(image string) ([]string, error) {
	url := fmt.Sprintf(
		"%s://%s:%d/v2/%s/tags/list",
		h.Spec.Kubernetes.Registry.Protocol, base.DataCenterVip, h.Spec.Kubernetes.Registry.Port, image,
	)
	resp, err := h.http.R().Get(url)
	if err != nil {
		return nil, fmt.Errorf("upgrade: failed to list tags of %s(%w)", image, err)
	}
	if resp.StatusCode() == nethttp.StatusNotFound {
		return nil, nil
	}
	if resp.IsError() {
		return nil, fmt.Errorf("upgrade: failed to list tags of %s(%d %s)", image, resp.StatusCode(), resp.String())
	}

	list := ImageResp{}
	err = json.Unmarshal(resp.Body(), &list)
	return list.Tags, err
}

func (h *Helper) listOfferedRke2Versions() ([]string, error) {
	releases := struct {
		Data []struct {
			Version string `json:"version"`
		} `json:"data"`
	}{}
	err := h.getFromRancher("/v1-rke2-release/releases", &releases)
	if err != nil {
		return nil, err
	}

	versions := []string{}
	for _, release := range releases.Data {
		versions = append(versions, release.Version)
	}
	return versions, nil
}

func (h *Helper) snapshotEtcd(name string, generation int) error {
	err := h.patchDownstreamCluster(name, map[string]any{
		"rkeConfig": map[string]any{"etcdSnapshotCreate": snapshotRequest{Generation: generation}},
	})
	if err != nil {
		return err
	}

	return pollUntil(snapshotTimeout, func() (string, error) {
		cp := controlPlane{}
		err := h.getFromRancher(rkeControlPlanes+name, &cp)
		if err != nil {
			return err.Error(), nil
		}
		if cp.Status.EtcdSnapshotCreate.Generation != generation {
			return "etcd snapshot has not started", nil
		}
		switch cp.Status.EtcdSnapshotCreatePhase {
		case "Finished":
			return "", nil
		case "Failed":
			return "", fmt.Errorf("upgrade: etcd snapshot of %s failed, its version is unchanged", name)
		}
		return "etcd snapshot is " + cp.Status.EtcdSnapshotCreatePhase, nil
	})
}

func (h *Helper) waitKubernetesOn(name string, version rke2Version, nodes int) error {
	timeout := upgradeBaseTimeout + time.Duration(nodes)*upgradeNodeTimeout
	last := ""
	settled := 0
	return pollUntil(timeout, func() (string, error) {
		pending := ""
		cluster, err := h.getDownstreamCluster(name)
		if err == nil {
			if cluster.Spec.KubernetesVersion != version.raw {
				return "", fmt.Errorf("upgrade: the version of %s was changed to %s meanwhile", name, cluster.Spec.KubernetesVersion)
			}
			pending, err = h.pendingUpgrade(cluster, version)
		}
		// Rancher can be briefly away during a long wait, so an error only counts as pending
		if err != nil {
			pending = err.Error()
		}
		if pending != "" && pending != last {
			log.Infof("upgrade: waiting for %s on %s: %s", name, version.raw, pending)
		}
		last = pending
		if pending != "" {
			settled = 0
			return pending, nil
		}
		settled++
		if settled < upgradeSettledPolls {
			return "checking that it stays settled", nil
		}
		return "", nil
	})
}

// pendingUpgrade says what still keeps the cluster from being Ready on version, or ""
// once nothing does.
func (h *Helper) pendingUpgrade(cluster *downstreamCluster, version rke2Version) (string, error) {
	if cluster.Status.ObservedGeneration < cluster.Metadata.Generation {
		return "Rancher has not taken up the change", nil
	}

	nodes, err := h.listDownstreamNodes(cluster.Status.ClusterName)
	if err != nil {
		return "", err
	}
	if len(nodes) == 0 {
		return "Rancher lists no nodes", nil
	}
	waiting := []string{}
	for _, node := range nodes {
		if node.State != "active" || node.Info.Kubernetes.KubeletVersion != version.raw {
			waiting = append(waiting, fmt.Sprintf("%s %s %s", node.Hostname, node.Info.Kubernetes.KubeletVersion, node.State))
		}
	}
	if len(waiting) > 0 {
		return strings.Join(waiting, ", "), nil
	}

	unmet := map[string]bool{"Ready": true, "Updated": true}
	for _, condition := range cluster.Status.Conditions {
		if !unmet[condition.Type] {
			continue
		}
		if condition.Status != "True" {
			return strings.TrimSpace(condition.Type + " is " + condition.Status + " " + condition.Message), nil
		}
		delete(unmet, condition.Type)
	}
	if len(unmet) > 0 {
		return "Rancher does not report the cluster Ready and Updated", nil
	}

	return h.pendingAddons(cluster.Status.ClusterName)
}

// pendingAddons names the RKE2 add-ons (CNI, DNS, ingress and so on) that are still being
// renewed. Rancher reports the cluster Ready without looking at them, and the cluster has
// no working DNS or ingress until they are done.
func (h *Helper) pendingAddons(clusterId string) (string, error) {
	kubeSystem := func(group, resource string) string {
		return fmt.Sprintf("/k8s/clusters/%s/apis/%s/v1/namespaces/kube-system/%s", clusterId, group, resource)
	}
	jobs, deployments, daemonSets := batchv1.JobList{}, appsv1.DeploymentList{}, appsv1.DaemonSetList{}
	err := h.getFromRancher(kubeSystem("batch", "jobs"), &jobs)
	if err != nil {
		return "", err
	}
	err = h.getFromRancher(kubeSystem("apps", "deployments"), &deployments)
	if err != nil {
		return "", err
	}
	err = h.getFromRancher(kubeSystem("apps", "daemonsets"), &daemonSets)
	if err != nil {
		return "", err
	}

	waiting := []string{}
	for _, job := range jobs.Items {
		chart := job.Labels["helmcharts.helm.cattle.io/chart"]
		// RKE2 v1.35.11 installs this chart over and over, so its job is never done for
		// long. It holds RuntimeClasses only and runs nothing.
		if chart == "rke2-runtimeclasses" {
			continue
		}
		if strings.HasPrefix(chart, "rke2-") && !isJobComplete(job) {
			waiting = append(waiting, "job "+job.Name)
		}
	}
	for _, deployment := range deployments.Items {
		if isRke2Addon(deployment.Annotations) && !isDeploymentRolledOut(deployment) {
			waiting = append(waiting, "deployment "+deployment.Name)
		}
	}
	for _, daemonSet := range daemonSets.Items {
		if isRke2Addon(daemonSet.Annotations) && !isDaemonSetRolledOut(daemonSet) {
			waiting = append(waiting, "daemonset "+daemonSet.Name)
		}
	}
	if len(waiting) > 0 {
		return "RKE2 add-ons: " + strings.Join(waiting, ", "), nil
	}

	return "", nil
}

// isRke2Addon leaves out what else runs in kube-system, the CSI drivers for example.
func isRke2Addon(annotations map[string]string) bool {
	return strings.HasPrefix(annotations["meta.helm.sh/release-name"], "rke2-")
}

func isJobComplete(job batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue
	})
}

// isDeploymentRolledOut accepts a replica that cannot be placed as long as the deployment
// is Available: cilium-operator wants two nodes and stays at 1 of 2 on a single one.
func isDeploymentRolledOut(d appsv1.Deployment) bool {
	if d.Status.ObservedGeneration < d.Generation || d.Status.Replicas > d.Status.UpdatedReplicas {
		return false
	}
	if d.Spec.Replicas != nil && d.Status.UpdatedReplicas < *d.Spec.Replicas {
		return false
	}
	return slices.ContainsFunc(d.Status.Conditions, func(c appsv1.DeploymentCondition) bool {
		return c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue
	})
}

func isDaemonSetRolledOut(d appsv1.DaemonSet) bool {
	return d.Status.ObservedGeneration >= d.Generation &&
		d.Status.UpdatedNumberScheduled >= d.Status.DesiredNumberScheduled &&
		d.Status.NumberAvailable >= d.Status.DesiredNumberScheduled
}

func (h *Helper) getDownstreamCluster(name string) (*downstreamCluster, error) {
	cluster := &downstreamCluster{}
	err := h.getFromRancher(provisioningClusters+name, cluster)
	if err != nil {
		return nil, err
	}
	return cluster, nil
}

func (h *Helper) listDownstreamNodes(clusterId string) ([]downstreamNode, error) {
	nodes := struct {
		Data []downstreamNode `json:"data"`
	}{}
	err := h.getFromRancher("/v3/clusters/"+clusterId+"/nodes", &nodes)
	return nodes.Data, err
}

func (h *Helper) patchDownstreamCluster(name string, spec map[string]any) error {
	body, err := json.Marshal(map[string]any{"spec": spec})
	if err != nil {
		return err
	}

	resp, err := h.Rancher.Http.R().
		SetHeaders(rancher.GenAuthHeaders(h.Spec.Rancher.Token)).
		SetHeader("Content-Type", "application/merge-patch+json").
		// resty repeats the content type as Accept when none is set, which Rancher answers with 406
		SetHeader("Accept", "application/json").
		SetBody(body).
		Patch(h.Spec.Rancher.Url + provisioningClusters + name)
	if err != nil {
		return fmt.Errorf("upgrade: failed to patch cluster %s(%w)", name, err)
	}
	if resp.IsError() {
		return fmt.Errorf("upgrade: failed to patch cluster %s(%d %s)", name, resp.StatusCode(), resp.String())
	}
	return nil
}

func (h *Helper) getFromRancher(path string, out any) error {
	resp, err := h.Rancher.Http.R().
		SetHeaders(rancher.GenAuthHeaders(h.Spec.Rancher.Token)).
		Get(h.Spec.Rancher.Url + path)
	if err != nil {
		return fmt.Errorf("upgrade: failed to get %s from rancher(%w)", path, err)
	}
	if resp.IsError() {
		return fmt.Errorf("upgrade: failed to get %s from rancher(%d %s)", path, resp.StatusCode(), resp.String())
	}
	return json.Unmarshal(resp.Body(), out)
}

// pollUntil calls check until it reports nothing pending, returns an error, or time is up.
func pollUntil(timeout time.Duration, check func() (string, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		pending, err := check()
		if err != nil || pending == "" {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("upgrade: gave up after %s: %s", timeout, pending)
		}
		time.Sleep(upgradePollInterval)
	}
}
