package prcost

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// BudgetAnnotation on an Argo CD Application holds its monthly budget in dollars.
const BudgetAnnotation = "cost-intelligence.octopus.com/monthly-budget"

// BudgetLevel classifies an application's projected monthly cost against its monthly budget,
// matching the plugin's thresholds in ui/src/utils/budget.ts.
type BudgetLevel string

const (
	BudgetWithin BudgetLevel = "within"
	BudgetClose  BudgetLevel = "close"  // above 75%
	BudgetNearly BudgetLevel = "nearly" // above 90%
	BudgetOver   BudgetLevel = "over"   // above 100%
)

const (
	closeAbovePct  = 75
	nearlyAbovePct = 90
	overAbovePct   = 100
)

// budgetAmountRE matches a plain dollar amount with at most two decimal places, rejecting
// scientific notation, hex, currency suffixes, or commas (same rule as ui/src/utils/budget.ts).
var budgetAmountRE = regexp.MustCompile(`^\d+(\.\d{1,2})?$`)

// BudgetStatus is the evaluated comparison of a projected monthly cost against a monthly budget.
type BudgetStatus struct {
	Amount float64
	Level  BudgetLevel
	Share  string
}

// ParseBudget parses the monthly budget annotation value. It returns false when empty or invalid.
func ParseBudget(annotation string) (float64, bool) {
	v := strings.TrimSpace(annotation)
	if !budgetAmountRE.MatchString(v) {
		return 0, false
	}
	amount, err := strconv.ParseFloat(v, 64)
	if err != nil || !(amount > 0) || math.IsInf(amount, 0) || math.IsNaN(amount) {
		return 0, false
	}
	return amount, true
}

// EvaluateBudget compares cost against a positive monthly budget amount using the same whole-cent
// thresholds and share formatting as the Argo CD UI plugin.
func EvaluateBudget(cost, amount float64) BudgetStatus {
	return BudgetStatus{
		Amount: amount,
		Level:  budgetLevel(cost, amount),
		Share:  shareLabel(cost, amount),
	}
}

// Label returns the human-readable budget status label.
func (l BudgetLevel) Label() string {
	switch l {
	case BudgetOver:
		return "Over budget"
	case BudgetNearly:
		return "Above 90% of budget"
	case BudgetClose:
		return "Above 75% of budget"
	default:
		return "Within budget"
	}
}

// above compares in whole cents so exact boundaries like $260.10 of $289 (90%) do not trip due to
// floating-point rounding.
func above(cost, amount float64, pct int) bool {
	return math.Round(cost*100)*100 > float64(pct)*math.Round(amount*100)
}

func budgetLevel(cost, amount float64) BudgetLevel {
	switch {
	case above(cost, amount, overAbovePct):
		return BudgetOver
	case above(cost, amount, nearlyAbovePct):
		return BudgetNearly
	case above(cost, amount, closeAbovePct):
		return BudgetClose
	default:
		return BudgetWithin
	}
}

// shareLabel keeps one decimal just past a threshold so "100%" never sits beside "Over budget".
func shareLabel(cost, amount float64) string {
	pct := (cost / amount) * 100
	rounded := int(math.Round(pct))
	if (rounded == closeAbovePct || rounded == nearlyAbovePct || rounded == overAbovePct) && above(cost, amount, rounded) {
		return fmt.Sprintf("%.1f%%", pct)
	}
	return fmt.Sprintf("%d%%", rounded)
}
