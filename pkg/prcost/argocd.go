package prcost

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

const (
	defaultExtensionPath = "/extensions/cost-intel"
	defaultHTTPTimeout   = 30 * time.Second
	maxManifestRespBytes = 32 << 20 // 32 MiB for large rendered manifest sets
	maxAPIRespBytes      = 4 << 20  // 4 MiB for application and pricing responses
	maxErrSnippetBytes   = 256
)

// ApplicationInfo holds the fields the Action needs from Argo CD's Application API.
type ApplicationInfo struct {
	Project              string
	DestinationNamespace string
	MultiSource          bool
	Annotations          map[string]string
}

// ArgoCDClient talks to Argo CD's REST API and the Cost Intelligence extension proxy.
type ArgoCDClient struct {
	baseURL       string
	extensionPath string
	token         string
	httpClient    *http.Client
}

// NewArgoCDClient constructs an ArgoCDClient targeting baseURL with a bearer token.
func NewArgoCDClient(baseURL, token, extensionPath string, insecure bool) *ArgoCDClient {
	ext := strings.TrimRight(cmp.Or(strings.TrimSpace(extensionPath), defaultExtensionPath), "/")
	if !strings.HasPrefix(ext, "/") {
		ext = "/" + ext
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit user opt-in for self-signed Argo CD clusters
	}
	return &ArgoCDClient{
		baseURL:       strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		extensionPath: ext,
		token:         token,
		httpClient: &http.Client{
			Timeout:   defaultHTTPTimeout,
			Transport: transport,
		},
	}
}

// GetApplication fetches the Application's project and annotations from Argo CD.
func (c *ArgoCDClient) GetApplication(ctx context.Context, app models.AppRef) (ApplicationInfo, error) {
	q := url.Values{}
	q.Set("appNamespace", app.Namespace)
	endpoint := fmt.Sprintf("%s/api/v1/applications/%s?%s", c.baseURL, url.PathEscape(app.Name), q.Encode())

	var payload struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Project     string            `json:"project"`
			Sources     []json.RawMessage `json:"sources"`
			Destination struct {
				Namespace string `json:"namespace"`
			} `json:"destination"`
		} `json:"spec"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, maxAPIRespBytes, &payload); err != nil {
		return ApplicationInfo{}, err
	}
	return ApplicationInfo{
		Project:              cmp.Or(payload.Spec.Project, "default"),
		DestinationNamespace: payload.Spec.Destination.Namespace,
		MultiSource:          len(payload.Spec.Sources) > 0,
		Annotations:          payload.Metadata.Annotations,
	}, nil
}

// GetManifests asks Argo CD to render the Application's manifests at a specific Git revision.
func (c *ArgoCDClient) GetManifests(ctx context.Context, app models.AppRef, revision string) ([]string, error) {
	q := url.Values{}
	q.Set("appNamespace", app.Namespace)
	q.Set("revision", revision)
	endpoint := fmt.Sprintf("%s/api/v1/applications/%s/manifests?%s", c.baseURL, url.PathEscape(app.Name), q.Encode())

	var payload struct {
		Manifests []string `json:"manifests"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, maxManifestRespBytes, &payload); err != nil {
		return nil, err
	}
	return payload.Manifests, nil
}

// EstimateChange calls Cost Intelligence's POST /{app}/change-cost route through Argo CD's
// extension proxy.
func (c *ArgoCDClient) EstimateChange(ctx context.Context, app models.AppRef, project string, req models.ChangeRequest) (models.ChangeCost, error) {
	endpoint := fmt.Sprintf("%s%s/api/cost-analysis/%s/change-cost", c.baseURL, c.extensionPath, url.PathEscape(app.Name))
	headers := map[string]string{
		// Argo CD authenticates extension requests from the argocd.token cookie and ignores the
		// Authorization header, which only its own API accepts.
		"Cookie":                  "argocd.token=" + c.token,
		"Argocd-Application-Name": app.String(),
		"Argocd-Project-Name":     cmp.Or(project, "default"),
	}
	var out models.ChangeCost
	if err := c.doJSON(ctx, http.MethodPost, endpoint, headers, req, maxAPIRespBytes, &out); err != nil {
		return models.ChangeCost{}, err
	}
	return out, nil
}

func (c *ArgoCDClient) doJSON(ctx context.Context, method, endpoint string, extraHeaders map[string]string, body any, maxBytes int64, dst any) error {
	var bodyReader io.Reader = http.NoBody
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return fmt.Errorf("response exceeded %d bytes", maxBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, extractAPIError(raw))
	}
	if dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func extractAPIError(raw []byte) string {
	var msg struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(raw, &msg); err == nil {
		if m := cmp.Or(strings.TrimSpace(msg.Message), strings.TrimSpace(msg.Error)); m != "" {
			return truncateSnippet(m)
		}
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "empty error response"
	}
	return truncateSnippet(s)
}

func truncateSnippet(s string) string {
	if len(s) > maxErrSnippetBytes {
		return s[:maxErrSnippetBytes] + "…"
	}
	return s
}
