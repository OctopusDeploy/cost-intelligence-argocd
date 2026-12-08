// Package prcost implements the GitHub Action that estimates the monthly cost of a pull request
// against a GitOps repository and posts or updates the cost comment on the pull request.
package prcost

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// AppMapping maps one Argo CD Application to the repository path patterns that feed its manifests.
type AppMapping struct {
	App      models.AppRef
	Patterns []string
}

// ParseApps parses the Action's apps input (YAML mapping of "<namespace>:<name>" or "<name>" to a
// glob pattern or list of glob patterns). Applications without a namespace prefix take
// defaultNamespace (or "argocd" when empty).
func ParseApps(raw, defaultNamespace string) ([]AppMapping, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("apps input is empty")
	}
	var entries map[string]any
	// Strict decoding rejects a key listed twice, which would otherwise keep only its last patterns.
	if err := yaml.UnmarshalStrict([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("parse apps YAML: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("apps input defines no applications")
	}
	defaultNS := cmp.Or(strings.TrimSpace(defaultNamespace), "argocd")

	seen := map[models.AppRef]bool{}
	mappings := make([]AppMapping, 0, len(entries))
	for k, v := range entries {
		ref, err := parseAppKey(k, defaultNS)
		if err != nil {
			return nil, err
		}
		if seen[ref] {
			return nil, fmt.Errorf("application %q is listed more than once", ref)
		}
		seen[ref] = true

		patterns, err := parsePatterns(ref, v)
		if err != nil {
			return nil, err
		}
		mappings = append(mappings, AppMapping{App: ref, Patterns: patterns})
	}
	slices.SortFunc(mappings, func(a, b AppMapping) int {
		return cmp.Compare(a.App.String(), b.App.String())
	})
	return mappings, nil
}

func parseAppKey(raw, defaultNamespace string) (models.AppRef, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return models.AppRef{}, errors.New("application name cannot be empty")
	}
	if strings.Contains(key, ":") {
		ref, err := models.ParseAppRef(key)
		if err != nil {
			return models.AppRef{}, fmt.Errorf("invalid application reference %q: %w", raw, err)
		}
		return ref, nil
	}
	return models.AppRef{Namespace: defaultNamespace, Name: key}, nil
}

func parsePatterns(ref models.AppRef, v any) ([]string, error) {
	switch val := v.(type) {
	case string:
		p := strings.TrimSpace(val)
		if p == "" {
			return nil, fmt.Errorf("application %q has an empty path pattern", ref)
		}
		if err := validatePattern(p); err != nil {
			return nil, fmt.Errorf("application %q has invalid path pattern %q: %w", ref, p, err)
		}
		return []string{p}, nil
	case []any:
		if len(val) == 0 {
			return nil, fmt.Errorf("application %q has no path patterns", ref)
		}
		out := make([]string, 0, len(val))
		for _, item := range val {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("application %q path pattern must be a string", ref)
			}
			s = strings.TrimSpace(s)
			if s == "" {
				return nil, fmt.Errorf("application %q has an empty path pattern", ref)
			}
			if err := validatePattern(s); err != nil {
				return nil, fmt.Errorf("application %q has invalid path pattern %q: %w", ref, s, err)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("application %q paths must be a string or list of strings", ref)
	}
}

func validatePattern(pattern string) error {
	p := normalizePath(pattern)
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return err
		}
	}
	return nil
}

// MatchApps returns the configured applications whose path patterns match at least one changed file,
// preserving mappings order.
func MatchApps(mappings []AppMapping, changedFiles []string) []models.AppRef {
	var matched []models.AppRef
	for _, m := range mappings {
		if appMatches(m.Patterns, changedFiles) {
			matched = append(matched, m.App)
		}
	}
	return matched
}

func appMatches(patterns, files []string) bool {
	for _, f := range files {
		for _, p := range patterns {
			if MatchPath(p, f) {
				return true
			}
		}
	}
	return false
}

// MatchPath reports whether file matches a repository glob pattern. It supports '*', '?', '**'
// (zero or more path segments), and a trailing '/' as shorthand for '/**'.
func MatchPath(pattern, file string) bool {
	p := normalizePath(pattern)
	f := normalizePath(file)
	if p == "" || f == "" {
		return false
	}
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	return matchSegments(strings.Split(p, "/"), strings.Split(f, "/"))
}

func normalizePath(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\\", "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	return strings.TrimPrefix(s, "/")
}

func matchSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive "**" segments so patterns like "**/**" stay linear.
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], segs[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		segs = segs[1:]
	}
	return len(segs) == 0
}
