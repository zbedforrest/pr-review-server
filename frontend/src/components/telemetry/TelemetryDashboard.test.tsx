import { describe, it, expect, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { TelemetryDashboard } from './TelemetryDashboard';

vi.mock('@/hooks/useTelemetryStats', () => ({
  useTelemetryStats: () => ({
    isLoading: false,
    data: {
      days: 7,
      total_events: 10,
      active_users: 2,
      by_action: [{ action: 'search', count: 10 }],
      by_day: [{ date: '2026-01-01', count: 10 }],
      top_searches: [
        {
          label: 'acme/example/very_long_unbroken_search_term_' + 'x'.repeat(120),
          count: 4,
        },
      ],
      top_prs: [{ owner: 'acme', repo: 'example', number: 42, count: 3 }],
    },
  }),
}));

describe('TelemetryDashboard', () => {
  it('allows long unbroken search terms to wrap instead of overflowing sideways', () => {
    const longTerm = 'acme/example/very_long_unbroken_search_term_' + 'x'.repeat(120);
    render(<TelemetryDashboard />);

    const termEl = screen.getByText(longTerm);
    const termStyle = getComputedStyle(termEl);
    expect(termStyle.minWidth).toBe('0px');
    expect(termStyle.overflowWrap).toBe('anywhere');

    const countEl = termEl.nextElementSibling as HTMLElement;
    expect(countEl).not.toBeNull();
    expect(getComputedStyle(countEl).flexShrink).toBe('0');
  });
});
