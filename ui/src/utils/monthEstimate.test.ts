import { describe, expect, it } from 'vitest';
import { MonthCost } from './api';
import { monthEstimate, utcDay } from './monthEstimate';

const october: MonthCost = {
  month: '2026-10',
  toDate: 143,
  projected: 280,
  dailyRunRate: 10,
  runRateDays: 7,
  daysElapsed: 18,
  daysInMonth: 31,
};

describe('utcDay', () => {
  it('is the UTC calendar day, whatever the local time', () => {
    expect(utcDay(new Date('2026-10-18T23:59:00Z'))).toBe('2026-10-18');
    expect(utcDay(new Date('2026-10-19T00:01:00Z'))).toBe('2026-10-19');
  });
});

describe('monthEstimate', () => {
  it('carries the service figures unchanged', () => {
    const estimate = monthEstimate(october, '2026-10-18');

    expect(estimate).toMatchObject({ monthStart: '2026-10-01', monthEnd: '2026-10-31', total: 280, spent: 143 });
  });

  it('draws the run rate from the day before today to the last day of the month', () => {
    const rate = monthEstimate(october, '2026-10-18')?.rate ?? [];

    expect(rate[0]).toEqual({ date: '2026-10-17', cost: 10 });
    expect(rate[rate.length - 1]).toEqual({ date: '2026-10-31', cost: 10 });
    expect(rate).toHaveLength(15);
  });

  it('starts on the first of the month when today is the first', () => {
    const rate = monthEstimate({ ...october, daysElapsed: 1 }, '2026-10-01')?.rate ?? [];

    expect(rate[0].date).toBe('2026-10-01');
  });

  it('follows the length of the month', () => {
    const february = { ...october, month: '2027-02', daysInMonth: 28 };

    expect(monthEstimate(february, '2027-02-10')?.monthEnd).toBe('2027-02-28');
  });

  it('is null without a month figure, or for another month than today', () => {
    expect(monthEstimate(null, '2026-10-18')).toBeNull();
    expect(monthEstimate(undefined, '2026-10-18')).toBeNull();
    expect(monthEstimate(october, '2026-11-01')).toBeNull();
  });

  it('has the single day of the run rate when today is the last day of the month', () => {
    const rate = monthEstimate({ ...october, daysElapsed: 31 }, '2026-10-31')?.rate ?? [];

    expect(rate.map(day => day.date)).toEqual(['2026-10-30', '2026-10-31']);
  });
});
