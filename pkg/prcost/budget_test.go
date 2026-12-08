package prcost

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseBudget(t *testing.T) {
	t.Parallel()

	valid := []struct {
		raw  string
		want float64
	}{
		{"500", 500},
		{" 450.5 ", 450.5},
		{"1250.50", 1250.50},
		{"0.01", 0.01},
	}
	for _, tc := range valid {
		got, ok := ParseBudget(tc.raw)
		assert.True(t, ok, tc.raw)
		assert.InDelta(t, tc.want, got, 1e-9, tc.raw)
	}

	invalid := []string{"", "   ", "0", "0.00", "-10", "500 USD", "1,000", "1e3", "10.123", "abc"}
	for _, raw := range invalid {
		_, ok := ParseBudget(raw)
		assert.False(t, ok, raw)
	}
}

func TestEvaluateBudget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		cost      float64
		budget    float64
		wantLevel BudgetLevel
		wantShare string
	}{
		{"within", 300, 500, BudgetWithin, "60%"},
		{"exact 75%", 375, 500, BudgetWithin, "75%"},
		{"just over 75%", 375.50, 500, BudgetClose, "75.1%"},
		{"exact 90% in cents", 260.10, 289, BudgetClose, "90%"},
		{"just over 90%", 450.50, 500, BudgetNearly, "90.1%"},
		{"exact 100%", 500, 500, BudgetNearly, "100%"},
		{"just over 100%", 450.50, 450, BudgetOver, "100.1%"},
		{"well over 100%", 510.80, 450, BudgetOver, "114%"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := EvaluateBudget(tc.cost, tc.budget)
			assert.Equal(t, tc.wantLevel, got.Level)
			assert.Equal(t, tc.wantShare, got.Share)
		})
	}
}
