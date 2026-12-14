package framework

import (
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/goharbor/go-client/pkg/sdk/v2.0/client/user"
	"github.com/goharbor/go-client/pkg/sdk/v2.0/models"
)

func TestNewRegistryPasswordMeetsHarborPolicy(t *testing.T) {
	policy := []*regexp.Regexp{regexp.MustCompile(`[A-Z]`), regexp.MustCompile(`[a-z]`), regexp.MustCompile(`[0-9]`)}
	seen := map[string]bool{}

	for range 2000 {
		password, err := newRegistryPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(password) < 8 || len(password) > 128 {
			t.Fatalf("password %q is %d characters long, Harbor wants 8-128", password, len(password))
		}
		for _, rule := range policy {
			if !rule.MatchString(password) {
				t.Fatalf("password %q has no character matching %s", password, rule)
			}
		}
		if seen[password] {
			t.Fatalf("password %q was generated twice", password)
		}
		seen[password] = true
	}
}

func TestHarborErrorMessage(t *testing.T) {
	rejected := &user.CreateUserBadRequest{Payload: &models.Errors{Errors: []*models.Error{
		{Code: "BAD_REQUEST", Message: "the password or secret must be 8-128, inclusively, characters long with at least 1 uppercase letter, 1 lowercase letter and 1 number"},
	}}}

	tests := []struct {
		name string
		err  error
		want string
	}{
		{"harbor payload", rejected, "BAD_REQUEST: the password or secret must be 8-128, inclusively, characters long with at least 1 uppercase letter, 1 lowercase letter and 1 number"},
		{"wrapped harbor payload", fmt.Errorf("create user: %w", rejected), "BAD_REQUEST: the password or secret must be 8-128, inclusively, characters long with at least 1 uppercase letter, 1 lowercase letter and 1 number"},
		{"empty payload", &user.CreateUserBadRequest{}, "[POST /users][400] createUserBadRequest  <nil>"},
		{"plain error", errors.New("connection refused"), "connection refused"},
	}

	for _, tt := range tests {
		if got := harborErrorMessage(tt.err); got != tt.want {
			t.Errorf("%s: harborErrorMessage() = %q, want %q", tt.name, got, tt.want)
		}
	}
}
