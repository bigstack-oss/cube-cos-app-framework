package framework

import (
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/rancher"
	log "go-micro.dev/v5/logger"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// ingressController is how the ingress-lb service reaches the controller RKE2 runs.
type ingressController struct {
	podName string
	http    intstr.IntOrString
	https   intstr.IntOrString
}

// runsTraefik tells whether RKE2 gives a new cluster of this version Traefik, which it does
// from v1.36, instead of ingress-nginx.
func (h *Helper) runsTraefik() bool {
	version, err := parseRke2Version(h.Spec.Kubernetes.Version)
	if err != nil {
		log.Warnf("framework: %v; assuming its ingress controller is ingress-nginx", err)
		return false
	}

	return version.major > 1 || version.minor >= 36
}

func (h *Helper) ingressController() ingressController {
	if h.runsTraefik() {
		return ingressController{
			podName: "rke2-traefik",
			http:    intstr.FromString("web"),
			https:   intstr.FromString("websecure"),
		}
	}

	return ingressController{
		podName: "rke2-ingress-nginx",
		http:    intstr.FromInt32(80),
		https:   intstr.FromInt32(443),
	}
}

// genTraefikValues makes Traefik serve the ingresses our charts have, which are written for
// ingress-nginx: its class, its annotations, and in places no class at all. It returns nil
// for a cluster that runs ingress-nginx.
func (h *Helper) genTraefikValues() *rancher.Rke2Traefik {
	if !h.runsTraefik() {
		return nil
	}

	return &rancher.Rke2Traefik{
		Providers: rancher.TraefikProviders{
			KubernetesIngressNginx: rancher.TraefikKubernetesIngressNginx{
				Enabled:                  true,
				WatchIngressWithoutClass: true,
			},
			// an ingress without a class belongs to the provider above, not to both
			KubernetesIngress: rancher.TraefikKubernetesIngress{IngressClass: "traefik"},
		},
		// Traefik finds the class by its controller, and RKE2 creates it only along with
		// ingress-nginx
		ExtraObjects: []any{
			map[string]any{
				"apiVersion": "networking.k8s.io/v1",
				"kind":       "IngressClass",
				"metadata":   map[string]any{"name": "nginx"},
				"spec":       map[string]any{"controller": "k8s.io/ingress-nginx"},
			},
		},
	}
}
