package framework

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKubeconfigPerFramework(t *testing.T) {
	base := filepath.Join(t.TempDir(), "kubeconfig")
	first, second := &Helper{}, &Helper{}
	first.Spec.Kubernetes.Config = kubeconfigPath(base, "first")
	second.Spec.Kubernetes.Config = kubeconfigPath(base, "second")

	// a file left by an earlier appctl was readable by everyone
	if err := os.WriteFile(first.Spec.Kubernetes.Config, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	for name, h := range map[string]*Helper{"first": first, "second": second} {
		// Rancher's YAML literal starts with "|\n", which is cut off
		if err := saveKubeconfig([]byte("|\n"+name), h.Spec.Kubernetes.Config); err != nil {
			t.Fatal(err)
		}
	}

	got, err := os.ReadFile(first.Spec.Kubernetes.Config)
	if err != nil || string(got) != "first" {
		t.Errorf("first framework's kubeconfig = %q (%v), want its own", got, err)
	}

	info, err := os.Stat(first.Spec.Kubernetes.Config)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("kubeconfig mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}

	second.deleteKubeconfig()
	second.deleteKubeconfig()
	left, err := filepath.Glob(base + "*")
	if err != nil || len(left) != 1 || left[0] != first.Spec.Kubernetes.Config {
		t.Errorf("files after deleting the second framework = %v (%v), want only the first's", left, err)
	}
}

func TestKubeconfigPathWithoutName(t *testing.T) {
	if got := kubeconfigPath("/opt/appfw/kubeconfig", ""); got != "/opt/appfw/kubeconfig" {
		t.Errorf("kubeconfigPath() = %q, want the plain path", got)
	}
}
