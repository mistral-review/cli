package mistralapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetDeploymentDistinguishesNullAbsentAndMalformedSecrets(t *testing.T) {
	tests := []struct {
		name          string
		managed       string
		wantPresent   bool
		wantNull      bool
		wantAbsent    bool
		wantMalformed bool
	}{
		{name: "explicit null", managed: `{"spec":{"secrets":null},"status":{}}`, wantNull: true},
		{name: "absent secrets", managed: `{"spec":{},"status":{}}`, wantAbsent: true},
		{name: "null managed is not null secrets", managed: `null`, wantAbsent: true},
		{name: "malformed secrets", managed: `{"spec":{"secrets":{}},"status":{}}`, wantMalformed: true},
		{name: "malformed entry", managed: `{"spec":{"secrets":[{"env_var_name":"X"}]},"status":{}}`, wantMalformed: true},
		{name: "empty list", managed: `{"spec":{"secrets":[]},"status":{}}`, wantPresent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"id":"dep-1","name":"worker","managed":%s}`, tc.managed)
			}))
			defer srv.Close()
			client := NewClient("fake-key")
			client.BaseURL = srv.URL
			client.HTTP = srv.Client()
			dep, err := client.GetDeployment(context.Background(), "worker")
			if err != nil {
				t.Fatal(err)
			}
			if dep.SecretsPresent != tc.wantPresent || dep.SecretsNull != tc.wantNull || dep.SecretsAbsent != tc.wantAbsent || dep.SecretsMalformed != tc.wantMalformed {
				t.Errorf("flags = present:%t null:%t absent:%t malformed:%t, want present:%t null:%t absent:%t malformed:%t",
					dep.SecretsPresent, dep.SecretsNull, dep.SecretsAbsent, dep.SecretsMalformed,
					tc.wantPresent, tc.wantNull, tc.wantAbsent, tc.wantMalformed)
			}
		})
	}
}
