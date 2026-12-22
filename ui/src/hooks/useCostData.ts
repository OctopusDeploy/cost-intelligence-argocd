import { useCallback, useEffect, useState } from 'react';
import api, { AppContext, CostData, CostTrend, DailyCost, MonthCost } from '../utils/api';
import { addDays } from '../utils/ranges';
import { utcDay } from '../utils/monthEstimate';

type HistoryScope = 'application' | 'namespace';

export interface UseCostDataResult {
  loading: boolean;
  error: string | null;
  data: CostData | null;
  trend: CostTrend | null;
  dailyCosts: DailyCost[] | null;
  // The calendar month so far and projected, null until known or without history.
  month: MonthCost | null;
  // What the daily and month figures cover, as the service answered. Null until known.
  dailyScope: HistoryScope | null;
  monthScope: HistoryScope | null;
  refetch: () => Promise<void>;
}

export interface CostDataOptions {
  // How often to refresh, in milliseconds. Default 30 seconds.
  interval?: number;
  // Whether the caller shows the trend answer. Default true.
  trend?: boolean;
  // Whether the caller shows today's daily cost. Without it the series ends yesterday, which the
  // service answers from storage without asking the cost backend. Default true.
  today?: boolean;
}

type Needs = { trend: boolean; today: boolean };
type Snapshot = Omit<UseCostDataResult, 'refetch'>;

const DAILY_DAYS = 30;
const EMPTY: Snapshot = { loading: false, error: null, data: null, trend: null, dailyCosts: null, month: null, dailyScope: null, monthScope: null };

interface Subscriber {
  notify: () => void;
  intervalMs: number;
  needs: Needs;
}

interface Entry {
  appName: string;
  appCtx: AppContext | undefined;
  snapshot: Snapshot;
  subscribers: Set<Subscriber>;
  timer: ReturnType<typeof setInterval> | null;
  timerMs: number;
  // What the last successful load asked for, and when it finished.
  fetched: Needs | null;
  fetchedAt: number;
  inflight: Promise<void> | null;
  inflightSince: number;
  generation: number;
}

// Every component of an application page that shows its cost reads the same entry, so the page asks
// the service once per refresh, whoever is on it: one timer per application, started with its first
// subscriber and stopped after its last, like the shared theme poll in useTheme.
const STALE_LOAD_MS = 60_000;

const entries = new Map<string, Entry>();

const keyOf = (appName: string, appCtx: AppContext | undefined) => `${appCtx?.namespace ?? ''}/${appCtx?.project ?? ''}/${appName}`;

const needsOf = (entry: Entry): Needs => {
  const all = [...entry.subscribers];
  return { trend: all.some(s => s.needs.trend), today: all.some(s => s.needs.today) };
};

const covers = (fetched: Needs | null, needs: Needs) => fetched !== null && (fetched.trend || !needs.trend) && (fetched.today || !needs.today);

// seenBy is what an entry shows a subscriber: data that was loaded for others and lacks what this one
// shows (another component's shorter daily series, a trend from an earlier visit) is not passed on.
function seenBy(entry: Entry | undefined, needs: Needs): Snapshot {
  if (!entry) return EMPTY;
  if (entry.fetched === null || covers(entry.fetched, needs)) return entry.snapshot;
  return { ...EMPTY, loading: true, error: entry.snapshot.error };
}

function publish(entry: Entry, change: Partial<Snapshot>): void {
  entry.snapshot = { ...entry.snapshot, ...change };
  for (const subscriber of [...entry.subscribers]) subscriber.notify();
}

type DailyAnswer = Awaited<ReturnType<typeof api.getDailyCosts>>;
type MonthAnswer = Awaited<ReturnType<typeof api.getMonthCost>> | undefined;

function changeFrom(data: Snapshot['data'], trend: Snapshot['trend'], daily: DailyAnswer, monthAnswer: MonthAnswer): Partial<Snapshot> {
  const change: Partial<Snapshot> = {
    loading: false,
    data,
    trend,
    dailyCosts: daily?.dailyCosts ?? null,
    dailyScope: daily?.scope ?? null,
  };
  if (monthAnswer !== undefined) {
    change.month = monthAnswer?.available ? (monthAnswer.month ?? null) : null;
    change.monthScope = monthAnswer?.scope ?? null;
  }
  return change;
}

async function loadOnce(entry: Entry, generation: number): Promise<boolean> {
  const needs = needsOf(entry);
  const { appName, appCtx } = entry;
  publish(entry, { loading: true, error: null });
  try {
    const [data, trend, daily, monthAnswer] = await Promise.all([
      api.getLatestCost(appName, appCtx),
      needs.trend ? api.getCostTrend(appName, DAILY_DAYS, appCtx) : Promise.resolve(entry.snapshot.trend),
      api.getDailyCosts(appName, needs.today ? DAILY_DAYS : { from: addDays(utcDay(), 1 - DAILY_DAYS), to: addDays(utcDay(), -1) }, appCtx),
      // The month is an addition: an older service without the route must not break the rest.
      api.getMonthCost(appName, appCtx).catch(() => undefined),
    ]);
    const change = changeFrom(data, trend, daily, monthAnswer);
    if (entry.generation !== generation) return false;
    entry.fetched = needs;
    entry.fetchedAt = Date.now();
    publish(entry, change);
    return true;
  } catch (err) {
    if (entry.generation !== generation) return false;
    // The last good data stays.
    publish(entry, { loading: false, error: err instanceof Error ? err.message : 'Failed to fetch cost data' });
    return false;
  }
}

// load fetches what the subscribers on the page need together. A subscriber that joins while a load
// runs and needs more than it asks for gets a second load right after.
function load(entry: Entry): Promise<void> {
  // A request that never answers must not stop every later refresh: after STALE_LOAD_MS a new load
  // replaces it, and the old one's late answer is ignored.
  if (entry.inflight && Date.now() - entry.inflightSince < STALE_LOAD_MS) return entry.inflight;
  const generation = ++entry.generation;
  entry.inflightSince = Date.now();
  const run = async () => {
    while (entry.subscribers.size > 0 && entry.generation === generation) {
      const succeeded = await loadOnce(entry, generation);
      if (!succeeded || covers(entry.fetched, needsOf(entry))) break;
    }
  };
  const current = run().finally(() => {
    if (entry.generation === generation) entry.inflight = null;
  });
  entry.inflight = current;
  return entry.inflight;
}

// schedule runs the entry's timer at the shortest interval its subscribers ask for.
function schedule(entry: Entry): void {
  if (entry.subscribers.size === 0) {
    if (entry.timer) clearInterval(entry.timer);
    entry.timer = null;
    return;
  }
  const ms = Math.min(...[...entry.subscribers].map(s => s.intervalMs));
  if (entry.timer && entry.timerMs === ms) return;
  if (entry.timer) clearInterval(entry.timer);
  entry.timerMs = ms;
  entry.timer = setInterval(() => void load(entry), ms);
}

function subscribe(appName: string, appCtx: AppContext | undefined, subscriber: Subscriber): () => void {
  const key = keyOf(appName, appCtx);
  let entry = entries.get(key);
  if (!entry) {
    entry = { appName, appCtx, snapshot: EMPTY, subscribers: new Set(), timer: null, timerMs: 0, fetched: null, fetchedAt: 0, inflight: null, inflightSince: 0, generation: 0 };
    entries.set(key, entry);
  }
  const joined = entry;
  joined.subscribers.add(subscriber);
  joined.appCtx = appCtx;
  schedule(joined);
  subscriber.notify();
  // Components mounted by one render subscribe one after the other: waiting a microtask lets the load
  // ask for what all of them need. Data another component loaded a moment ago, with what this one
  // needs, is not fetched again.
  void Promise.resolve().then(() => {
    if (!joined.subscribers.has(subscriber)) return;
    const fresh = covers(joined.fetched, needsOf(joined)) && Date.now() - joined.fetchedAt < subscriber.intervalMs;
    if (!fresh) void load(joined);
  });
  return () => {
    joined.subscribers.delete(subscriber);
    schedule(joined);
    if (joined.subscribers.size === 0 && entries.get(key) === joined) entries.delete(key);
  };
}

export const useCostData = (appName: string | undefined, appCtx: AppContext | undefined, options: CostDataOptions = {}): UseCostDataResult => {
  const { interval = 30000, trend = true, today = true } = options;
  const [snapshot, setSnapshot] = useState<Snapshot>(EMPTY);

  useEffect(() => {
    if (!appName) {
      setSnapshot(EMPTY);
      return undefined;
    }
    const key = keyOf(appName, appCtx);
    const subscriber: Subscriber = {
      notify: () => setSnapshot(seenBy(entries.get(key), { trend, today })),
      intervalMs: interval,
      needs: { trend, today },
    };
    return subscribe(appName, appCtx, subscriber);
  }, [appName, appCtx, interval, trend, today]);

  const refetch = useCallback(async () => {
    if (!appName) return;
    const entry = entries.get(keyOf(appName, appCtx));
    if (entry) await load(entry);
  }, [appName, appCtx]);

  return { ...snapshot, refetch };
};
