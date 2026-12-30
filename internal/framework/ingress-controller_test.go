package framework

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/rancher"
	"github.com/bigstack-oss/cube-cos-app-framework/internal/configs"
)

func TestIngressControllerFollowsVersion(t *testing.T) {
	tests := []struct {
		version string
		podName string
		http    string
		https   string
	}{
		{"v1.32.4+rke2r1", "rke2-ingress-nginx", "80", "443"},
		{"v1.35.11+rke2r1", "rke2-ingress-nginx", "80", "443"},
		{"v1.36.7+rke2r1", "rke2-traefik", "web", "websecure"},
		{"v1.37.3+rke2r1", "rke2-traefik", "web", "websecure"},
		{"not a version", "rke2-ingress-nginx", "80", "443"},
	}

	for _, tt := range tests {
		h := &Helper{}
		h.Spec.Kubernetes.Version = tt.version
		got := h.ingressController()
		if got.podName != tt.podName || got.http.String() != tt.http || got.https.String() != tt.https {
			t.Errorf("%s: ingressController() = %s %s %s, want %s %s %s", tt.version,
				got.podName, got.http.String(), got.https.String(), tt.podName, tt.http, tt.https)
		}
	}
}

func TestKubernetesSpecCarriesTraefikValues(t *testing.T) {
	chartValues := func(version string) string {
		h := &Helper{Spec: configs.DefaultSpec}
		h.Spec.Kubernetes.Cloud.Credential = &rancher.CloudCredential{}
		if version != "" {
			h.Spec.Kubernetes.Version = version
		}

		b, err := json.Marshal(h.genKubernetesSpec(nil).Spec.RkeConfig.ChartValues)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	got := chartValues("")
	for _, want := range []string{
		`"kubernetesIngressNGINX":{"enabled":true,"watchIngressWithoutClass":true}`,
		`"kubernetesIngress":{"ingressClass":"traefik"}`,
		`"extraObjects":[{"apiVersion":"networking.k8s.io/v1","kind":"IngressClass","metadata":{"name":"nginx"},"spec":{"controller":"k8s.io/ingress-nginx"}}]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the default framework's chart values miss %s: %s", want, got)
		}
	}

	if got := chartValues("v1.35.11+rke2r1"); strings.Contains(got, "traefik") {
		t.Errorf("a v1.35 framework runs ingress-nginx, but its chart values set traefik: %s", got)
	}
}
