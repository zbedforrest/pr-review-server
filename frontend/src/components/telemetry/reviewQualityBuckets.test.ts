import { describe, expect, it } from 'vitest';
import { weeklyBuckets } from './reviewQualityBuckets';

const days = [
  { date: '2026-03-02', kind: 'inline', good: 2, ok: 1, bad: 1 },
  { date: '2026-03-08', kind: 'reply', good: 0, ok: 4, bad: 0 },
  { date: '2026-03-09', kind: 'inline', good: 1, ok: 0, bad: 1 },
  { date: '2026-03-01', kind: 'inline', good: 0, ok: 0, bad: 2 },
];

describe('weeklyBuckets', () => {
  it('groups Monday to Sunday and computes shares', () => {
    const got = weeklyBuckets(days, 'all');
    expect(got.map((b) => b.start)).toEqual(['2026-02-23', '2026-03-02', '2026-03-09']);
    expect(got[1]).toMatchObject({ good: 2, ok: 5, bad: 1, total: 8, goodPct: 25, badPct: 12.5 });
    expect(got[0].badPct).toBe(100);
  });

  it('filters by comment kind and drops empty weeks', () => {
    const got = weeklyBuckets(days, 'reply');
    expect(got).toHaveLength(1);
    expect(got[0]).toMatchObject({ start: '2026-03-02', total: 4, badPct: 0 });
  });
});
