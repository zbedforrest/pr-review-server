export interface StatusCounts {
  completed: number;
  generating: number;
  pending: number;
  error: number;
}

/**
 * The status-bar counts that are clickable, opening a PR table filtered to
 * that status. Pending is deliberately left out: it routinely runs to
 * thousands of PRs, which is a queue depth rather than a list worth reading.
 */
export type StatusPanelFilter = 'completed' | 'generating';

export interface RecentCompletion {
  number: number;
  repo: string;
  reviewed_at: string;
}

export interface RateLimitInfo {
  remaining: number;
  limit: number;
  reset_at: string;
  is_limited: boolean;
  error: string;
  graphql_remaining: number;
  graphql_limit: number;
  graphql_reset_at: string;
}

export interface WebhookStatus {
  deliveries_24h: number;
  last_delivery_at: string | null;
  intents_queued: number;
}

/** One outbound dependency: failure rates from the last hour and the last day. */
export interface DependencyStatus {
  dependency: string;
  calls_1h: number;
  failure_rate_1h: number;
  calls_24h: number;
  failure_rate_24h: number;
  top_codes: { code: string; count: number }[];
  /** True while the dependency meets its own alert rule on the server. */
  alerting?: boolean;
}

export interface ServerStatus {
  uptime_seconds: number;
  server_time_unix: number;
  server_started_at_unix: number;
  reviewer_running: boolean;
  reviewer_duration_seconds: number;
  reviewer_started_at_unix: number | null;
  counts: StatusCounts;
  recent_completions: RecentCompletion[];
  missing_metadata_count: number;
  timestamp: number;
  polling_enabled?: boolean;
  seconds_until_next_poll: number | null;
  next_poll_at_unix: number | null;
  rate_limit: RateLimitInfo;
  webhook?: WebhookStatus;
  dependencies?: DependencyStatus[];
  snapshot_received_at_ms?: number;
}
