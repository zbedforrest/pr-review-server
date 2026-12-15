import { cleanup, fireEvent, render } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StatusBar } from './StatusBar';
import type { ServerStatus } from '@/types/status';

const useStatusMock = vi.fn();

vi.mock('@/hooks/useStatus', () => ({
  useStatus: () => useStatusMock(),
}));

describe('StatusBar', () => {
  const makeStatus = (partial: Partial<ServerStatus> = {}): ServerStatus => ({
    uptime_seconds: 60,
    server_time_unix: 1000,
    server_started_at_unix: 940,
    reviewer_running: false,
    reviewer_duration_seconds: 0,
    reviewer_started_at_unix: null,
    counts: { completed: 13, generating: 1, pending: 1082, error: 0 },
    recent_completions: [],
    missing_metadata_count: 0,
    timestamp: 1000,
    seconds_until_next_poll: 30,
    next_poll_at_unix: 1030,
    rate_limit: {
      remaining: 4999,
      limit: 5000,
      reset_at: '2026-04-15T12:00:00Z',
      is_limited: false,
      error: '',
      graphql_remaining: 11660,
      graphql_limit: 12500,
      graphql_reset_at: '2026-04-15T12:00:00Z',
    },
    ...partial,
  });

  beforeEach(() => {
    useStatusMock.mockReturnValue({ data: makeStatus(), isLoading: false, error: null });
  });

  afterEach(() => {
    cleanup();
  });

  it('reports the clicked status', () => {
    const onStatusCountClick = vi.fn();
    const { getByText } = render(<StatusBar onStatusCountClick={onStatusCountClick} />);

    fireEvent.click(getByText('13 completed'));
    expect(onStatusCountClick).toHaveBeenCalledWith('completed');

    fireEvent.click(getByText('1 generating'));
    expect(onStatusCountClick).toHaveBeenCalledWith('generating');
  });

  it('marks the open status as pressed', () => {
    const { getByText } = render(
      <StatusBar onStatusCountClick={vi.fn()} activeStatusCount="completed" />
    );

    expect(getByText('13 completed').getAttribute('aria-pressed')).toBe('true');
    expect(getByText('1 generating').getAttribute('aria-pressed')).toBe('false');
  });

  it('leaves pending unclickable and the counts as plain text without a handler', () => {
    const { container, queryByText } = render(<StatusBar />);

    expect(container.querySelectorAll('.status-bar__count-btn').length).toBe(0);
    expect(queryByText(/13 completed, 1 generating, 1082 pending/)).toBeTruthy();
  });

  it('hides Next Poll when polling is disabled', () => {
    useStatusMock.mockReturnValue({
      data: makeStatus({
        seconds_until_next_poll: null,
        next_poll_at_unix: null,
      }),
      isLoading: false,
      error: null,
    });

    const { queryByText } = render(<StatusBar />);

    expect(queryByText('Next Poll:')).toBeNull();
  });

  it('lists dependencies with their failure rates and counts the ones the server marks alerting', () => {
    useStatusMock.mockReturnValue({
      data: makeStatus({
        dependencies: [
          { dependency: 'gcs', calls_1h: 0, failure_rate_1h: 0, calls_24h: 12, failure_rate_24h: 0, top_codes: [] },
          {
            dependency: 'jev', calls_1h: 4, failure_rate_1h: 0.5, calls_24h: 4, failure_rate_24h: 0.5,
            top_codes: [{ code: 'http_429', count: 2 }], alerting: true,
          },
          {
            dependency: 'openrouter_finder', calls_1h: 40, failure_rate_1h: 0.3, calls_24h: 400, failure_rate_24h: 0.125,
            top_codes: [{ code: 'deadline_exceeded', count: 30 }, { code: 'agent_failed', count: 20 }], alerting: false,
          },
        ],
      }),
      isLoading: false,
      error: null,
    });
    const { getByText, getAllByRole } = render(<StatusBar />);
    expect(getByText('Dependencies: 1 failing')).toBeTruthy();
    const rows = getAllByRole('row', { hidden: true }).map((row) => row.textContent);
    expect(rows).toEqual(['Name1h24hTop code', 'gcs-0.0%', 'jev50.0%50.0%http_429', 'openrouter_finder30.0%12.5%deadline_exceeded']);
  });

  it('shows no dependency item when the server reports none', () => {
    const { queryByText } = render(<StatusBar />);
    expect(queryByText(/Dependencies:/)).toBeNull();
  });
});
