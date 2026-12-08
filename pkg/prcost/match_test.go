package prcost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

func TestParseApps(t *testing.T) {
	t.Parallel()

	raw := `
shop:checkout:
  - apps/checkout/**
  - base/**
shop:cart: apps/cart/**
api: services/api/
`
	got, err := ParseApps(raw, "argocd")
	require.NoError(t, err)
	require.Len(t, got, 3)

	assert.Equal(t, models.AppRef{Namespace: "argocd", Name: "api"}, got[0].App)
	assert.Equal(t, []string{"services/api/"}, got[0].Patterns)

	assert.Equal(t, models.AppRef{Namespace: "shop", Name: "cart"}, got[1].App)
	assert.Equal(t, []string{"apps/cart/**"}, got[1].Patterns)

	assert.Equal(t, models.AppRef{Namespace: "shop", Name: "checkout"}, got[2].App)
	assert.Equal(t, []string{"apps/checkout/**", "base/**"}, got[2].Patterns)
}

func TestParseApps_Errors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "   ", "empty"},
		{"empty map", "{}", "no applications"},
		{"invalid yaml", ":\n  - [", "parse apps YAML"},
		{"bad ref", "shop::web: apps/**", "invalid application reference"},
		{"same key twice", "shop:web: apps/web/**\nshop:web: base/**", "parse apps YAML"},
		{"duplicate after default namespace", "argocd:web: a/**\nweb: b/**", "more than once"},
		{"empty list", "shop:web: []", "no path patterns"},
		{"empty string", "shop:web: ''", "empty path pattern"},
		{"non-string entry", "shop:web: [123]", "must be a string"},
		{"non-list value", "shop:web: 42", "string or list"},
		{"malformed glob", "shop:web: apps/[prod/**", "invalid path pattern"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseApps(tc.raw, "argocd")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestMatchPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		pattern string
		file    string
		want    bool
	}{
		{"apps/checkout/**", "apps/checkout/deployment.yaml", true},
		{"apps/checkout/**", "apps/checkout/overlays/prod/values.yaml", true},
		{"apps/checkout/**", "apps/checkout-worker/deployment.yaml", false},
		{"apps/checkout/", "apps/checkout/deployment.yaml", true},
		{"apps/checkout/", "apps/checkout/sub/kustomization.yaml", true},
		{"apps/*/values.yaml", "apps/checkout/values.yaml", true},
		{"apps/*/values.yaml", "apps/checkout/prod/values.yaml", false},
		{"apps/**/values.yaml", "apps/values.yaml", true},
		{"apps/**/values.yaml", "apps/checkout/prod/values.yaml", true},
		{"./apps/checkout/*.yaml", "apps/checkout/deploy.yaml", true},
		{"**/*.yaml", "chart/templates/deploy.yaml", true},
		{"**/*.yaml", "README.md", false},
		{"apps/checkout/deploy.yaml", "apps/checkout/deploy.yaml", true},
		{"", "apps/checkout/deploy.yaml", false},
		{"apps/**", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.pattern+"_"+tc.file, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, MatchPath(tc.pattern, tc.file))
		})
	}
}

func TestMatchApps(t *testing.T) {
	t.Parallel()

	mappings, err := ParseApps(`
shop:checkout:
  - apps/checkout/**
  - base/**
shop:cart:
  - apps/cart/**
`, "argocd")
	require.NoError(t, err)

	assert.Equal(t, []models.AppRef{{Namespace: "shop", Name: "checkout"}},
		MatchApps(mappings, []string{"base/limits.yaml", "README.md"}))
	assert.Empty(t, MatchApps(mappings, []string{"README.md"}))
}
