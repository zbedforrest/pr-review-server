import { render, screen, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { ReviewQualityPanel } from './ReviewQualityPanel';

const now = Date.UTC(2026, 2, 20);
const data = {
  days: [
    { date: '2026-03-09', kind: 'inline', good: 3, ok: 1, bad: 1 },
    { date: '2026-03-16', kind: 'inline', good: 4, ok: 0, bad: 0 },
  ],
  releases: [
    { revision: 'svc-00001-aaa', first_seen_at: '2026-03-10T08:30:00Z' },
    { revision: 'svc-00002-bbb', first_seen_at: '2026-03-17T19:05:00Z' },
  ],
};

vi.mock('@/hooks/useReviewQuality', () => ({
  useReviewQuality: () => ({ data, isLoading: false, isError: false, dataUpdatedAt: now }),
}));

describe('ReviewQualityPanel', () => {
  it('keeps a release from the Monday-snapped start of the window and marks the active filters', () => {
    data.releases.unshift({ revision: 'svc-00000-old', first_seen_at: '2025-12-15T10:00:00Z' });
    render(<ReviewQualityPanel />);
    data.releases.shift();
    expect(screen.getByText('Releases (3)')).toBeTruthy();
    expect(screen.getByRole('button', { name: '90d' }).getAttribute('aria-pressed')).toBe('true');
    expect(screen.getByRole('button', { name: '30d' }).getAttribute('aria-pressed')).toBe('false');
  });

  it('lists every release in text, newest first', () => {
    render(<ReviewQualityPanel />);
    const list = screen.getByText('Releases (2)').closest('details') as HTMLElement;
    const rows = within(list).getAllByRole('row', { hidden: true }).slice(1);
    expect(rows.map((r) => r.textContent)).toEqual([
      'svc-00002-bbb2026-03-17 19:05',
      'svc-00001-aaa2026-03-10 08:30',
    ]);
  });
});
