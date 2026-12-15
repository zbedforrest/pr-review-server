import { useEffect, useMemo, useState } from 'react';
import { useStatus } from '@/hooks/useStatus';
import { formatUptime } from '@/utils/formatUptime';
import { formatTime } from '@/utils/formatDate';
import { deriveStatusTimes } from '@/utils/statusTime';
import type { StatusPanelFilter } from '@/types/status';

interface StatusBarProps {
  connectionStatus?: 'connected' | 'disconnected' | 'connecting';
  /**
   * Called with the clicked status. Without this the counts stay plain text,
   * so the bar still renders anywhere it's reused.
   */
  onStatusCountClick?: (status: StatusPanelFilter) => void;
  /** Status whose panel is currently open, if any. */
  activeStatusCount?: StatusPanelFilter | null;
}

export function StatusBar({
  connectionStatus = 'connecting',
  onStatusCountClick,
  activeStatusCount = null,
}: StatusBarProps) {
  const { data: status, isLoading, error } = useStatus();
  const [nowMs, setNowMs] = useState(() => Date.now());

  useEffect(() => {
    const interval = setInterval(() => {
      setNowMs(Date.now());
    }, 1000);

    return () => clearInterval(interval);
  }, []);

  const derivedTimes = useMemo(
    () => (status && status.snapshot_received_at_ms
      ? deriveStatusTimes(status, nowMs, status.snapshot_received_at_ms)
      : null),
    [status, nowMs]
  );

  const getConnectionBadge = () => {
    switch (connectionStatus) {
      case 'connected':
        return <span className="status-bar__badge status-bar__badge--connected">Live</span>;
      case 'disconnected':
        return <span className="status-bar__badge status-bar__badge--disconnected">Offline</span>;
      case 'connecting':
      default:
        return <span className="status-bar__badge status-bar__badge--connecting">Connecting...</span>;
    }
  };

  const renderCount = (status: StatusPanelFilter, count: number) => {
    const text = `${count} ${status}`;
    if (!onStatusCountClick) return text;

    const active = activeStatusCount === status;
    return (
      <button
        type="button"
        className={`status-bar__count-btn ${active ? 'status-bar__count-btn--active' : ''}`}
        aria-pressed={active}
        title={`${active ? 'Hide' : 'Show'} ${status} PRs`}
        onClick={() => onStatusCountClick(status)}
      >
        {text}
      </button>
    );
  };

  if (isLoading) {
    return (
      <div className="status-bar">
        <div className="status-bar__item">
          <span className="status-bar__label">Status:</span>
          <span className="status-bar__value">Loading...</span>
        </div>
      </div>
    );
  }

  if (error) {
    return (
      <div className="status-bar status-bar--error">
        <div className="status-bar__item">
          <span className="status-bar__label">Status:</span>
          <span className="status-bar__value">Error loading status</span>
        </div>
      </div>
    );
  }

  if (!status) return null;

  const { counts, rate_limit, reviewer_running } = status;
  const dependencies = status.dependencies ?? [];
  const failing = dependencies.filter((d) => d.calls_1h >= 20 && d.failure_rate_1h >= 0.25).length;
  const formatRate = (rate: number) => `${(rate * 100).toFixed(1)}%`;
  const uptimeSeconds = derivedTimes?.uptimeSeconds ?? status.uptime_seconds;
  const nextPollSeconds = derivedTimes?.nextPollSeconds ?? status.seconds_until_next_poll;

  return (
    <div className="status-bar status-bar--running">
      <div className="status-bar__item">
        <span className="status-bar__label">WS:</span>
        <span className="status-bar__value">
          {getConnectionBadge()}
        </span>
      </div>

      <div className="status-bar__item">
        <span className="status-bar__label">Status:</span>
        <span className="status-bar__value status-bar__value--running">
          🟢 Running
        </span>
      </div>

      <div className="status-bar__item">
        <span className="status-bar__label">PRs:</span>
        <span className="status-bar__value status-bar__value--counts">
          {renderCount('completed', counts.completed)}, {renderCount('generating', counts.generating)},{' '}
          {counts.pending} pending
          {counts.error > 0 && <span className="status-bar__error">, {counts.error} errors</span>}
        </span>
      </div>

      {reviewer_running && (
        <div className="status-bar__item">
          <span className="status-bar__label">Reviewer:</span>
          <span className="status-bar__value">🔄 Running</span>
        </div>
      )}

      {nextPollSeconds !== null && (
        <div className="status-bar__item">
          <span className="status-bar__label">Next Poll:</span>
          <span className="status-bar__value">{nextPollSeconds}s</span>
        </div>
      )}

      {uptimeSeconds !== undefined && (
        <div className="status-bar__item">
          <span className="status-bar__label">Uptime:</span>
          <span className="status-bar__value">{formatUptime(uptimeSeconds)}</span>
        </div>
      )}

      {rate_limit && (
        <div className="status-bar__item">
          <span className="status-bar__label">REST:</span>
          <span className="status-bar__value">
            {rate_limit.remaining}/{rate_limit.limit}
            {rate_limit.reset_at && ` (resets ${formatTime(rate_limit.reset_at)})`}
          </span>
        </div>
      )}

      {rate_limit && rate_limit.graphql_limit > 0 && (
        <div className="status-bar__item">
          <span className="status-bar__label">GraphQL:</span>
          <span className="status-bar__value">
            {rate_limit.graphql_remaining}/{rate_limit.graphql_limit}
            {rate_limit.graphql_reset_at && ` (resets ${formatTime(rate_limit.graphql_reset_at)})`}
          </span>
        </div>
      )}

      {dependencies.length > 0 && (
        <details className="status-bar__deps">
          <summary className="status-bar__label">
            Dependencies: {failing > 0 ? `${failing} failing` : 'ok'}
          </summary>
          <table className="status-bar__deps-table">
            <thead>
              <tr><th>Name</th><th>1h</th><th>24h</th><th>Top code</th></tr>
            </thead>
            <tbody>
              {dependencies.map((d) => (
                <tr key={d.dependency}>
                  <td>{d.dependency}</td>
                  <td>{d.calls_1h > 0 ? formatRate(d.failure_rate_1h) : '-'}</td>
                  <td>{formatRate(d.failure_rate_24h)}</td>
                  <td>{d.top_codes[0]?.code ?? ''}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </details>
      )}
    </div>
  );
}
