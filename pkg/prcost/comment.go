package prcost

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// CommentMarker identifies the pull request comment managed by this Action so subsequent pushes
// update it in place rather than posting duplicates.
const CommentMarker = "<!-- cost-intelligence:pr-cost -->"

// maxCommentChars keeps rendered comments safely below GitHub's 65,536-character limit.
const maxCommentChars = 60000

// FiguresMode controls whether the PR comment shows full dollar totals and budgets or only the
// cost change (recommended for public repositories).
type FiguresMode string

const (
	FiguresFull       FiguresMode = "full"
	FiguresChangeOnly FiguresMode = "change-only"
)

// AppEstimate is the pricing result for one application touched by the pull request.
type AppEstimate struct {
	App    models.AppRef
	Cost   models.ChangeCost
	Budget *float64 // nil when no valid monthly-budget annotation is set on the Application
	// UnpricedChanges are the resources other than CPU and memory, such as nvidia.com/gpu, whose
	// requests or limits differ between base and head. They are not priced.
	UnpricedChanges []string
}

// SkippedApp is an application touched by the pull request that could not be estimated.
type SkippedApp struct {
	App    models.AppRef
	Reason string
}

// CommentInput holds all inputs needed to render the Layout A pull request comment.
type CommentInput struct {
	BaseSHA string
	HeadSHA string
	Figures FiguresMode
	Apps    []AppEstimate
	Skipped []SkippedApp
}

type evaluatedApp struct {
	AppEstimate
	pricedCount int
	complete    bool
	after       *float64
	// budgetTotal is after plus the application's cloud estimate, the total its budget covers on the
	// application's tab.
	budgetTotal *float64
	budget      *BudgetStatus
}

// RenderComment renders Layout A of the pull request cost comment in GitHub-flavoured Markdown.
func RenderComment(in CommentInput) string {
	full := in.Figures != FiguresChangeOnly

	var priced []evaluatedApp
	var total float64
	for _, a := range in.Apps {
		if len(a.Cost.Workloads) == 0 && len(a.Cost.Skipped) == 0 {
			continue
		}
		ev := evaluateApp(a)
		priced = append(priced, ev)
		total += a.Cost.MonthlyChange
	}

	// A resource that is not priced, such as a GPU, changed in some application, with or without a row.
	unpricedChange := slices.ContainsFunc(in.Apps, func(a AppEstimate) bool { return len(a.UnpricedChanges) > 0 })

	var b strings.Builder
	b.WriteString(CommentMarker)
	b.WriteString("\n### Cost of this pull request\n\n")

	if len(priced) == 0 {
		switch {
		case len(in.Apps) == 0 && len(in.Skipped) > 0:
			b.WriteString("Could not estimate the cost of this pull request.\n\n")
		case len(in.Skipped) > 0:
			b.WriteString("No cost change detected in the estimated applications; other applications could not be estimated.\n\n")
		case unpricedChange:
			b.WriteString("No change to CPU or memory requests or replicas.\n\n")
		default:
			b.WriteString("No change to CPU or memory requests or replicas, so no change in cost is expected.\n\n")
		}
	} else {
		noun := "application"
		if len(priced) > 1 {
			noun = "applications"
		}
		var totalPricedWorkloads int
		allWorkloadsComplete := true
		for _, a := range priced {
			totalPricedWorkloads += a.pricedCount
			if !allWorkloadsPriced(a.Cost) {
				allWorkloadsComplete = false
			}
		}
		switch {
		case totalPricedWorkloads == 0:
			fmt.Fprintf(&b, "Could not price the changed workloads across %d %s.\n\n", len(priced), noun)
		case !allWorkloadsComplete:
			fmt.Fprintf(&b, "**%s a month** (partial — some workloads could not be priced) across %d %s.\n\n", formatSignedMoney(total), len(priced), noun)
		case len(in.Skipped) > 0:
			fmt.Fprintf(&b, "**%s a month** (partial — some applications could not be estimated) across %d %s.\n\n", formatSignedMoney(total), len(priced), noun)
		case unpricedChange:
			fmt.Fprintf(&b, "**%s a month** (partial — resources such as GPUs are not priced) across %d %s.\n\n", formatSignedMoney(total), len(priced), noun)
		default:
			fmt.Fprintf(&b, "**%s a month** across %d %s.\n\n", formatSignedMoney(total), len(priced), noun)
		}

		if full {
			b.WriteString("| Application | Now | After this PR | Change | Budget |\n")
			b.WriteString("|:--|:--|--:|--:|:--|\n")
			for _, a := range priced {
				fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n",
					sanitizeInline(a.App.String()),
					nowCell(a),
					afterCell(a),
					changeCell(a),
					budgetCell(a, true),
				)
			}
		} else {
			b.WriteString("| Application | Change | Budget |\n")
			b.WriteString("|:--|--:|:--|\n")
			for _, a := range priced {
				fmt.Fprintf(&b, "| `%s` | %s | %s |\n",
					sanitizeInline(a.App.String()),
					changeCell(a),
					budgetCell(a, false),
				)
			}
		}
		b.WriteString("\n")

		for _, a := range priced {
			if alert := budgetAlert(a, full); alert != "" {
				b.WriteString(alert)
				b.WriteString("\n")
			}
		}
	}

	var suffix strings.Builder
	suffix.WriteString(unpricedNotes(in.Apps))
	suffix.WriteString(skippedList(in.Skipped))
	fmt.Fprintf(&suffix,
		"<sub>Estimated by Cost Intelligence for Argo CD from the manifests Argo CD renders at `%s` (base) and `%s` (this PR), "+
			"priced at what this cluster paid per CPU and GB-hour over the last day. Billed at the larger of request and use, as OpenCost does. "+
			"GPUs and other extended resources are not priced. Measured cost after the sync can differ.</sub>\n",
		shortSHA(in.BaseSHA), shortSHA(in.HeadSHA),
	)

	head := b.String()
	// The summary table and alerts grow with the number of applications. Past what fits beside the
	// notes and the footer, the rest of the summary is cut at a line and noted.
	const summaryCut = "\n> [!WARNING]\n> The rest of this summary was omitted to stay within GitHub's comment size limit.\n\n"
	if room := maxCommentChars - suffix.Len() - detailsReserve; len(head) > room {
		cut := strings.LastIndex(head[:max(0, room-len(summaryCut))], "\n")
		head = head[:cut+1] + summaryCut
	}
	out := head
	if len(priced) > 0 {
		if details := renderDetails(priced, maxCommentChars-len(head)-suffix.Len()); len(head)+len(details)+suffix.Len() <= maxCommentChars {
			out += details
		}
	}
	return out + suffix.String()
}

// detailsReserve keeps room for the folded details, which shrink to fit, when the summary is cut.
const detailsReserve = 2000

// maxSkippedChars bounds the list of applications that could not be estimated.
const maxSkippedChars = 12000

// skippedList lists the applications that could not be estimated. Entries past the size bound are
// counted in a last line.
func skippedList(skipped []SkippedApp) string {
	if len(skipped) == 0 {
		return ""
	}
	const omittedReserve = 200
	var b strings.Builder
	b.WriteString("Not estimated:\n\n")
	omitted := 0
	for i, s := range skipped {
		line := "- `" + sanitizeInline(s.App.String()) + "` " + strings.TrimSuffix(sanitizeReason(s.Reason), ".") + ".\n"
		if b.Len()+len(line) > maxSkippedChars-omittedReserve {
			omitted = len(skipped) - i
			break
		}
		b.WriteString(line)
	}
	switch {
	case omitted == 1:
		b.WriteString("- 1 more application was not estimated, omitted to stay within GitHub's comment size limit.\n")
	case omitted > 1:
		fmt.Fprintf(&b, "- %d more applications were not estimated, omitted to stay within GitHub's comment size limit.\n", omitted)
	}
	b.WriteString("\n")
	return b.String()
}

// maxUnpricedNotesChars bounds the notes on resources that are not priced, so that, with the rest of
// the comment, they stay within GitHub's comment size limit.
const maxUnpricedNotesChars = 16000

// unpricedNotes notes, for each application, the changed resources that are not priced, such as GPUs,
// so that "no change in cost" is not read as covering them. Notes past the size bound are counted in a
// last note, which still shows that the estimate leaves resources out.
func unpricedNotes(apps []AppEstimate) string {
	const omittedReserve = 200
	limit := maxUnpricedNotesChars - omittedReserve
	var b strings.Builder
	omitted := 0
	for _, a := range apps {
		if len(a.UnpricedChanges) == 0 {
			continue
		}
		app := sanitizeInline(a.App.String())
		names := make([]string, 0, len(a.UnpricedChanges))
		size := b.Len() + len("> [!NOTE]\n> This PR also changes  in ``, which is not priced.\n\n") + len(app)
		for _, r := range a.UnpricedChanges {
			name := inlineCode(r)
			if size+len(name)+len(", ") > limit {
				break
			}
			names = append(names, name)
			size += len(name) + len(", ")
		}
		omitted += len(a.UnpricedChanges) - len(names)
		if len(names) == 0 {
			continue
		}
		fmt.Fprintf(&b, "> [!NOTE]\n> This PR also changes %s in `%s`, which is not priced.\n\n", strings.Join(names, ", "), app)
	}
	switch {
	case omitted == 1:
		b.WriteString("> [!NOTE]\n> This PR also changes 1 more resource that is not priced, omitted to stay within GitHub's comment size limit.\n\n")
	case omitted > 1:
		fmt.Fprintf(&b, "> [!NOTE]\n> This PR also changes %d more resources that are not priced, omitted to stay within GitHub's comment size limit.\n\n", omitted)
	}
	return b.String()
}

func allWorkloadsPriced(cost models.ChangeCost) bool {
	if len(cost.Skipped) > 0 {
		return false
	}
	for _, w := range cost.Workloads {
		if w.MonthlyChange == nil {
			return false
		}
	}
	return true
}

func evaluateApp(a AppEstimate) evaluatedApp {
	pricedCount := 0
	for _, w := range a.Cost.Workloads {
		if w.MonthlyChange != nil {
			pricedCount++
		}
	}
	// A changed resource that is not priced, such as a GPU, leaves the change incomplete even when every
	// workload's CPU and memory were priced.
	complete := allWorkloadsPriced(a.Cost) && len(a.UnpricedChanges) == 0
	ev := evaluatedApp{
		AppEstimate: a,
		pricedCount: pricedCount,
		complete:    complete,
	}
	// Only project "After this PR" and evaluate budget when both a stored baseline exists and every
	// changed workload was priced; a partial subtotal could falsely report "Within budget".
	if a.Cost.CurrentMonthly != nil && complete {
		after := math.Max(0, *a.Cost.CurrentMonthly+a.Cost.MonthlyChange)
		ev.after = &after
		// The budget covers the cloud estimate too, as on the application's tab. A server that does not
		// send it leaves the budget unchecked rather than checked against too low a total.
		if a.Budget != nil && a.Cost.CloudMonthly != nil {
			total := after + *a.Cost.CloudMonthly
			st := EvaluateBudget(total, *a.Budget)
			ev.budgetTotal = &total
			ev.budget = &st
		}
	}
	return ev
}

func changeCell(a evaluatedApp) string {
	if a.pricedCount == 0 {
		return "Not priced"
	}
	if !a.complete {
		return fmt.Sprintf("**%s** (partial)", formatSignedMoney(a.Cost.MonthlyChange))
	}
	return fmt.Sprintf("**%s**", formatSignedMoney(a.Cost.MonthlyChange))
}

func nowCell(a evaluatedApp) string {
	if a.Cost.CurrentMonthly != nil {
		return formatMoney(*a.Cost.CurrentMonthly)
	}
	return "—"
}

func afterCell(a evaluatedApp) string {
	if a.after == nil {
		return "—"
	}
	return formatMoney(*a.after)
}

func budgetCell(a evaluatedApp, full bool) string {
	if a.budget == nil {
		return "—"
	}
	if !full {
		return a.budget.Level.Label()
	}
	if cloud := *a.Cost.CloudMonthly; cloud > 0 {
		return fmt.Sprintf("%s (%s of %s, with %s cloud)", a.budget.Level.Label(), a.budget.Share, formatMoney(a.budget.Amount), formatMoney(cloud))
	}
	return fmt.Sprintf("%s (%s of %s)", a.budget.Level.Label(), a.budget.Share, formatMoney(a.budget.Amount))
}

func budgetAlert(a evaluatedApp, full bool) string {
	if a.budget == nil || a.budget.Level == BudgetWithin {
		return ""
	}
	ref := inlineCode(a.App.String())
	if a.budget.Level == BudgetOver {
		if full {
			withCloud := ""
			if *a.Cost.CloudMonthly > 0 {
				withCloud = " with its cloud estimate"
			}
			return fmt.Sprintf("> [!CAUTION]\n> This PR takes %s over its monthly budget of %s: %s a month%s, %s of budget.\n",
				ref, formatMoney(a.budget.Amount), formatMoney(*a.budgetTotal), withCloud, a.budget.Share)
		}
		return fmt.Sprintf("> [!CAUTION]\n> This PR takes %s over its monthly budget.\n", ref)
	}
	if full {
		return fmt.Sprintf("> [!WARNING]\n> After this PR %s is at %s of its %s monthly budget.\n",
			ref, a.budget.Share, formatMoney(a.budget.Amount))
	}
	return fmt.Sprintf("> [!WARNING]\n> After this PR %s is %s.\n", ref, strings.ToLower(a.budget.Level.Label()))
}

func renderDetails(priced []evaluatedApp, maxChars int) string {
	const (
		openTag  = "<details><summary>What changed</summary>\n\n"
		closeTag = "</details>\n\n"
		// Reserve space for footnotes, truncation notice, and closing tag.
		truncReserve = 400
	)
	fn := footnotes(priced)
	fnBlock := ""
	if fn != "" {
		fnBlock = fn + "\n\n"
	}
	limit := maxChars - len(openTag) - len(closeTag) - len(fnBlock) - truncReserve

	var body strings.Builder
	omitted := 0
	truncated := false
	for _, a := range priced {
		rows := workloadRows(a.Cost)
		if truncated {
			omitted += len(rows)
			continue
		}
		header := fmt.Sprintf("#### %s\n\n| Workload | Change | Monthly cost |\n|:--|:--|--:|\n", inlineCode(a.App.String()))
		if body.Len()+len(header) > limit {
			truncated = true
			omitted += len(rows)
			continue
		}
		body.WriteString(header)
		for idx, row := range rows {
			if body.Len()+len(row)+1 > limit {
				truncated = true
				omitted += len(rows) - idx
				break
			}
			body.WriteString(row)
		}
		body.WriteString("\n")
	}
	if omitted > 0 {
		fmt.Fprintf(&body, "_… and %d more workload changes omitted to stay within GitHub's comment size limit._\n\n", omitted)
	}
	return openTag + body.String() + fnBlock + closeTag
}

func workloadRows(cost models.ChangeCost) []string {
	rows := make([]string, 0, len(cost.Workloads)+len(cost.Skipped))
	for _, w := range cost.Workloads {
		rows = append(rows, fmt.Sprintf("| %s %s | %s | %s |\n",
			sanitizeInline(w.Kind),
			inlineCode(w.Name),
			describeWorkloadChange(w),
			deltaCell(w),
		))
	}
	for _, s := range cost.Skipped {
		rows = append(rows, fmt.Sprintf("| %s %s | Skipped: %s | Not priced |\n",
			sanitizeInline(s.Kind),
			inlineCode(s.Name),
			// The reason can quote a namespace from the manifests, which the PR's author controls.
			inlineCode(s.Reason),
		))
	}
	return rows
}

func deltaCell(w models.WorkloadChange) string {
	if w.MonthlyChange == nil {
		return "Not priced ³"
	}
	suffix := ""
	switch w.Basis {
	case models.BasisNamespace:
		suffix = " ¹"
	case models.BasisCluster:
		suffix = " ²"
	}
	return formatSignedMoney(*w.MonthlyChange) + suffix
}

func footnotes(apps []evaluatedApp) string {
	var hasNS, hasCluster, hasNone bool
	for _, a := range apps {
		for _, w := range a.Cost.Workloads {
			switch {
			case w.MonthlyChange == nil || w.Basis == models.BasisNone:
				hasNone = true
			case w.Basis == models.BasisNamespace:
				hasNS = true
			case w.Basis == models.BasisCluster:
				hasCluster = true
			}
		}
	}
	var lines []string
	if hasNS {
		lines = append(lines, "<sub>¹ No measured cost yet: priced at the average rate of the other pods in its namespace.</sub>")
	}
	if hasCluster {
		lines = append(lines, "<sub>² No measured cost yet, nor any other pod in its namespace: priced at the cluster's average rate.</sub>")
	}
	if hasNone {
		lines = append(lines, "<sub>³ Not priced: no measured runs or rate available yet.</sub>")
	}
	return strings.Join(lines, "<br>\n")
}

func describeWorkloadChange(w models.WorkloadChange) string {
	switch w.Change {
	case models.WorkloadAdded:
		return describeAdded(w.After)
	case models.WorkloadRemoved:
		return "Removed"
	default:
		return describeModified(w.Before, w.After)
	}
}

func describeAdded(after *models.WorkloadState) string {
	if after == nil {
		return "New"
	}
	var parts []string
	if after.Pods != nil {
		parts = append(parts, formatPodCount(*after.Pods))
	}
	cpu, mem := sumRequests(after.Containers)
	if cpu > 0 {
		parts = append(parts, formatCPU(cpu)+" CPU")
	}
	if mem > 0 {
		parts = append(parts, formatMemory(mem))
	}
	if len(parts) == 0 {
		return "New"
	}
	return "New: " + strings.Join(parts, ", ")
}

func describeModified(before, after *models.WorkloadState) string {
	if before == nil || after == nil {
		return "Changed"
	}
	var parts []string
	if before.Pods != nil && after.Pods != nil && *before.Pods != *after.Pods {
		parts = append(parts, fmt.Sprintf("Replicas %s → %s", formatNumber(*before.Pods), formatNumber(*after.Pods)))
	}
	bCPU, bMem := sumRequests(before.Containers)
	aCPU, aMem := sumRequests(after.Containers)
	if bCPU != aCPU {
		parts = append(parts, fmt.Sprintf("CPU %s → %s", formatCPU(bCPU), formatCPU(aCPU)))
	}
	if bMem != aMem {
		parts = append(parts, fmt.Sprintf("Memory %s → %s", formatMemory(bMem), formatMemory(aMem)))
	}
	if len(parts) == 0 {
		return "Changed"
	}
	return strings.Join(parts, "; ")
}

func sumRequests(containers []models.ContainerSpec) (cpu, mem float64) {
	for _, c := range containers {
		cpu += c.Requests.CPUCores
		mem += c.Requests.MemoryBytes
	}
	return cpu, mem
}

func formatPodCount(pods float64) string {
	if pods == 1 {
		return "1 replica"
	}
	return formatNumber(pods) + " replicas"
}

func formatNumber(v float64) string {
	if math.Abs(v-math.Round(v)) < 1e-6 {
		return fmt.Sprintf("%.0f", math.Round(v))
	}
	return fmt.Sprintf("%.1f", v)
}

func formatCPU(cores float64) string {
	if cores == 0 {
		return "0"
	}
	if cores < 1 {
		return fmt.Sprintf("%.0fm", math.Round(cores*1000))
	}
	return strconv.FormatFloat(math.Round(cores*100)/100, 'f', -1, 64)
}

func formatMemory(bytes float64) string {
	const (
		kiB = 1024
		miB = 1024 * kiB
		giB = 1024 * miB
	)
	switch {
	case bytes == 0:
		return "0"
	case bytes >= giB:
		v := bytes / giB
		if math.Abs(v-math.Round(v)) < 1e-6 {
			return fmt.Sprintf("%.0fGi", math.Round(v))
		}
		return fmt.Sprintf("%.1fGi", v)
	case bytes >= miB:
		return fmt.Sprintf("%.0fMi", math.Round(bytes/miB))
	default:
		return fmt.Sprintf("%.0fKi", math.Round(bytes/kiB))
	}
}

func formatMoney(v float64) string {
	abs := math.Abs(v)
	cents := int64(math.Round(abs * 100))
	whole := cents / 100
	frac := cents % 100
	return fmt.Sprintf("$%s.%02d", formatWithCommas(whole), frac)
}

func formatSignedMoney(v float64) string {
	cents := int64(math.Round(v * 100))
	switch {
	case cents > 0:
		return "+" + formatMoney(v)
	case cents < 0:
		return "−" + formatMoney(v)
	default:
		return "$0.00"
	}
}

func formatWithCommas(n int64) string {
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var out strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		out.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if out.Len() > 0 {
			out.WriteByte(',')
		}
		out.WriteString(s[i : i+3])
	}
	return out.String()
}

func shortSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func inlineCode(s string) string {
	return "`" + sanitizeInline(s) + "`"
}

func sanitizeInline(s string) string {
	r := strings.NewReplacer("`", "'", "\n", " ", "\r", " ", "|", "/")
	return strings.TrimSpace(r.Replace(s))
}

func sanitizeReason(s string) string {
	r := strings.NewReplacer("\n", " ", "\r", " ")
	return strings.TrimSpace(r.Replace(s))
}
