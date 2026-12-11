import { apiGet } from './client';
import { sendWebSocketMessage } from '@/utils/websocket';

export interface TelemetryEventPayload {
  action: string;
  label?: string;
  pr_owner?: string;
  pr_repo?: string;
  pr_number?: number;
}

export interface TelemetryStats {
  total_events: number;
  active_users: number;
  by_action: { action: string; count: number }[];
  by_day: { date: string; count: number }[];
  top_searches: { label: string; count: number }[];
  top_prs: { owner: string; repo: string; number: number; count: number }[];
}

export async function trackEvents(events: TelemetryEventPayload[]): Promise<void> {
  sendWebSocketMessage({
    type: 'telemetry_batch',
    payload: { events },
  });
}

export async function fetchTelemetryStats(days: number): Promise<TelemetryStats> {
  return apiGet<TelemetryStats>(`/api/telemetry/stats?days=${days}`);
}

export interface ReviewQualityDay {
  date: string;
  kind: string;
  good: number;
  ok: number;
  bad: number;
}

export interface ReviewQuality {
  days: ReviewQualityDay[];
  releases: { revision: string; first_seen_at: string }[];
}

export async function fetchReviewQuality(days: number): Promise<ReviewQuality> {
  return apiGet<ReviewQuality>(`/api/telemetry/review-quality?days=${days}`);
}
