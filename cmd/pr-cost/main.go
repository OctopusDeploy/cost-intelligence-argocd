// Command pr-cost is the GitHub Action entrypoint that renders a pull request's base and head
// manifests through Argo CD, prices the change with Cost Intelligence, and posts or updates the
// pull request cost comment.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/prcost"
)

func main() {
	if err := execute(context.Background()); err != nil {
		log.Fatalf("pr-cost: %v", err)
	}
}

func execute(ctx context.Context) error {
	eventPath := os.Getenv("GITHUB_EVENT_PATH")
	if eventPath == "" {
		return errors.New("GITHUB_EVENT_PATH is not set")
	}
	event, err := prcost.ParsePullRequestEvent(eventPath)
	if err != nil {
		return err
	}
	// Check for fork and Dependabot pull requests before requiring secrets: GitHub withholds
	// repository secrets from both, so argocd-token is empty there.
	if reason := event.SkipReason(); reason != "" {
		log.Printf("Skipping pull request #%d %s (head %q)", event.Number, reason, event.HeadRepoFullName) //nolint:gosec // reason is one of SkipReason's fixed strings; the repository name is quoted
		return finish(os.Getenv("GITHUB_OUTPUT"), prcost.Result{Skipped: true, Status: prcost.StatusSkipped}, failOnNever)
	}

	argocdURL := envInput("argocd-url")
	argocdToken := envInput("argocd-token")
	appsRaw := envInput("apps")
	githubToken := cmp.Or(envInput("github-token"), os.Getenv("GITHUB_TOKEN"))

	if argocdURL == "" {
		return errors.New("missing required input: argocd-url")
	}
	if argocdToken == "" {
		return errors.New("missing required input: argocd-token")
	}
	if githubToken == "" {
		return errors.New("missing required input: github-token")
	}

	failOn, err := parseFailOn(envInput("fail-on"))
	if err != nil {
		return err
	}
	figures, err := parseFiguresMode(envInput("figures"))
	if err != nil {
		return err
	}
	insecure, err := parseBoolInput("insecure", envInput("insecure"))
	if err != nil {
		return err
	}
	apps, err := prcost.ParseApps(appsRaw, envInput("argocd-namespace"))
	if err != nil {
		return fmt.Errorf("invalid apps input: %w", err)
	}

	argo := prcost.NewArgoCDClient(argocdURL, argocdToken, envInput("extension-path"), insecure)
	gh := prcost.NewGitHubClient(os.Getenv("GITHUB_API_URL"), githubToken, envInput("comment-author"))
	gh.Logf = log.Printf

	res, err := prcost.Run(ctx, prcost.Config{
		Event:   event,
		Apps:    apps,
		Figures: figures,
		Logf:    log.Printf,
	}, argo, gh)
	if err != nil {
		return err
	}
	return finish(os.Getenv("GITHUB_OUTPUT"), res, failOn)
}

// failOn is how little of a pull request's change must be priced before the step fails. The comment and
// the outputs are written either way, so a later step can still read them.
type failOn string

const (
	// failOnNever never fails the step because of the estimate (the default).
	failOnNever failOn = "never"
	// failOnNone fails when nothing could be priced.
	failOnNone failOn = "none"
	// failOnPartial fails when any of the change could not be priced, which includes nothing priced.
	failOnPartial failOn = "partial"
)

func parseFailOn(raw string) (failOn, error) {
	switch v := failOn(strings.ToLower(strings.TrimSpace(raw))); v {
	case "", failOnNever:
		return failOnNever, nil
	case failOnNone, failOnPartial:
		return v, nil
	default:
		return "", fmt.Errorf("invalid fail-on input %q: expected \"never\", \"none\" or \"partial\"", raw)
	}
}

// finish writes the outputs, then fails the step if the estimate is as bad as fail-on allows or worse. A
// skipped pull request (a fork or Dependabot, which has no token to estimate with) never fails, and neither
// does a run that posted no comment because a newer commit was pushed: that commit's run owns the result.
func finish(outputPath string, res prcost.Result, threshold failOn) error {
	if err := writeOutputs(outputPath, res); err != nil {
		return err
	}
	if res.CommentID == 0 {
		return nil
	}
	switch {
	case threshold == failOnNone && res.Status == prcost.StatusNone,
		threshold == failOnPartial && (res.Status == prcost.StatusNone || res.Status == prcost.StatusPartial):
		return fmt.Errorf("estimate-status is %s, which fail-on %s does not allow (see the pull request comment for what could not be priced)", res.Status, threshold)
	}
	return nil
}

// envInput reads a GitHub Action input from the environment. Docker container actions preserve
// hyphens in INPUT_<NAME> (e.g. INPUT_ARGOCD-URL), while local runs often use underscores.
func envInput(name string) string {
	upper := strings.ToUpper(name)
	if v := strings.TrimSpace(os.Getenv("INPUT_" + upper)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("INPUT_" + strings.ReplaceAll(upper, "-", "_")))
}

func parseFiguresMode(raw string) (prcost.FiguresMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(prcost.FiguresFull):
		return prcost.FiguresFull, nil
	case string(prcost.FiguresChangeOnly):
		return prcost.FiguresChangeOnly, nil
	default:
		return "", fmt.Errorf("invalid figures input %q: expected \"full\" or \"change-only\"", raw)
	}
}

func parseBoolInput(name, raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s input %q: %w", name, raw, err)
	}
	return v, nil
}

func writeOutputs(path string, res prcost.Result) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // GITHUB_OUTPUT path is provided by GitHub Actions
	if err != nil {
		return fmt.Errorf("open GITHUB_OUTPUT: %w", err)
	}
	defer func() { _ = f.Close() }()

	// monthly-change is left empty when nothing was priced, so a workflow can't read it as no change.
	monthly := ""
	if res.Status == prcost.StatusComplete || res.Status == prcost.StatusPartial {
		monthly = fmt.Sprintf("%.2f", res.MonthlyChange)
	}
	lines := []string{
		"monthly-change=" + monthly,
		"estimate-status=" + string(res.Status),
		fmt.Sprintf("apps-estimated=%d", res.AppsEstimated),
		fmt.Sprintf("comment-id=%d", res.CommentID),
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(f, line); err != nil {
			return fmt.Errorf("write GITHUB_OUTPUT: %w", err)
		}
	}
	return nil
}
