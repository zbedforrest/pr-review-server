import type { ReviewQualityDay } from '@/api/telemetry';

export interface QualityBucket {
  start: string;
  good: number;
  ok: number;
  bad: number;
  total: number;
  goodPct: number;
  badPct: number;
}

const DAY_MS = 24 * 60 * 60 * 1000;

export function dayToMs(date: string): number {
  const [y, m, d] = date.split('-').map(Number);
  return Date.UTC(y, m - 1, d);
}

function weekStart(date: string): string {
  const ms = dayToMs(date);
  const sinceMonday = (new Date(ms).getUTCDay() + 6) % 7;
  return new Date(ms - sinceMonday * DAY_MS).toISOString().slice(0, 10);
}

/** Sums daily counts into weeks that start on Monday (UTC), oldest first. */
export function weeklyBuckets(days: ReviewQualityDay[], kind: string): QualityBucket[] {
  const byWeek = new Map<string, QualityBucket>();
  for (const d of days) {
    if (kind !== 'all' && d.kind !== kind) continue;
    const start = weekStart(d.date);
    const b = byWeek.get(start) ?? { start, good: 0, ok: 0, bad: 0, total: 0, goodPct: 0, badPct: 0 };
    b.good += d.good;
    b.ok += d.ok;
    b.bad += d.bad;
    byWeek.set(start, b);
  }
  const out = [...byWeek.values()].sort((a, b) => a.start.localeCompare(b.start));
  for (const b of out) {
    b.total = b.good + b.ok + b.bad;
    b.goodPct = b.total ? (100 * b.good) / b.total : 0;
    b.badPct = b.total ? (100 * b.bad) / b.total : 0;
  }
  return out.filter((b) => b.total > 0);
}
