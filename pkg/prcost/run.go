package prcost

import (
	"context"
	"errors"
	"fmt"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// ArgoCD is the subset of ArgoCDClient used by Run.
type ArgoCD interface {
	GetApplication(ctx context.Context, app models.AppRef) (ApplicationInfo, error)
	GetManifests(ctx context.Context, app models.AppRef, revision string) ([]string, error)
	EstimateChange(ctx context.Context, app models.AppRef, project string, req models.ChangeRequest) (models.ChangeCost, error)
}

// GitHub is the subset of GitHubClient used by Run.
type GitHub interface {
	ListPRFiles(ctx context.Context, repo string, prNumber int) ([]string, error)
	MergeBase(ctx context.Context, repo, baseSHA, headSHA string) (string, error)
	FindComment(ctx context.Context, repo string, prNumber int) (int64, bool, error)
	UpsertComment(ctx context.Context, repo string, prNumber int, body string) (int64, error)
	HeadIsCurrent(ctx context.Context, repo string, prNumber int, sha string) (bool, error)
}

// Config configures one Action execution.
type Config struct {
	Event   PullRequestEvent
	Apps    []AppMapping
	Figures FiguresMode
	Logf    func(format string, args ...any)
}

// EstimateStatus is how much of a pull request's cost change could be priced.
type EstimateStatus string

const (
	// StatusComplete: every changed workload of every matched application was priced, or nothing changed.
	StatusComplete EstimateStatus = "complete"
	// StatusPartial: part of the change was priced and part was not; the monthly change covers only the priced part.
	StatusPartial EstimateStatus = "partial"
	// StatusNone: something changed, or an application failed, and none of it could be priced, so there is no monthly change.
	StatusNone EstimateStatus = "none"
	// StatusSkipped: the pull request was not estimated at all, as it comes from a fork or Dependabot.
	StatusSkipped EstimateStatus = "skipped"
)

// Result summarizes what Run did.
type Result struct {
	Skipped       bool
	Status        EstimateStatus
	AppsMatched   int
	AppsEstimated int
	MonthlyChange float64
	CommentID     int64
	CommentBody   string
}

// Run evaluates all matched applications on a pull request and posts or updates the cost comment.
// Per-application Argo CD or pricing errors are reported in the comment under "Not estimated"
// rather than failing the pull request check.
func Run(ctx context.Context, cfg Config, argocd ArgoCD, gh GitHub) (Result, error) {
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if reason := cfg.Event.SkipReason(); reason != "" {
		logf("Skipping pull request #%d %s (head %q)", cfg.Event.Number, reason, cfg.Event.HeadRepoFullName)
		return Result{Skipped: true, Status: StatusSkipped}, nil
	}

	files, err := gh.ListPRFiles(ctx, cfg.Event.RepoFullName, cfg.Event.Number)
	if err != nil {
		return Result{}, fmt.Errorf("list pull request files: %w", err)
	}
	matched := MatchApps(cfg.Apps, files)
	if len(matched) == 0 {
		// Only update if an earlier push had posted a cost comment; otherwise stay silent.
		_, found, err := gh.FindComment(ctx, cfg.Event.RepoFullName, cfg.Event.Number)
		if err != nil {
			return Result{}, fmt.Errorf("check existing comment: %w", err)
		}
		if !found {
			logf("No configured applications matched %d changed file(s); nothing to comment", len(files))
			return Result{Status: StatusComplete}, nil
		}
		body := RenderComment(CommentInput{
			BaseSHA: cfg.Event.BaseSHA,
			HeadSHA: cfg.Event.HeadSHA,
			Figures: cfg.Figures,
		})
		id, err := publish(ctx, cfg, gh, body, logf)
		if err != nil {
			return Result{}, fmt.Errorf("update pull request comment: %w", err)
		}
		return Result{Status: StatusComplete, CommentID: id, CommentBody: body}, nil
	}

	baseSHA, err := gh.MergeBase(ctx, cfg.Event.RepoFullName, cfg.Event.BaseSHA, cfg.Event.HeadSHA)
	if err != nil {
		return Result{}, fmt.Errorf("resolve pull request merge base: %w", err)
	}

	var estimates []AppEstimate
	var skipped []SkippedApp

	for _, app := range matched {
		est, skip := estimateApp(ctx, argocd, app, baseSHA, cfg.Event.HeadSHA, logf)
		if skip != nil {
			skipped = append(skipped, *skip)
			continue
		}
		estimates = append(estimates, est)
	}

	body := RenderComment(CommentInput{
		BaseSHA: baseSHA,
		HeadSHA: cfg.Event.HeadSHA,
		Figures: cfg.Figures,
		Apps:    estimates,
		Skipped: skipped,
	})
	id, err := publish(ctx, cfg, gh, body, logf)
	if err != nil {
		return Result{}, fmt.Errorf("post pull request comment: %w", err)
	}
	status, appsEstimated, totalChange := summarizeEstimates(estimates, len(skipped))
	return Result{
		Status:        status,
		AppsMatched:   len(matched),
		AppsEstimated: appsEstimated,
		MonthlyChange: totalChange,
		CommentID:     id,
		CommentBody:   body,
	}, nil
}

// publish posts or updates the cost comment, unless a newer commit was pushed to the pull request
// since this run started: the run for that commit owns the comment, and an older estimate posted after
// it would replace it. It returns 0 when it posts nothing. This narrows the race between runs; a
// concurrency group on the workflow, cancelling the older run, closes most of what is left.
func publish(ctx context.Context, cfg Config, gh GitHub, body string, logf func(string, ...any)) (int64, error) {
	current, err := gh.HeadIsCurrent(ctx, cfg.Event.RepoFullName, cfg.Event.Number, cfg.Event.HeadSHA)
	if err != nil {
		return 0, fmt.Errorf("read the pull request's head: %w", err)
	}
	if !current {
		logf("A newer commit than %s was pushed to pull request #%d; leaving the comment to its run", cfg.Event.HeadSHA, cfg.Event.Number)
		return 0, nil
	}
	return gh.UpsertComment(ctx, cfg.Event.RepoFullName, cfg.Event.Number, body)
}

// seeLog ends the reason for a failure whose error stays out of the comment: errors can carry the
// Argo CD URL, internal addresses or text from the manifests, and the Action log already has them.
const seeLog = " (the error is in the Action log)"

// parseFailureReason is the comment's reason for manifests that could not be parsed.
func parseFailureReason(err error) string {
	if errors.Is(err, errWorkloadRef) {
		return "has a Rollout that uses spec.workloadRef, which PR cost estimation does not support yet"
	}
	return "its rendered manifests could not be parsed" + seeLog
}

func estimateApp(ctx context.Context, argocd ArgoCD, app models.AppRef, baseSHA, headSHA string, logf func(string, ...any)) (AppEstimate, *SkippedApp) {
	info, err := argocd.GetApplication(ctx, app)
	if err != nil {
		logf("Skipping %s: failed to read Application: %v", app, err)
		return AppEstimate{}, &SkippedApp{App: app, Reason: "could not be read from Argo CD" + seeLog}
	}
	if info.MultiSource {
		return AppEstimate{}, &SkippedApp{App: app, Reason: "uses multiple sources, which PR cost estimation does not support yet"}
	}

	baseManifests, err := argocd.GetManifests(ctx, app, baseSHA)
	if err != nil {
		logf("Skipping %s: failed to render base manifests: %v", app, err)
		return AppEstimate{}, &SkippedApp{App: app, Reason: "its rendered manifests could not be read" + seeLog}
	}
	headManifests, err := argocd.GetManifests(ctx, app, headSHA)
	if err != nil {
		logf("Skipping %s: failed to render head manifests: %v", app, err)
		return AppEstimate{}, &SkippedApp{App: app, Reason: "its rendered manifests could not be read" + seeLog}
	}

	base, err := extractManifests(baseManifests, info.DestinationNamespace)
	if err != nil {
		logf("Skipping %s: failed to parse base manifests: %v", app, err)
		return AppEstimate{}, &SkippedApp{App: app, Reason: parseFailureReason(err)}
	}
	head, err := extractManifests(headManifests, info.DestinationNamespace)
	if err != nil {
		logf("Skipping %s: failed to parse head manifests: %v", app, err)
		return AppEstimate{}, &SkippedApp{App: app, Reason: parseFailureReason(err)}
	}

	// Workloads the API can't price are kept out of the request, so it prices nothing for them.
	baseWorkloads, headWorkloads, setAside := setAsideUnpriceable(base, head)
	cost, err := argocd.EstimateChange(ctx, app, info.Project, models.ChangeRequest{
		Base: baseWorkloads,
		Head: headWorkloads,
	})
	if err != nil {
		logf("Skipping %s: failed to estimate change cost: %v", app, err)
		return AppEstimate{}, &SkippedApp{App: app, Reason: "its cost change could not be estimated" + seeLog}
	}
	if cost.NotEstimated != "" {
		return AppEstimate{}, &SkippedApp{App: app, Reason: cost.NotEstimated}
	}
	// Listing them as skipped keeps the estimate partial, as a workload the server skipped does.
	cost.Skipped = append(cost.Skipped, setAside...)

	var budget *float64
	if raw, ok := info.Annotations[BudgetAnnotation]; ok {
		if amount, valid := ParseBudget(raw); valid {
			budget = &amount
		}
	}
	return AppEstimate{
		App: app, Cost: cost, Budget: budget,
		UnpricedChanges: changedUnpricedResources(base.unpriced, head.unpriced),
	}, nil
}

// summarizeEstimates returns how much of the change was priced, how many applications have an estimate,
// and their total monthly change. The status describes the change, not the applications: an application
// with no change adds no evidence either way, so only what changed decides it.
//   - complete: everything that changed was priced, or nothing changed.
//   - partial: at least one workload was priced and something else was not (an application that could not
//     be estimated, a workload or a resource such as a GPU that is not priced).
//   - none: something changed, or an application failed, and nothing was priced.
//
// With partial or none, appsEstimated counts the applications with a priced workload, and none has no
// total. With complete it also counts the applications whose known change is zero.
func summarizeEstimates(estimates []AppEstimate, skipped int) (status EstimateStatus, appsEstimated int, total float64) {
	complete := skipped == 0
	pricedApps, unchangedApps := 0, 0
	for _, a := range estimates {
		ev := evaluateApp(a)
		if !ev.complete {
			complete = false
		}
		switch {
		case ev.pricedCount > 0:
			pricedApps++
			total += a.Cost.MonthlyChange
		case len(a.Cost.Workloads) == 0 && len(a.Cost.Skipped) == 0 && len(a.UnpricedChanges) == 0:
			unchangedApps++
		}
	}
	switch {
	case complete:
		return StatusComplete, pricedApps + unchangedApps, total
	case pricedApps > 0:
		return StatusPartial, pricedApps, total
	default:
		return StatusNone, 0, 0
	}
}
