import React, { useState } from 'react';
import { render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { AppCostStatus } from './AppCostStatus';

const costData = vi.hoisted(() => ({ current: null as unknown, retain: false, month: null as unknown }));
// With retain, the mock keeps the data it first returned, as useCostData does while the next application loads.
vi.mock('../hooks/useCostData', () => ({
  useCostData: () => {
    const [first] = useState(costData.current);
    return { data: costData.retain ? first : costData.current, month: costData.month };
  },
}));
vi.mock('../hooks/useMeasuredClusters', () => ({ useMeasuredClusters: () => [] }));

const application = { metadata: { name: 'web', namespace: 'argocd' }, spec: { project: 'default' } };

describe('AppCostStatus', () => {
  it('shows the monthly cost with its idle part as detail, not as an addend', () => {
    costData.current = {
      scope: 'application',
      totalMonthlyCost: 100,
      efficiency: { cpuIdleCost: 20, ramIdleCost: 5 },
      cloudEstimate: { totalMonthlyCost: 10 },
    };
    render(<AppCostStatus application={application} />);

    expect(screen.getByText('$110.00')).toBeTruthy();
    expect(screen.getByText('Kubernetes $100.00 + cloud $10.00, incl. $25.00 idle')).toBeTruthy();
  });

  it('shows nothing before there is a measurement', () => {
    costData.current = null;
    const { container } = render(<AppCostStatus application={application} />);

    expect(container.textContent).toBe('');
  });

  it('shows no cost of the previous application when it is handed another one', () => {
    costData.retain = true;
    try {
      costData.current = { scope: 'application', totalMonthlyCost: 100 };
      const { rerender } = render(<AppCostStatus application={application} />);
      expect(screen.getByText('$100.00')).toBeTruthy();

      costData.current = { scope: 'application', totalMonthlyCost: 250 };
      rerender(<AppCostStatus application={{ ...application, metadata: { name: 'api', namespace: 'argocd' } }} />);

      expect(screen.queryByText('$100.00')).toBeNull();
      expect(screen.getByText('$250.00')).toBeTruthy();
    } finally {
      costData.retain = false;
    }
  });

  it('says what the month figure rests on when it is not the usual 7 days', () => {
    costData.current = { scope: 'application', totalMonthlyCost: 100 };
    const month = { month: '2026-11', toDate: 4, projected: 120, dailyRunRate: 4, runRateDays: 7, daysElapsed: 9, daysInMonth: 30 };
    try {
      costData.month = month;
      const usual = render(<AppCostStatus application={application} />);
      expect(screen.getByText('$4.00 so far this month, $120.00 projected').title).toContain('the last 7 days');
      usual.unmount();

      costData.month = { ...month, runRateDays: 0, estimated: true };
      render(<AppCostStatus application={application} />);
      const line = screen.getByText('$4.00 so far this month, $120.00 projected (early figure)');
      expect(line.title).toContain('projected from the first hours of data, an early figure');
      expect(line.title).not.toContain('7 days');
    } finally {
      costData.month = null;
    }
  });
});
