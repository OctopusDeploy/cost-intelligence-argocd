package prcost

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

func TestRenderComment_LayoutA_FullAndChangeOnly(t *testing.T) {
	t.Parallel()

	in := CommentInput{
		BaseSHA: "a1b2c3d4e5f6",
		HeadSHA: "9f8e7d6c5b4a",
		Figures: FiguresFull,
		Apps: []AppEstimate{
			{
				App:    models.AppRef{Namespace: "shop", Name: "checkout"},
				Budget: new(450.0),
				Cost: models.ChangeCost{
					Scope:          models.ScopeApplication,
					CurrentMonthly: new(412.30),
					CloudMonthly:   new(0.0),
					MonthlyChange:  98.50,
					Workloads: []models.WorkloadChange{
						{
							Kind: "Deployment", Name: "checkout-api", Change: models.WorkloadChanged, Basis: models.BasisMeasured,
							Before:        &models.WorkloadState{Pods: new(2.0), Containers: []models.ContainerSpec{{Name: "api", Requests: models.Resources{CPUCores: 0.5, MemoryBytes: 512 * 1024 * 1024}}}},
							After:         &models.WorkloadState{Pods: new(4.0), Containers: []models.ContainerSpec{{Name: "api", Requests: models.Resources{CPUCores: 0.5, MemoryBytes: 768 * 1024 * 1024}}}},
							MonthlyChange: new(98.50),
						},
					},
				},
			},
			{
				App: models.AppRef{Namespace: "shop", Name: "cart"},
				Cost: models.ChangeCost{
					Scope:          models.ScopeApplication,
					CurrentMonthly: new(96.20),
					MonthlyChange:  -14.60,
					Workloads: []models.WorkloadChange{
						{
							Kind: "Deployment", Name: "cart", Change: models.WorkloadChanged, Basis: models.BasisNamespace,
							Before:        &models.WorkloadState{Pods: new(2.0), Containers: []models.ContainerSpec{{Name: "cart", Requests: models.Resources{CPUCores: 0.5, MemoryBytes: 256 * 1024 * 1024}}}},
							After:         &models.WorkloadState{Pods: new(2.0), Containers: []models.ContainerSpec{{Name: "cart", Requests: models.Resources{CPUCores: 0.25, MemoryBytes: 256 * 1024 * 1024}}}},
							MonthlyChange: new(-14.60),
						},
					},
				},
			},
		},
		Skipped: []SkippedApp{
			{App: models.AppRef{Namespace: "eu", Name: "web"}, Reason: "deploys to another cluster, which this service does not measure"},
		},
	}

	full := RenderComment(in)
	assert.Contains(t, full, CommentMarker)
	// eu:web's change is unknown, so the total leaves it out.
	assert.Contains(t, full, "**+$83.90 a month** (partial — some applications could not be estimated) across 2 applications.")
	assert.Contains(t, full, "| Application | Now | After this PR | Change | Budget |")
	assert.Contains(t, full, "| `shop:checkout` | $412.30 | $510.80 | **+$98.50** | Over budget (114% of $450.00) |")
	assert.Contains(t, full, "| `shop:cart` | $96.20 | $81.60 | **−$14.60** | — |")
	assert.Contains(t, full, "> [!CAUTION]\n> This PR takes `shop:checkout` over its monthly budget of $450.00: $510.80 a month, 114% of budget.")
	assert.Contains(t, full, "<details><summary>What changed</summary>")
	assert.Contains(t, full, "Replicas 2 → 4; Memory 512Mi → 768Mi")
	assert.Contains(t, full, "CPU 500m → 250m")
	assert.Contains(t, full, "−$14.60 ¹")
	assert.Contains(t, full, "¹ No measured cost yet: priced at the average rate of the other pods in its namespace.")
	assert.Contains(t, full, "- `eu:web` deploys to another cluster, which this service does not measure.")
	assert.Contains(t, full, "`a1b2c3d` (base) and `9f8e7d6` (this PR)")

	in.Figures = FiguresChangeOnly
	changeOnly := RenderComment(in)
	assert.Contains(t, changeOnly, "| Application | Change | Budget |")
	assert.NotContains(t, changeOnly, "$412.30")
	assert.NotContains(t, changeOnly, "$450.00")
	assert.Contains(t, changeOnly, "| `shop:checkout` | **+$98.50** | Over budget |")
	assert.Contains(t, changeOnly, "> [!CAUTION]\n> This PR takes `shop:checkout` over its monthly budget.")
}

func TestRenderComment_NoChangesAndNewWorkloads(t *testing.T) {
	t.Parallel()

	empty := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{
			{App: models.AppRef{Namespace: "shop", Name: "checkout"}, Cost: models.ChangeCost{}},
		},
	})
	assert.Contains(t, empty, "No change to CPU or memory requests or replicas, so no change in cost is expected.")
	assert.Contains(t, empty, "GPUs and other extended resources are not priced.")

	// When every matched app failed, do not claim "No change in cost is expected".
	allFailed := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Skipped: []SkippedApp{
			{App: models.AppRef{Namespace: "shop", Name: "legacy"}, Reason: "could not be read from Argo CD: `HTTP 404`"},
		},
	})
	assert.Contains(t, allFailed, "Could not estimate the cost of this pull request.")
	assert.NotContains(t, allFailed, "No change to CPU or memory requests or replicas")

	// When one matched app had no changes and another failed, qualify the headline accurately.
	mixedEmptyAndFailed := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{
			{App: models.AppRef{Namespace: "shop", Name: "checkout"}, Cost: models.ChangeCost{}},
		},
		Skipped: []SkippedApp{
			{App: models.AppRef{Namespace: "shop", Name: "legacy"}, Reason: "could not be read from Argo CD: `HTTP 404`"},
		},
	})
	assert.Contains(t, mixedEmptyAndFailed, "No cost change detected in the estimated applications; other applications could not be estimated.")
	assert.NotContains(t, mixedEmptyAndFailed, "so no change in cost is expected")

	assert.Equal(t, "500m", formatCPU(0.5))
	assert.Equal(t, "1", formatCPU(1.0))
	assert.Equal(t, "1.25", formatCPU(1.25))
	assert.Equal(t, "10.5", formatCPU(10.5))
	assert.Equal(t, "100.5", formatCPU(100.5))

	// When CurrentMonthly is nil (no stored baseline), keep Now, After, and Budget unknown ("—").
	noBaseline := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{
			{
				App:    models.AppRef{Namespace: "team-b", Name: "reports"},
				Budget: new(100.0),
				Cost: models.ChangeCost{
					MonthlyChange: 80.00,
					Workloads: []models.WorkloadChange{
						{
							Kind: "Deployment", Name: "reports", Change: models.WorkloadAdded, Basis: models.BasisCluster,
							After:         &models.WorkloadState{Pods: new(1.0), Containers: []models.ContainerSpec{{Name: "reports", Requests: models.Resources{CPUCores: 0.5, MemoryBytes: 1024 * 1024 * 1024}}}},
							MonthlyChange: new(80.00),
						},
						{
							Kind: "CronJob", Name: "nightly", Change: models.WorkloadAdded, Basis: models.BasisNone,
							After: &models.WorkloadState{Pods: nil},
						},
					},
				},
			},
		},
	})
	assert.Contains(t, noBaseline, "| `team-b:reports` | — | — | **+$80.00** (partial) | — |")
	assert.Contains(t, noBaseline, "**+$80.00 a month** (partial — some workloads could not be priced) across 1 application.")
	assert.NotContains(t, noBaseline, "[!WARNING]")
	assert.NotContains(t, noBaseline, "[!CAUTION]")
	assert.Contains(t, noBaseline, "New: 1 replica, 500m CPU, 1Gi")
	assert.Contains(t, noBaseline, "+$80.00 ²")
	assert.Contains(t, noBaseline, "Not priced ³")
	assert.Contains(t, noBaseline, "² No measured cost yet, nor any other pod in its namespace")
	assert.Contains(t, noBaseline, "³ Not priced:")
}

func TestFormatMoney(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "$0.00", formatSignedMoney(0))
	assert.Equal(t, "+$1,234.56", formatSignedMoney(1234.56))
	assert.Equal(t, "−$1,234.56", formatSignedMoney(-1234.56))
}

func TestRenderComment_PartialEstimateKeepsTotalsUnknown(t *testing.T) {
	t.Parallel()

	out := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App:    models.AppRef{Namespace: "shop", Name: "checkout"},
			Budget: new(450.0),
			Cost: models.ChangeCost{
				Scope:          models.ScopeApplication,
				CurrentMonthly: new(400.0),
				MonthlyChange:  10.0,
				Workloads: []models.WorkloadChange{
					{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, Basis: models.BasisMeasured, MonthlyChange: new(10.0)},
					{Kind: "DaemonSet", Name: "agent", Change: models.WorkloadAdded, Basis: models.BasisNone, MonthlyChange: nil},
				},
			},
		}},
	})
	assert.Contains(t, out, "**+$10.00 a month** (partial — some workloads could not be priced) across 1 application.")
	assert.Contains(t, out, "| `shop:checkout` | $400.00 | — | **+$10.00** (partial) | — |")
	assert.NotContains(t, out, "Within budget")

	// When no workloads in the PR were priced at all, never show $0.00.
	nonePriced := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App:    models.AppRef{Namespace: "shop", Name: "checkout"},
			Budget: new(450.0),
			Cost: models.ChangeCost{
				Scope:          models.ScopeApplication,
				CurrentMonthly: new(400.0),
				Workloads: []models.WorkloadChange{
					{Kind: "DaemonSet", Name: "agent", Change: models.WorkloadAdded, Basis: models.BasisNone, MonthlyChange: nil},
				},
			},
		}},
	})
	assert.Contains(t, nonePriced, "Could not price the changed workloads across 1 application.")
	assert.Contains(t, nonePriced, "| `shop:checkout` | $400.00 | — | Not priced | — |")
	assert.NotContains(t, nonePriced, "$0.00")
}

func TestRenderComment_TruncatesLargeDetailsWithinGitHubLimit(t *testing.T) {
	t.Parallel()

	workloads := make([]models.WorkloadChange, 500)
	for i := range workloads {
		workloads[i] = models.WorkloadChange{
			Kind:          "Deployment",
			Name:          "very-long-service-workload-name-to-trigger-truncation-0000001",
			Change:        models.WorkloadChanged,
			Basis:         models.BasisMeasured,
			Before:        &models.WorkloadState{Pods: new(2.0), Containers: []models.ContainerSpec{{Name: "app", Requests: models.Resources{CPUCores: 0.5, MemoryBytes: 512 * 1024 * 1024}}}},
			After:         &models.WorkloadState{Pods: new(4.0), Containers: []models.ContainerSpec{{Name: "app", Requests: models.Resources{CPUCores: 1.0, MemoryBytes: 1024 * 1024 * 1024}}}},
			MonthlyChange: new(10.0),
		}
	}
	out := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App:  models.AppRef{Namespace: "shop", Name: "checkout"},
			Cost: models.ChangeCost{CurrentMonthly: new(500.0), MonthlyChange: 5000.0, Workloads: workloads},
		}},
	})
	assert.LessOrEqual(t, len(out), 65536)
	assert.Contains(t, out, "more workload changes omitted to stay within GitHub's comment size limit")
	assert.Contains(t, out, "| `shop:checkout` | $500.00 | $5,500.00 | **+$5,000.00** | — |")
}

func TestRenderComment_NotesResourcesThatAreNotPriced(t *testing.T) {
	t.Parallel()

	body := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App:             models.AppRef{Namespace: "shop", Name: "checkout"},
			UnpricedChanges: []string{"amd.com/gpu", "nvidia.com/gpu"},
		}},
	})
	assert.Contains(t, body, "No change to CPU or memory requests or replicas.\n")
	assert.NotContains(t, body, "no change in cost is expected")
	assert.Contains(t, body, "> [!NOTE]\n> This PR also changes `amd.com/gpu`, `nvidia.com/gpu` in `shop:checkout`, which is not priced.\n")
}

func TestRenderComment_UnpricedResourceMakesTheEstimatePartial(t *testing.T) {
	t.Parallel()

	// The GPU's cost is not in the change, so neither "After this PR" nor the budget can be stated.
	body := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App:             models.AppRef{Namespace: "shop", Name: "checkout"},
			Budget:          new(1000.0),
			UnpricedChanges: []string{"nvidia.com/gpu"},
			Cost: models.ChangeCost{
				CurrentMonthly: new(500.0), MonthlyChange: 80,
				Workloads: []models.WorkloadChange{{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, MonthlyChange: new(80.0)}},
			},
		}},
	})
	assert.Contains(t, body, "**+$80.00 a month** (partial — resources such as GPUs are not priced) across 1 application.")
	assert.Contains(t, body, "| `shop:checkout` | $500.00 | — | **+$80.00** (partial) |")
	assert.NotContains(t, body, "Within budget")
	assert.NotContains(t, body, "$580.00")
}

func TestRenderComment_UnpricedResourceInAnotherAppMakesTheTotalPartial(t *testing.T) {
	t.Parallel()

	// web changes only a GPU, so it has no row, but the total still leaves its cost out.
	body := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{
			{
				App: models.AppRef{Namespace: "shop", Name: "checkout"},
				Cost: models.ChangeCost{
					MonthlyChange: 80,
					Workloads:     []models.WorkloadChange{{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, MonthlyChange: new(80.0)}},
				},
			},
			{App: models.AppRef{Namespace: "shop", Name: "web"}, UnpricedChanges: []string{"nvidia.com/gpu"}},
		},
	})
	assert.Contains(t, body, "**+$80.00 a month** (partial — resources such as GPUs are not priced) across 1 application.")
}

func TestRenderComment_UnpricedResourceNameIsCode(t *testing.T) {
	t.Parallel()

	// Resource names are keys of the head manifests, which the pull request author writes.
	body := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Apps: []AppEstimate{{
			App:             models.AppRef{Namespace: "shop", Name: "checkout"},
			UnpricedChanges: []string{"x`[y](https://example.com) @org/team"},
		}},
	})
	// One code span, its backtick replaced, so neither the link nor the mention renders.
	assert.Contains(t, body, "This PR also changes `x'[y](https://example.com) @org/team` in `shop:checkout`")
}

func TestRenderComment_SkippedWorkloadReasonIsCode(t *testing.T) {
	t.Parallel()

	// The server's reason quotes the namespace a manifest names, which the pull request author controls.
	reason := "deploys to namespace [x](https://example.com) @org/team, not the application's namespace shop"
	body := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App: models.AppRef{Namespace: "shop", Name: "checkout"},
			Cost: models.ChangeCost{
				Skipped: []models.SkippedWorkload{{Kind: "Deployment", Name: "api", Reason: reason}},
			},
		}},
	})
	assert.Contains(t, body, "| Deployment `api` | Skipped: `"+reason+"` | Not priced |")
	assert.NotContains(t, body, "Skipped: "+reason)
}

func TestRenderComment_UnpricedNotesStayWithinGitHubLimit(t *testing.T) {
	t.Parallel()

	// 500 workloads each adding a distinct extended resource with a 267-character name.
	workloads := make([]models.WorkloadChange, 500)
	names := make([]string, 500)
	for i := range workloads {
		workloads[i] = models.WorkloadChange{Kind: "Deployment", Name: fmt.Sprintf("api-%03d", i), Change: models.WorkloadChanged, MonthlyChange: new(1.0)}
		names[i] = fmt.Sprintf("%s.example.com/%s-%03d", strings.Repeat("d", 200), strings.Repeat("r", 50), i)
	}
	require.Len(t, names[0], 267)
	body := RenderComment(CommentInput{
		BaseSHA: "1111111",
		HeadSHA: "2222222",
		Figures: FiguresFull,
		Apps: []AppEstimate{{
			App:             models.AppRef{Namespace: "shop", Name: "checkout"},
			UnpricedChanges: names,
			Cost:            models.ChangeCost{MonthlyChange: 500, Workloads: workloads},
		}},
	})
	assert.LessOrEqual(t, len(body), maxCommentChars)
	assert.Contains(t, body, "(partial — resources such as GPUs are not priced)")
	assert.Contains(t, body, "> [!NOTE]\n> This PR also changes `"+names[0]+"`")
	assert.Contains(t, body, "more resources that are not priced, omitted to stay within GitHub's comment size limit.")
}

func TestRenderComment_UnpricedNotesOfManyAppsStayWithinGitHubLimit(t *testing.T) {
	t.Parallel()

	apps := make([]AppEstimate, 500)
	for i := range apps {
		apps[i] = AppEstimate{
			App:             models.AppRef{Namespace: "shop", Name: fmt.Sprintf("%s-%03d", strings.Repeat("a", 200), i)},
			UnpricedChanges: []string{strings.Repeat("d", 240) + ".example.com/gpu"},
		}
	}
	body := RenderComment(CommentInput{BaseSHA: "1111111", HeadSHA: "2222222", Figures: FiguresFull, Apps: apps})
	assert.LessOrEqual(t, len(body), maxCommentChars)
	assert.Contains(t, body, "more resources that are not priced, omitted to stay within GitHub's comment size limit.")
}

func TestRenderComment_ManySkippedAppsStayWithinGitHubLimit(t *testing.T) {
	t.Parallel()

	// Argo CD unreachable on a large monorepo pull request: every matched app is skipped, and many
	// also carry an unpriced-resource note.
	apps := make([]AppEstimate, 150)
	skipped := make([]SkippedApp, 400)
	for i := range apps {
		apps[i] = AppEstimate{
			App:             models.AppRef{Namespace: "shop", Name: fmt.Sprintf("%s-%03d", strings.Repeat("a", 200), i)},
			UnpricedChanges: []string{strings.Repeat("d", 240) + ".example.com/gpu"},
		}
	}
	for i := range skipped {
		skipped[i] = SkippedApp{
			App:    models.AppRef{Namespace: "shop", Name: fmt.Sprintf("%s-%03d", strings.Repeat("s", 200), i)},
			Reason: "could not be read from Argo CD (the error is in the Action log)",
		}
	}
	body := RenderComment(CommentInput{BaseSHA: "1111111", HeadSHA: "2222222", Figures: FiguresFull, Apps: apps, Skipped: skipped})
	assert.LessOrEqual(t, len(body), maxCommentChars)
	assert.Contains(t, body, "more applications were not estimated, omitted to stay within GitHub's comment size limit.")
	assert.Contains(t, body, "<sub>Estimated by Cost Intelligence for Argo CD")
}

func TestRenderComment_ManyPricedAppsStayWithinGitHubLimit(t *testing.T) {
	t.Parallel()

	apps := make([]AppEstimate, 600)
	for i := range apps {
		apps[i] = AppEstimate{
			App:    models.AppRef{Namespace: "shop", Name: fmt.Sprintf("%s-%03d", strings.Repeat("p", 200), i)},
			Budget: new(10.0),
			Cost: models.ChangeCost{
				Scope: models.ScopeApplication, CurrentMonthly: new(400.0), CloudMonthly: new(0.0), MonthlyChange: 20,
				Workloads: []models.WorkloadChange{{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, Basis: models.BasisMeasured, MonthlyChange: new(20.0)}},
			},
		}
	}
	body := RenderComment(CommentInput{BaseSHA: "1111111", HeadSHA: "2222222", Figures: FiguresFull, Apps: apps})
	assert.LessOrEqual(t, len(body), maxCommentChars)
	assert.Contains(t, body, "The rest of this summary was omitted to stay within GitHub's comment size limit.")
	assert.Contains(t, body, "<sub>Estimated by Cost Intelligence for Argo CD")
}

func TestRenderComment_BudgetIncludesTheCloudEstimate(t *testing.T) {
	t.Parallel()

	in := func(cloud *float64, figures FiguresMode) CommentInput {
		return CommentInput{
			BaseSHA: "1111111",
			HeadSHA: "2222222",
			Figures: figures,
			Apps: []AppEstimate{{
				App:    models.AppRef{Namespace: "shop", Name: "checkout"},
				Budget: new(450.0),
				Cost: models.ChangeCost{
					Scope: models.ScopeApplication, CurrentMonthly: new(400.0), CloudMonthly: cloud, MonthlyChange: 20,
					Workloads: []models.WorkloadChange{{Kind: "Deployment", Name: "api", Change: models.WorkloadChanged, Basis: models.BasisMeasured, MonthlyChange: new(20.0)}},
				},
			}},
		}
	}

	// $420 of Kubernetes is within $450, but the application's tab adds its $60 cloud estimate.
	full := RenderComment(in(new(60.0), FiguresFull))
	assert.Contains(t, full, "| `shop:checkout` | $400.00 | $420.00 | **+$20.00** | Over budget (107% of $450.00, with $60.00 cloud) |")
	assert.Contains(t, full, "> [!CAUTION]\n> This PR takes `shop:checkout` over its monthly budget of $450.00: $480.00 a month with its cloud estimate, 107% of budget.")

	changeOnly := RenderComment(in(new(60.0), FiguresChangeOnly))
	assert.Contains(t, changeOnly, "| `shop:checkout` | **+$20.00** | Over budget |")

	// A server that does not send the cloud estimate leaves the budget unchecked rather than checked
	// against too low a total.
	older := RenderComment(in(nil, FiguresFull))
	assert.Contains(t, older, "| `shop:checkout` | $400.00 | $420.00 | **+$20.00** | — |")
	assert.NotContains(t, older, "budget of")
}
