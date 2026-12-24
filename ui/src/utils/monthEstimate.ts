import { MonthCost } from './api';

const DAY_MS = 86_400_000;

interface EstimateDay {
  date: string;
  cost: number;
}

// MonthEstimate is what the chart draws for the rest of the month: the service's own month-end
// figure, the one the Actual costs tab and the status panel show, and the run rate it is built from.
export interface MonthEstimate {
  monthStart: string;
  monthEnd: string;
  // total is the month-end estimate, and spent what the month cost so far, today included.
  total: number;
  spent: number;
  // rate runs from the day before today to the month's last day at the daily run rate, one entry per day.
  rate: EstimateDay[];
}

const dayNumber = (date: string) => Date.parse(`${date}T00:00:00Z`) / DAY_MS;
const dateOf = (day: number) => new Date(day * DAY_MS).toISOString().slice(0, 10);

// utcDay is the calendar day OpenCost is still measuring: days are UTC, as OpenCost reports them.
export function utcDay(now: Date = new Date()): string {
  return now.toISOString().slice(0, 10);
}

// monthEstimate draws the service's month figure on the chart: a flat line at its daily run rate from
// the day before today to the month's last day. It returns null without the figure, or when the figure
// is for another month than today's (a request that crossed midnight UTC).
export function monthEstimate(month: MonthCost | null | undefined, today: string): MonthEstimate | null {
  if (!month || month.month !== today.slice(0, 7)) return null;
  const monthStart = `${month.month}-01`;
  const monthEnd = `${month.month}-${String(month.daysInMonth).padStart(2, '0')}`;
  const rate: EstimateDay[] = [];
  for (let day = Math.max(dayNumber(monthStart), dayNumber(today) - 1); day <= dayNumber(monthEnd); day++) {
    rate.push({ date: dateOf(day), cost: month.dailyRunRate });
  }
  return { monthStart, monthEnd, total: month.projected, spent: month.toDate, rate };
}
