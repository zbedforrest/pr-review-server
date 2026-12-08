import { useQuery } from '@tanstack/react-query';
import { fetchReviewQuality } from '@/api/telemetry';

export function useReviewQuality(days: number) {
  return useQuery({
    queryKey: ['review-quality', days],
    queryFn: () => fetchReviewQuality(days),
    staleTime: 5 * 60 * 1000,
    retry: false,
  });
}
