package prcost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

type fakeArgoCD struct {
	apps        map[models.AppRef]ApplicationInfo
	appErr      map[models.AppRef]error
	manifests   map[string][]string // key: app + "@" + rev
	manifestErr map[string]error    // key: app + "@" + rev
	costs       map[models.AppRef]models.ChangeCost
	estimateErr map[models.AppRef]error
	requests    map[models.AppRef]models.ChangeRequest // what EstimateChange was asked to price
	called      int
}

func (f *fakeArgoCD) GetApplication(_ context.Context, app models.AppRef) (ApplicationInfo, error) {
	f.called++
	if err := f.appErr[app]; err != nil {
		return ApplicationInfo{}, err
	}
	return f.apps[app], nil
}

func (f *fakeArgoCD) GetManifests(_ context.Context, app models.AppRef, revision string) ([]string, error) {
	key := app.String() + "@" + revision
	if err := f.manifestErr[key]; err != nil {
		return nil, err
	}
	return f.manifests[key], nil
}

func (f *fakeArgoCD) EstimateChange(_ context.Context, app models.AppRef, _ string, req models.ChangeRequest) (models.ChangeCost, error) {
	if f.requests == nil {
		f.requests = map[models.AppRef]models.ChangeRequest{}
	}
	f.requests[app] = req
	if err := f.estimateErr[app]; err != nil {
		return models.ChangeCost{}, err
	}
	return f.costs[app], nil
}

type fakeGitHub struct {
	files        []string
	mergeBaseSHA string
	existingID   int64
	upsertedBody string
	upsertCount  int
	// liveHead is the pull request's head on GitHub when the comment is posted; empty means the
	// event's own head.
	liveHead string
}

func (f *fakeGitHub) HeadIsCurrent(_ context.Context, _ string, _ int, sha string) (bool, error) {
	return f.liveHead == "" || f.liveHead == sha, nil
}

func (f *fakeGitHub) ListPRFiles(_ context.Context, _ string, _ int) ([]string, error) {
	return f.files, nil
}

func (f *fakeGitHub) MergeBase(_ context.Context, _, baseSHA, _ string) (string, error) {
	if f.mergeBaseSHA != "" {
		return f.mergeBaseSHA, nil
	}
	return baseSHA, nil
}

func (f *fakeGitHub) FindComment(_ context.Context, _ string, _ int) (int64, bool, error) {
	return f.existingID, f.existingID > 0, nil
}

func (f *fakeGitHub) UpsertComment(_ context.Context, _ string, _ int, body string) (int64, error) {
	f.upsertCount++
	f.upsertedBody = body
	if f.existingID > 0 {
		return f.existingID, nil
	}
	return 101, nil
}

func TestRun_SkipsForkPRs(t *testing.T) {
	t.Parallel()

	argo := &fakeArgoCD{}
	gh := &fakeGitHub{files: []string{"apps/checkout/deploy.yaml"}}
	res, err := Run(context.Background(), Config{
		Event: PullRequestEvent{
			RepoFullName:     "acme/gitops",
			Number:           7,
			BaseSHA:          "aaaaaaa",
			HeadSHA:          "bbbbbbb",
			BaseRepoFullName: "acme/gitops",
			HeadRepoFullName: "external/gitops",
		},
		Apps: []AppMapping{{App: models.AppRef{Namespace: "shop", Name: "checkout"}, Patterns: []string{"apps/checkout/**"}}},
	}, argo, gh)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.Equal(t, StatusSkipped, res.Status)
	assert.Zero(t, argo.called)
	assert.Zero(t, gh.upsertCount)
}

func TestRun_SkipsDependabotPRs(t *testing.T) {
	t.Parallel()

	argo := &fakeArgoCD{}
	gh := &fakeGitHub{files: []string{"apps/checkout/deploy.yaml"}}
	res, err := Run(context.Background(), Config{
		Event: PullRequestEvent{
			RepoFullName:     "acme/gitops",
			Number:           8,
			BaseSHA:          "aaaaaaa",
			HeadSHA:          "bbbbbbb",
			BaseRepoFullName: "acme/gitops",
			HeadRepoFullName: "acme/gitops",
			AuthorLogin:      "dependabot[bot]",
		},
		Apps: []AppMapping{{App: models.AppRef{Namespace: "shop", Name: "checkout"}, Patterns: []string{"apps/checkout/**"}}},
	}, argo, gh)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.Equal(t, StatusSkipped, res.Status)
	assert.Zero(t, argo.called)
	assert.Zero(t, gh.upsertCount)
}

func TestRun_NoMatchedApps(t *testing.T) {
	t.Parallel()

	event := PullRequestEvent{
		RepoFullName: "acme/gitops", Number: 8, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
		BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
	}
	apps := []AppMapping{{App: models.AppRef{Namespace: "shop", Name: "checkout"}, Patterns: []string{"apps/checkout/**"}}}

	// No prior comment -> stays silent.
	ghSilent := &fakeGitHub{files: []string{"README.md"}}
	res, err := Run(context.Background(), Config{Event: event, Apps: apps, Figures: FiguresFull}, &fakeArgoCD{}, ghSilent)
	require.NoError(t, err)
	assert.Zero(t, ghSilent.upsertCount)
	assert.Zero(t, res.CommentID)

	// Prior comment exists -> updates it to "No change".
	ghExisting := &fakeGitHub{files: []string{"README.md"}, existingID: 55}
	res, err = Run(context.Background(), Config{Event: event, Apps: apps, Figures: FiguresFull}, &fakeArgoCD{}, ghExisting)
	require.NoError(t, err)
	assert.Equal(t, 1, ghExisting.upsertCount)
	assert.Equal(t, int64(55), res.CommentID)
	assert.Equal(t, StatusComplete, res.Status)
	assert.Contains(t, ghExisting.upsertedBody, "No change to CPU or memory requests or replicas")
}

func TestRun_MixedEstimatedRemoteAndFailedApps(t *testing.T) {
	t.Parallel()

	checkout := models.AppRef{Namespace: "shop", Name: "checkout"}
	remote := models.AppRef{Namespace: "eu", Name: "web"}
	multi := models.AppRef{Namespace: "shop", Name: "multi"}
	broken := models.AppRef{Namespace: "shop", Name: "legacy"}

	argo := &fakeArgoCD{
		apps: map[models.AppRef]ApplicationInfo{
			checkout: {Project: "commerce", DestinationNamespace: "shop", Annotations: map[string]string{BudgetAnnotation: "450"}},
			remote:   {Project: "commerce"},
			multi:    {Project: "commerce", MultiSource: true},
		},
		appErr: map[models.AppRef]error{
			broken: errors.New("HTTP 404: app not found"),
		},
		manifests: map[string][]string{
			// The merge base and the base branch's tip render differently: the estimate must use the
			// merge base, or changes merged to the base branch since the PR branched would be counted.
			"shop:checkout@aaaaaaa": {`{"kind":"Deployment","metadata":{"name":"api","namespace":"shop"},"spec":{"replicas":9,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m","memory":"512Mi"}}}]}}}}`},
			"shop:checkout@1234567": {`{"kind":"Deployment","metadata":{"name":"api","namespace":"shop"},"spec":{"replicas":2,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m","memory":"512Mi"}}}]}}}}`},
			"shop:checkout@bbbbbbb": {`{"kind":"Deployment","metadata":{"name":"api","namespace":"shop"},"spec":{"replicas":4,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m","memory":"512Mi"}}}]}}}}`},
		},
		costs: map[models.AppRef]models.ChangeCost{
			checkout: {
				Scope:          models.ScopeApplication,
				CurrentMonthly: new(400.0),
				CloudMonthly:   new(0.0),
				MonthlyChange:  80.0,
				Workloads: []models.WorkloadChange{{
					Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, Basis: models.BasisMeasured,
					Before: &models.WorkloadState{Pods: new(2.0)}, After: &models.WorkloadState{Pods: new(4.0)},
					MonthlyChange: new(80.0),
				}},
			},
			remote: {
				NotEstimated: "deploys to another cluster, which this service does not measure",
			},
		},
	}
	gh := &fakeGitHub{files: []string{"apps/all/values.yaml"}, mergeBaseSHA: "1234567"}

	res, err := Run(context.Background(), Config{
		Event: PullRequestEvent{
			RepoFullName: "acme/gitops", Number: 9, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
			BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
		},
		Apps: []AppMapping{
			{App: checkout, Patterns: []string{"apps/**"}},
			{App: remote, Patterns: []string{"apps/**"}},
			{App: multi, Patterns: []string{"apps/**"}},
			{App: broken, Patterns: []string{"apps/**"}},
		},
		Figures: FiguresFull,
	}, argo, gh)
	require.NoError(t, err)
	assert.Equal(t, 4, res.AppsMatched)
	assert.Equal(t, 1, res.AppsEstimated)
	assert.InDelta(t, 80.0, res.MonthlyChange, 1e-9)
	assert.Equal(t, StatusPartial, res.Status, "three of the four apps could not be estimated")
	assert.Equal(t, int64(101), res.CommentID)
	assert.Contains(t, gh.upsertedBody, "| `shop:checkout` | $400.00 | $480.00 | **+$80.00** | Over budget (107% of $450.00) |")
	assert.Contains(t, gh.upsertedBody, "`1234567` (base) and `bbbbbbb` (this PR)")
	req := argo.requests[checkout]
	require.Len(t, req.Base, 1)
	require.NotNil(t, req.Base[0].Replicas)
	assert.Equal(t, 2, *req.Base[0].Replicas, "base is rendered at the merge base, not the base branch's tip")
	require.Len(t, req.Head, 1)
	require.NotNil(t, req.Head[0].Replicas)
	assert.Equal(t, 4, *req.Head[0].Replicas)
	assert.Contains(t, gh.upsertedBody, "- `eu:web` deploys to another cluster, which this service does not measure.")
	assert.Contains(t, gh.upsertedBody, "- `shop:multi` uses multiple sources, which PR cost estimation does not support yet.")
	assert.Contains(t, gh.upsertedBody, "- `shop:legacy` could not be read from Argo CD (the error is in the Action log).")
}

func TestRun_NotesAGPUChangeThatIsNotPriced(t *testing.T) {
	t.Parallel()

	checkout := models.AppRef{Namespace: "shop", Name: "checkout"}
	deployment := func(gpus int) string {
		return fmt.Sprintf(`{"kind":"Deployment","metadata":{"name":"api"},"spec":{"replicas":2,"template":{"spec":{"containers":[`+
			`{"name":"api","resources":{"requests":{"cpu":"1","memory":"1Gi"},"limits":{"nvidia.com/gpu":%d}}}]}}}}`, gpus)
	}
	argo := &fakeArgoCD{
		apps: map[models.AppRef]ApplicationInfo{checkout: {Project: "commerce", DestinationNamespace: "shop"}},
		manifests: map[string][]string{
			"shop:checkout@aaaaaaa": {deployment(1)},
			"shop:checkout@bbbbbbb": {deployment(2)},
		},
		// The server compares CPU, memory and replicas only, so it finds no change.
		costs: map[models.AppRef]models.ChangeCost{checkout: {Scope: models.ScopeApplication}},
	}
	gh := &fakeGitHub{files: []string{"apps/checkout/values.yaml"}}

	res, err := Run(context.Background(), Config{
		Event: PullRequestEvent{
			RepoFullName: "acme/gitops", Number: 9, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
			BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
		},
		Apps:    []AppMapping{{App: checkout, Patterns: []string{"apps/**"}}},
		Figures: FiguresFull,
	}, argo, gh)
	require.NoError(t, err)
	assert.Contains(t, gh.upsertedBody, "No change to CPU or memory requests or replicas.\n")
	assert.NotContains(t, gh.upsertedBody, "no change in cost is expected")
	assert.Equal(t, StatusNone, res.Status)
	assert.Contains(t, gh.upsertedBody, "This PR also changes `nvidia.com/gpu` in `shop:checkout`, which is not priced.")
}

// A workload that holds a GPU and only changes its replicas changes how many GPUs it uses, which is
// not priced, so the estimate is partial.
func TestRun_ScalingAGPUWorkloadIsPartial(t *testing.T) {
	t.Parallel()

	checkout := models.AppRef{Namespace: "shop", Name: "checkout"}
	deployment := func(replicas int, limits string) string {
		return fmt.Sprintf(`{"kind":"Deployment","metadata":{"name":"api"},"spec":{"replicas":%d,"template":{"spec":{"containers":[`+
			`{"name":"api","resources":{"requests":{"cpu":"1","memory":"1Gi"},"limits":%s}}]}}}}`, replicas, limits)
	}
	scaled := models.WorkloadChange{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged}
	pricedScale := scaled
	pricedScale.MonthlyChange = new(80.0)

	tests := []struct {
		name       string
		limits     string
		change     models.WorkloadChange
		monthly    float64
		wantStatus EstimateStatus
		wantNote   bool
	}{
		{name: "GPU workload, scale priced", limits: `{"nvidia.com/gpu":1}`, change: pricedScale, monthly: 80, wantStatus: StatusPartial, wantNote: true},
		{name: "GPU workload, nothing priced", limits: `{"nvidia.com/gpu":1}`, change: scaled, wantStatus: StatusNone, wantNote: true},
		{name: "no GPU", limits: `{}`, change: pricedScale, monthly: 80, wantStatus: StatusComplete},
		{name: "ephemeral storage, no GPU", limits: `{"ephemeral-storage":"1Gi"}`, change: pricedScale, monthly: 80, wantStatus: StatusComplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			argo := &fakeArgoCD{
				apps: map[models.AppRef]ApplicationInfo{checkout: {Project: "commerce", DestinationNamespace: "shop"}},
				manifests: map[string][]string{
					"shop:checkout@aaaaaaa": {deployment(2, tt.limits)},
					"shop:checkout@bbbbbbb": {deployment(4, tt.limits)},
				},
				costs: map[models.AppRef]models.ChangeCost{checkout: {
					Scope: models.ScopeApplication, MonthlyChange: tt.monthly,
					Workloads: []models.WorkloadChange{tt.change},
				}},
			}
			gh := &fakeGitHub{files: []string{"apps/checkout/values.yaml"}}

			res, err := Run(context.Background(), Config{
				Event: PullRequestEvent{
					RepoFullName: "acme/gitops", Number: 9, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
					BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
				},
				Apps:    []AppMapping{{App: checkout, Patterns: []string{"apps/**"}}},
				Figures: FiguresFull,
			}, argo, gh)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, res.Status)
			note := "This PR also changes `nvidia.com/gpu` in `shop:checkout`, which is not priced."
			if tt.wantNote {
				assert.Contains(t, gh.upsertedBody, note)
			} else {
				assert.NotContains(t, gh.upsertedBody, note)
			}
		})
	}
}

func TestSummarizeEstimates(t *testing.T) {
	t.Parallel()

	app := models.AppRef{Namespace: "shop", Name: "checkout"}
	priced := func(change float64) models.WorkloadChange {
		return models.WorkloadChange{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, MonthlyChange: new(change)}
	}
	unpriced := models.WorkloadChange{Kind: "Deployment", Name: "worker", Change: models.WorkloadChanged}

	tests := []struct {
		name          string
		estimates     []AppEstimate
		skipped       int
		wantStatus    EstimateStatus
		wantEstimated int
		wantTotal     float64
	}{
		{name: "nothing changed", estimates: []AppEstimate{{App: app}}, wantStatus: StatusComplete, wantEstimated: 1},
		{
			name:       "every workload priced",
			estimates:  []AppEstimate{{App: app, Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80)}}}},
			wantStatus: StatusComplete, wantEstimated: 1, wantTotal: 80,
		},
		{
			name:       "another application could not be estimated",
			estimates:  []AppEstimate{{App: app, Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80)}}}},
			skipped:    1,
			wantStatus: StatusPartial, wantEstimated: 1, wantTotal: 80,
		},
		{
			name:       "some workloads of an application priced",
			estimates:  []AppEstimate{{App: app, Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80), unpriced}}}},
			wantStatus: StatusPartial, wantEstimated: 1, wantTotal: 80,
		},
		{
			name:       "no workload priced",
			estimates:  []AppEstimate{{App: app, Cost: models.ChangeCost{Workloads: []models.WorkloadChange{unpriced}}}},
			wantStatus: StatusNone,
		},
		{name: "every application skipped", skipped: 2, wantStatus: StatusNone},
		{
			name:       "only an unpriced resource changed",
			estimates:  []AppEstimate{{App: app, UnpricedChanges: []string{"nvidia.com/gpu"}}},
			wantStatus: StatusNone,
		},
		{
			name: "an unpriced resource changed beside priced workloads",
			estimates: []AppEstimate{{
				App: app, UnpricedChanges: []string{"nvidia.com/gpu"},
				Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80)}},
			}},
			wantStatus: StatusPartial, wantEstimated: 1, wantTotal: 80,
		},
		// An application with no change adds no evidence: it neither prices anything nor leaves anything
		// unpriced, so the status is what the other applications alone would give.
		{
			name:       "an unchanged application beside a priced one",
			estimates:  []AppEstimate{{App: app}, {App: app, Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80)}}}},
			wantStatus: StatusComplete, wantEstimated: 2, wantTotal: 80,
		},
		{
			name:       "an unchanged application beside one that could not be estimated",
			estimates:  []AppEstimate{{App: app}},
			skipped:    1,
			wantStatus: StatusNone,
		},
		{
			name:       "an unchanged application beside a priced one and one that could not be estimated",
			estimates:  []AppEstimate{{App: app}, {App: app, Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80)}}}},
			skipped:    1,
			wantStatus: StatusPartial, wantEstimated: 1, wantTotal: 80,
		},
		{
			name:       "an unchanged application beside one whose changed workloads were not priced",
			estimates:  []AppEstimate{{App: app}, {App: app, Cost: models.ChangeCost{Workloads: []models.WorkloadChange{unpriced}}}},
			wantStatus: StatusNone,
		},
		{
			name:       "an unchanged application beside one whose only change is an unpriced resource",
			estimates:  []AppEstimate{{App: app}, {App: app, UnpricedChanges: []string{"nvidia.com/gpu"}}},
			wantStatus: StatusNone,
		},
		{
			name: "an application whose only change is an unpriced resource beside a priced one",
			estimates: []AppEstimate{
				{App: app, UnpricedChanges: []string{"nvidia.com/gpu"}},
				{App: app, Cost: models.ChangeCost{MonthlyChange: 80, Workloads: []models.WorkloadChange{priced(80)}}},
			},
			wantStatus: StatusPartial, wantEstimated: 1, wantTotal: 80,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status, estimated, total := summarizeEstimates(tt.estimates, tt.skipped)
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantEstimated, estimated)
			assert.InDelta(t, tt.wantTotal, total, 1e-9)
		})
	}
}

func TestRun_FailureReasonsKeepErrorsInTheLog(t *testing.T) {
	t.Parallel()

	unread := models.AppRef{Namespace: "shop", Name: "unread"}
	unrendered := models.AppRef{Namespace: "shop", Name: "unrendered"}
	unpriced := models.AppRef{Namespace: "shop", Name: "unpriced"}
	rollout := models.AppRef{Namespace: "shop", Name: "rollout"}
	const internalURL = "https://argocd.internal.example:8443"
	transportErr := func(path string) error {
		return fmt.Errorf("Get %q: dial tcp 10.0.0.7:8443: connect: connection refused", internalURL+path)
	}
	workloadRef := `{"apiVersion":"argoproj.io/v1alpha1","kind":"Rollout","metadata":{"name":"[x](https://example.com)"},
		"spec":{"workloadRef":{"apiVersion":"apps/v1","kind":"Deployment","name":"web"}}}`

	argo := &fakeArgoCD{
		apps: map[models.AppRef]ApplicationInfo{
			unrendered: {Project: "commerce", DestinationNamespace: "shop"},
			unpriced:   {Project: "commerce", DestinationNamespace: "shop"},
			rollout:    {Project: "commerce", DestinationNamespace: "shop"},
		},
		appErr:      map[models.AppRef]error{unread: transportErr("/api/v1/applications/unread")},
		manifestErr: map[string]error{"shop:unrendered@aaaaaaa": transportErr("/api/v1/applications/unrendered/manifests")},
		manifests: map[string][]string{
			"shop:rollout@aaaaaaa": {workloadRef},
			"shop:rollout@bbbbbbb": {workloadRef},
		},
		estimateErr: map[models.AppRef]error{unpriced: transportErr("/extensions/cost-intel/api/cost-analysis/unpriced/change-cost")},
	}
	gh := &fakeGitHub{files: []string{"apps/values.yaml"}}
	var logs strings.Builder
	_, err := Run(context.Background(), Config{
		Event: PullRequestEvent{
			RepoFullName: "acme/gitops", Number: 10, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
			BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
		},
		Apps: []AppMapping{
			{App: unread, Patterns: []string{"apps/**"}},
			{App: unrendered, Patterns: []string{"apps/**"}},
			{App: unpriced, Patterns: []string{"apps/**"}},
			{App: rollout, Patterns: []string{"apps/**"}},
		},
		Figures: FiguresFull,
		Logf:    func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) },
	}, argo, gh)
	require.NoError(t, err)

	assert.NotContains(t, gh.upsertedBody, "argocd.internal.example")
	assert.NotContains(t, gh.upsertedBody, "10.0.0.7")
	assert.NotContains(t, gh.upsertedBody, "https://example.com")
	assert.Contains(t, gh.upsertedBody, "- `shop:unread` could not be read from Argo CD (the error is in the Action log).")
	assert.Contains(t, gh.upsertedBody, "- `shop:unrendered` its rendered manifests could not be read (the error is in the Action log).")
	assert.Contains(t, gh.upsertedBody, "- `shop:unpriced` its cost change could not be estimated (the error is in the Action log).")
	assert.Contains(t, gh.upsertedBody, "- `shop:rollout` has a Rollout that uses spec.workloadRef, which PR cost estimation does not support yet.")

	// The full errors stay in the Action log for whoever runs the workflow.
	assert.Contains(t, logs.String(), internalURL+"/api/v1/applications/unread")
	assert.Contains(t, logs.String(), internalURL+"/api/v1/applications/unrendered/manifests")
	assert.Contains(t, logs.String(), internalURL+"/extensions/cost-intel/api/cost-analysis/unpriced/change-cost")
}

func TestRun_PostsNothingWhenANewerCommitWasPushed(t *testing.T) {
	t.Parallel()

	checkout := models.AppRef{Namespace: "shop", Name: "checkout"}
	event := PullRequestEvent{
		RepoFullName: "acme/gitops", Number: 9, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
		BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
	}
	apps := []AppMapping{{App: checkout, Patterns: []string{"apps/**"}}}
	argo := &fakeArgoCD{
		apps: map[models.AppRef]ApplicationInfo{checkout: {Project: "commerce", DestinationNamespace: "shop"}},
		manifests: map[string][]string{
			"shop:checkout@aaaaaaa": {`{"kind":"Deployment","metadata":{"name":"api","namespace":"shop"},"spec":{"replicas":2,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m"}}}]}}}}`},
			"shop:checkout@bbbbbbb": {`{"kind":"Deployment","metadata":{"name":"api","namespace":"shop"},"spec":{"replicas":4,"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":"500m"}}}]}}}}`},
		},
		costs: map[models.AppRef]models.ChangeCost{checkout: {
			Scope: models.ScopeApplication, CurrentMonthly: new(400.0), MonthlyChange: 80,
			Workloads: []models.WorkloadChange{{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, Basis: models.BasisMeasured, MonthlyChange: new(80.0)}},
		}},
	}

	// The run for the newer commit owns the comment, so this one leaves it alone.
	gh := &fakeGitHub{files: []string{"apps/checkout/deploy.yaml"}, liveHead: "ccccccc"}
	res, err := Run(context.Background(), Config{Event: event, Apps: apps, Figures: FiguresFull}, argo, gh)
	require.NoError(t, err)
	assert.Zero(t, gh.upsertCount)
	assert.Zero(t, res.CommentID)
	assert.Equal(t, StatusComplete, res.Status, "the outputs still describe this commit's estimate")
	assert.InDelta(t, 80.0, res.MonthlyChange, 1e-9)

	// Nor does it replace an earlier comment with "no change" when its own commit matched nothing.
	ghNoMatch := &fakeGitHub{files: []string{"README.md"}, existingID: 55, liveHead: "ccccccc"}
	res, err = Run(context.Background(), Config{Event: event, Apps: apps, Figures: FiguresFull}, argo, ghNoMatch)
	require.NoError(t, err)
	assert.Zero(t, ghNoMatch.upsertCount)
	assert.Zero(t, res.CommentID)
}

// Workloads the change-cost API can't price are never sent to it. A hook Job with only a generated name
// has no name to match base and head by, and a pod-level request is the pod's request whatever its
// containers ask for, which the API's per-container requests can't carry. When one of them differs
// between base and head, it is listed as not priced and the estimate is never complete.
func TestRun_SetsAsideWorkloadsTheAPICannotPrice(t *testing.T) {
	t.Parallel()

	job := func(generateName, cpu string) string {
		return fmt.Sprintf(`{"kind":"Job","metadata":{"generateName":%q},"spec":{"template":{"spec":{"containers":[`+
			`{"name":"migrate","resources":{"requests":{"cpu":%q,"memory":"1Gi"}}}]}}}}`, generateName, cpu)
	}
	gpuJob := func(gpus int) string {
		return fmt.Sprintf(`{"kind":"Job","metadata":{"generateName":"db-migrate-"},"spec":{"template":{"spec":{"containers":[`+
			`{"name":"migrate","resources":{"requests":{"cpu":"1"},"limits":{"nvidia.com/gpu":%d}}}]}}}}`, gpus)
	}
	web := func(replicas int) string {
		return fmt.Sprintf(`{"kind":"Deployment","metadata":{"name":"web"},"spec":{"replicas":%d,"template":{"spec":{"containers":[`+
			`{"name":"web","resources":{"requests":{"cpu":"1","memory":"1Gi"}}}]}}}}`, replicas)
	}
	pricedWeb := models.ChangeCost{
		Scope: models.ScopeApplication, CurrentMonthly: new(100.0), MonthlyChange: 40,
		Workloads: []models.WorkloadChange{{Kind: "Deployment", Name: "web", Change: models.WorkloadChanged, MonthlyChange: new(40.0)}},
	}
	deployment := func(podResources, containerCPU string) string {
		pod := ""
		if podResources != "" {
			pod = `,"resources":` + podResources
		}
		return fmt.Sprintf(`{"kind":"Deployment","metadata":{"name":"api"},"spec":{"replicas":2,"template":{"spec":{"containers":[`+
			`{"name":"api","resources":{"requests":{"cpu":%q,"memory":"1Gi"}}}]%s}}}}`, containerCPU, pod)
	}
	cronJob := func(podCPU string) string {
		return fmt.Sprintf(`{"kind":"CronJob","metadata":{"name":"report"},"spec":{"jobTemplate":{"spec":{"template":{"spec":{`+
			`"containers":[{"name":"report","resources":{"requests":{"cpu":"1"}}}],"resources":{"requests":{"cpu":%q}}}}}}}}`, podCPU)
	}
	const (
		jobRow = "| Job `db-migrate-` | Skipped: `has only a generated name, so its base and head can't be matched` | Not priced |"
		podRow = "| Deployment `api` | Skipped: `sets pod-level resources, which are not priced yet` | Not priced |"
	)

	tests := []struct {
		name       string
		base, head []string
		cost       *models.ChangeCost // what the API answers for the workloads sent; none when nil
		wantRow    string             // empty when the estimate stays complete
		wantStatus EstimateStatus     // StatusNone when nothing else was priced, StatusPartial beside a priced change
	}{
		{name: "generated-name Job changed", base: []string{job("db-migrate-", "1")}, head: []string{job("db-migrate-", "2")}, wantRow: jobRow, wantStatus: StatusNone},
		{name: "generated-name Job added", head: []string{job("db-migrate-", "1")}, wantRow: jobRow, wantStatus: StatusNone},
		{name: "generated-name Job removed", base: []string{job("db-migrate-", "1")}, wantRow: jobRow, wantStatus: StatusNone},
		{
			name: "second generated-name Job with the same prefix",
			base: []string{job("db-migrate-", "1")}, head: []string{job("db-migrate-", "1"), job("db-migrate-", "1")}, wantRow: jobRow, wantStatus: StatusNone,
		},
		{name: "generated-name Job unchanged", base: []string{job("db-migrate-", "1")}, head: []string{job("db-migrate-", "1")}},
		{
			name: "only the pod-level request changes",
			base: []string{deployment(`{"requests":{"cpu":"2"}}`, "1")}, head: []string{deployment(`{"requests":{"cpu":"4"}}`, "1")}, wantRow: podRow, wantStatus: StatusNone,
		},
		{
			name: "a container request changes under a pod-level request",
			base: []string{deployment(`{"requests":{"cpu":"4"}}`, "1")}, head: []string{deployment(`{"requests":{"cpu":"4"}}`, "2")}, wantRow: podRow, wantStatus: StatusNone,
		},
		{
			name: "pod-level request added",
			base: []string{deployment("", "1")}, head: []string{deployment(`{"requests":{"cpu":"4"}}`, "1")}, wantRow: podRow, wantStatus: StatusNone,
		},
		{
			name: "pod-level limit only, then the same request",
			base: []string{deployment(`{"limits":{"cpu":"4"}}`, "1")}, head: []string{deployment(`{"requests":{"cpu":"4"},"limits":{"cpu":"4"}}`, "1")},
		},
		{
			name: "pod-level request unchanged",
			base: []string{deployment(`{"requests":{"cpu":"4"}}`, "1")}, head: []string{deployment(`{"requests":{"cpu":"4"}}`, "1")},
		},
		{
			name: "CronJob pod-level request changes",
			base: []string{cronJob("1")}, head: []string{cronJob("2")},
			wantRow:    "| CronJob `report` | Skipped: `sets pod-level resources, which are not priced yet` | Not priced |",
			wantStatus: StatusNone,
		},
		{
			name: "GPU limit changes on a generated-name Job",
			base: []string{gpuJob(1)}, head: []string{gpuJob(2)}, wantRow: jobRow, wantStatus: StatusNone,
		},
		{
			name: "a priced change beside a set-aside one",
			base: []string{web(2), deployment(`{"requests":{"cpu":"2"}}`, "1")}, head: []string{web(3), deployment(`{"requests":{"cpu":"4"}}`, "1")},
			cost: &pricedWeb, wantRow: podRow, wantStatus: StatusPartial,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkout := models.AppRef{Namespace: "shop", Name: "checkout"}
			argo := &fakeArgoCD{
				apps: map[models.AppRef]ApplicationInfo{checkout: {Project: "commerce", DestinationNamespace: "shop"}},
				manifests: map[string][]string{
					"shop:checkout@aaaaaaa": tt.base,
					"shop:checkout@bbbbbbb": tt.head,
				},
				costs: map[models.AppRef]models.ChangeCost{checkout: {Scope: models.ScopeApplication}},
			}
			if tt.cost != nil {
				argo.costs[checkout] = *tt.cost
			}
			gh := &fakeGitHub{files: []string{"apps/checkout/values.yaml"}}

			res, err := Run(context.Background(), Config{
				Event: PullRequestEvent{
					RepoFullName: "acme/gitops", Number: 9, BaseSHA: "aaaaaaa", HeadSHA: "bbbbbbb",
					BaseRepoFullName: "acme/gitops", HeadRepoFullName: "acme/gitops",
				},
				Apps:    []AppMapping{{App: checkout, Patterns: []string{"apps/**"}}},
				Figures: FiguresFull,
			}, argo, gh)
			require.NoError(t, err)

			req := argo.requests[checkout]
			for _, w := range slices.Concat(req.Base, req.Head) {
				assert.Equal(t, "web", w.Name, "nothing the API can't price is sent")
			}
			if tt.wantRow == "" {
				assert.Equal(t, StatusComplete, res.Status)
				assert.NotContains(t, gh.upsertedBody, "Skipped:")
				return
			}
			assert.Equal(t, tt.wantStatus, res.Status)
			assert.Contains(t, gh.upsertedBody, tt.wantRow)
			if tt.cost != nil {
				require.Len(t, req.Head, 1, "the priced workload is still sent")
				assert.Contains(t, gh.upsertedBody, "| `shop:checkout` | $100.00 | — |", "a partial change projects no total after the PR")
			}
			assert.NotContains(t, gh.upsertedBody, "No change to CPU or memory requests or replicas.")
		})
	}
}
