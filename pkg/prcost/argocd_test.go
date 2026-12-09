package prcost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

func TestArgoCDClient(t *testing.T) {
	t.Parallel()

	var seenAuth, seenAppHeader, seenProjectHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/v1/applications/checkout":
			assert.Equal(t, "shop", r.URL.Query().Get("appNamespace"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"metadata": {"annotations": {"cost-intelligence.octopus.com/monthly-budget": "450"}},
				"spec": {"project": "commerce"}
			}`))
		case "/api/v1/applications/checkout/manifests":
			assert.Equal(t, "shop", r.URL.Query().Get("appNamespace"))
			assert.Equal(t, "abc123", r.URL.Query().Get("revision"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"manifests": ["{\"kind\":\"Deployment\",\"metadata\":{\"name\":\"api\"}}"]}`))
		case "/extensions/cost-intel/api/cost-analysis/checkout/change-cost":
			// Argo CD's extension proxy reads the token from the argocd.token cookie only.
			if c, err := r.Cookie("argocd.token"); err != nil || c.Value != "secret-token" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message": "Auth cookie not found"}`))
				return
			}
			seenAppHeader = r.Header.Get("Argocd-Application-Name")
			seenProjectHeader = r.Header.Get("Argocd-Project-Name")
			var req models.ChangeRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Len(t, req.Head, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"monthlyChange": 42.5, "workloads": [], "skipped": []}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message": "app not found"}`))
		}
	}))
	defer srv.Close()

	cli := NewArgoCDClient(srv.URL, "secret-token", "", false)
	app := models.AppRef{Namespace: "shop", Name: "checkout"}

	info, err := cli.GetApplication(context.Background(), app)
	require.NoError(t, err)
	assert.Equal(t, "Bearer secret-token", seenAuth)
	assert.Equal(t, "commerce", info.Project)
	assert.Equal(t, "450", info.Annotations[BudgetAnnotation])

	manifests, err := cli.GetManifests(context.Background(), app, "abc123")
	require.NoError(t, err)
	assert.Len(t, manifests, 1)

	cost, err := cli.EstimateChange(context.Background(), app, info.Project, models.ChangeRequest{
		Head: []models.WorkloadSpec{{Kind: "Deployment", Name: "api"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "shop:checkout", seenAppHeader)
	assert.Equal(t, "commerce", seenProjectHeader)
	assert.InDelta(t, 42.5, cost.MonthlyChange, 1e-9)

	_, err = cli.GetApplication(context.Background(), models.AppRef{Namespace: "shop", Name: "missing"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 404: app not found")
}
