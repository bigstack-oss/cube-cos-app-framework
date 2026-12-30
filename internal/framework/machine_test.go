package framework

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNodeUserData(t *testing.T) {
	h := &Helper{}
	h.Spec.Framework.Name = "fw"
	h.Spec.Framework.Networks.LoadBalancer.Ip = "192.0.2.10"

	raw := h.genNodeUserData()
	userData := struct {
		RunCmd []string `yaml:"runcmd"`
	}{}
	if err := yaml.Unmarshal([]byte(raw), &userData); err != nil {
		t.Fatalf("the user data is not YAML: %v\n%s", err, raw)
	}
	if !strings.HasPrefix(raw, "#cloud-config\n") || len(userData.RunCmd) != 2 {
		t.Fatalf("user data = %q, want a cloud-config with two commands", raw)
	}

	for i, want := range []string{
		`echo "192.0.2.10 fw.`,
		"fs.inotify.max_user_instances = 8192",
	} {
		if !strings.Contains(userData.RunCmd[i], want) {
			t.Errorf("command %d = %q, want it to have %q", i, userData.RunCmd[i], want)
		}
	}
}
