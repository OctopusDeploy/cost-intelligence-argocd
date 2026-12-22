import React from 'react';
import { act, cleanup, render, renderHook, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppCostStatus } from './AppCostStatus';
import { CostPanel } from './CostPanel';
import { useCostData } from '../hooks/useCostData';

const NOW = '2026-12-22T10:00:00Z';
const MINUTE = 60_000;

const application = { metadata: { name: 'web', namespace: 'argocd' }, spec: { project: 'default' } };
const appCtx = { name: 'web', namespace: 'argocd', project: 'default' };

const ANSWERS: Record<string, unknown> = {
  actual: { scope: 'application', totalMonthlyCost: 100 },
  trend: { trend: [], count: 0 },
  daily: { scope: 'application', dailyCosts: [] },
  month: { scope: 'application', available: false },
};

let failing = false;
let hanging = false;
let requests: URL[] = [];

// The route after /api/cost-analysis/web/, e.g. "daily".
const route = (url: URL) => url.pathname.split('/').pop();
const calls = (name: string) => requests.filter(url => route(url) === name);

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'setTimeout', 'clearTimeout', 'Date'] });
  vi.setSystemTime(new Date(NOW));
  failing = false;
  hanging = false;
  requests = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://argocd.test');
      requests.push(url);
      if (hanging) return new Promise<Response>(() => undefined);
      const answer = ANSWERS[route(url) ?? ''];
      if (answer === undefined) return new Response('{}', { status: 404 });
      if (failing) return new Response('{"error":"down"}', { status: 500 });
      return new Response(JSON.stringify(answer), { status: 200, headers: { 'Content-Type': 'application/json' } });
    })
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const settle = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });

describe('the requests of an application page', () => {
  it('asks the status item for what it shows only, and not for today from the cost backend', async () => {
    render(<AppCostStatus application={application} />);
    await settle();

    expect(calls('actual')).toHaveLength(1);
    expect(calls('month')).toHaveLength(1);
    // The trend is not shown, and the item leaves today out of its percentage.
    expect(calls('trend')).toHaveLength(0);
    const [daily, ...more] = calls('daily');
    expect(more).toHaveLength(0);
    expect(Object.fromEntries(daily.searchParams)).toEqual({ from: '2026-11-23', to: '2026-12-21' });
  });

  it('refreshes the status item every five minutes, not every minute', async () => {
    render(<AppCostStatus application={application} />);
    await settle();

    await settle(4 * MINUTE);
    expect(calls('actual')).toHaveLength(1);

    await settle(MINUTE);
    expect(calls('actual')).toHaveLength(2);
    expect(calls('month')).toHaveLength(2);
    expect(calls('daily')).toHaveLength(2);
  });

  it('keeps the last figure on screen when a refresh fails', async () => {
    render(<AppCostStatus application={application} />);
    await settle();
    expect(screen.getByText('$100.00')).toBeTruthy();

    failing = true;
    await settle(5 * MINUTE);

    expect(calls('actual')).toHaveLength(2);
    expect(screen.getByText('$100.00')).toBeTruthy();
  });

  it('loads the data once for the status item and the open tab together', async () => {
    render(
      <>
        <AppCostStatus application={application} />
        <CostPanel appName="web" appCtx={appCtx} />
      </>
    );
    await settle();

    for (const name of ['actual', 'trend', 'daily', 'month']) expect(calls(name), name).toHaveLength(1);

    await settle(30_000);
    for (const name of ['actual', 'trend', 'daily', 'month']) expect(calls(name), name).toHaveLength(2);
  });

  it('serves a status item that appears after the tab from the tab data', async () => {
    const { rerender } = render(<CostPanel appName="web" appCtx={appCtx} />);
    await settle();
    expect(calls('actual')).toHaveLength(1);

    rerender(
      <>
        <CostPanel appName="web" appCtx={appCtx} />
        <AppCostStatus application={application} />
      </>
    );
    await settle();

    expect(calls('actual')).toHaveLength(1);
    expect(calls('daily')).toHaveLength(1);
    expect(screen.getByText('MONTHLY COST')).toBeTruthy();
  });

  it('asks again when a request never answers', async () => {
    hanging = true;
    render(<AppCostStatus application={application} />);
    await settle();
    expect(calls('actual')).toHaveLength(1);

    hanging = false;
    await settle(5 * MINUTE);

    expect(calls('actual')).toHaveLength(2);
    expect(screen.getByText('$100.00')).toBeTruthy();
  });

  it('does not show the tab what the status item loaded for itself when the tab opens again', async () => {
    const { rerender } = render(
      <>
        <AppCostStatus application={application} />
        <CostPanel appName="web" appCtx={appCtx} />
      </>
    );
    await settle();
    rerender(<AppCostStatus application={application} />);
    await settle(5 * MINUTE);

    failing = true;
    const tab = renderHook(() => useCostData('web', appCtx));
    expect(tab.result.current.trend).toBeNull();
    expect(tab.result.current.dailyCosts).toBeNull();
    await settle();
    expect(tab.result.current.error).not.toBeNull();
    expect(tab.result.current.trend).toBeNull();
    expect(tab.result.current.dailyCosts).toBeNull();
  });
});
