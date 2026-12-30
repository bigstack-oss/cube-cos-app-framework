package framework

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"testing"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/openstack/v2"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/projects"
)

// storageApi lists items the way cinder and manila do for an admin: only the
// admin project's own, unless all_tenants is asked for.
func storageApi(t *testing.T, kind, projectKey string) (*gophercloud.ServiceClient, *[]string) {
	deleted := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			*deleted = append(*deleted, path.Base(r.URL.Path))
			w.WriteHeader(http.StatusAccepted)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("offset") != "" {
			fmt.Fprintf(w, `{"%s": []}`, kind)
			return
		}

		items := fmt.Sprintf(`{"id": "admins", "%s": "admin"}`, projectKey)
		if r.URL.Query().Get("all_tenants") == "true" {
			items += fmt.Sprintf(`, {"id": "ours", "%[1]s": "fw"}, {"id": "others", "%[1]s": "other"}`, projectKey)
		}
		fmt.Fprintf(w, `{"%s": [%s]}`, kind, items)
	}))
	t.Cleanup(server.Close)

	return &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{},
		Endpoint:       server.URL + "/",
	}, deleted
}

func TestDeleteStorageOfTheFrameworkOnly(t *testing.T) {
	storage, deletedVolumes := storageApi(t, "volumes", "os-vol-tenant-attr:tenant_id")
	share, deletedShares := storageApi(t, "shares", "project_id")

	h := &Helper{Openstack: &openstack.Helper{Storage: storage, Share: share}}
	h.Spec.Openstack.Project = &projects.Project{ID: "fw"}

	if err := h.deleteVolumes(); err != nil {
		t.Fatal(err)
	}
	if err := h.deleteShares(); err != nil {
		t.Fatal(err)
	}

	want := []string{"ours"}
	if !reflect.DeepEqual(*deletedVolumes, want) {
		t.Errorf("deleted volumes = %v, want %v", *deletedVolumes, want)
	}
	if !reflect.DeepEqual(*deletedShares, want) {
		t.Errorf("deleted shares = %v, want %v", *deletedShares, want)
	}
}
