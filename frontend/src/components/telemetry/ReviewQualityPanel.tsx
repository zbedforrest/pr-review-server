import { useEffect, useRef, useState } from 'react';
import { useReviewQuality } from '@/hooks/useReviewQuality';
import { dayToMs, weeklyBuckets, type QualityBucket } from './reviewQualityBuckets';
import './ReviewQualityPanel.scss';

const RANGES = [
  { label: '30d', days: 30 },
  { label: '90d', days: 90 },
  { label: '1y', days: 365 },
];
const KINDS = [
  { label: 'All', kind: 'all' },
  { label: 'Inline', kind: 'inline' },
  { label: 'Summary', kind: 'summary_note' },
  { label: 'Replies', kind: 'reply' },
];
const DEFAULT_W = 720;
const MIN_W = 480;
const H = 260;
const PAD = { left: 40, right: 64, top: 22, bottom: 28 };
const DAY_MS = 24 * 60 * 60 * 1000;

const pct = (v: number) => `${Math.round(v)}%`;

function describe(b: QualityBucket): string {
  return `Week of ${b.start}: ${b.total} graded, ${pct(b.goodPct)} good, ${pct(b.badPct)} bad`;
}

export function ReviewQualityPanel() {
  const [days, setDays] = useState(90);
  const [kind, setKind] = useState('all');
  const [hovered, setHovered] = useState<number | null>(null);
  const { data, isLoading, isError, dataUpdatedAt } = useReviewQuality(days);
  const rootRef = useRef<HTMLDivElement>(null);
  const [W, setW] = useState(DEFAULT_W);

  useEffect(() => {
    const el = rootRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(([entry]) => setW(Math.max(MIN_W, Math.floor(entry.contentRect.width))));
    observer.observe(el);
    return () => observer.disconnect();
  }, [isError]);

  if (isError) return null;

  const buckets = data ? weeklyBuckets(data.days, kind) : [];
  const end = dataUpdatedAt;
  const firstDay = Math.floor(end / DAY_MS) * DAY_MS - (days - 1) * DAY_MS;
  const start = firstDay - ((new Date(firstDay).getUTCDay() + 6) % 7) * DAY_MS;
  const x = (ms: number) =>
    PAD.left + ((Math.max(ms, start) - start) / (end - start)) * (W - PAD.left - PAD.right);
  const y = (v: number) => PAD.top + (1 - v / 100) * (H - PAD.top - PAD.bottom);
  const bx = (b: QualityBucket) => x(dayToMs(b.start));
  const follows = (i: number) => i > 0 && dayToMs(buckets[i].start) - dayToMs(buckets[i - 1].start) === 7 * DAY_MS;
  const line = (get: (b: QualityBucket) => number) =>
    buckets.map((b, i) => `${follows(i) ? 'L' : 'M'}${bx(b).toFixed(1)},${y(get(b)).toFixed(1)}`).join(' ');
  const hitWidth = Math.min(28, (7 * DAY_MS * (W - PAD.left - PAD.right)) / (end - start));
  const total = buckets.reduce((n, b) => n + b.total, 0);
  const good = buckets.reduce((n, b) => n + b.good, 0);
  const bad = buckets.reduce((n, b) => n + b.bad, 0);
  const last = buckets[buckets.length - 1];
  const endLabelNudge =
    last && Math.abs(y(last.goodPct) - y(last.badPct)) < 14 ? (last.goodPct >= last.badPct ? 8 : -8) : 0;
  const shown = hovered !== null && buckets[hovered] ? buckets[hovered] : last;
  const releases = (data?.releases ?? []).filter((r) => Date.parse(r.first_seen_at) >= start);

  return (
    <div className="review-quality" ref={rootRef}>
      <div className="review-quality__header">
        <h3>Comment quality</h3>
        <div className="review-quality__controls">
          <div className="review-quality__selector" role="group" aria-label="Comment kind">
            {KINDS.map((k) => (
              <button key={k.kind} className={kind === k.kind ? 'active' : ''} aria-pressed={kind === k.kind} onClick={() => setKind(k.kind)}>
                {k.label}
              </button>
            ))}
          </div>
          <div className="review-quality__selector" role="group" aria-label="Time range">
            {RANGES.map((r) => (
              <button key={r.days} className={days === r.days ? 'active' : ''} aria-pressed={days === r.days} onClick={() => setDays(r.days)}>
                {r.label}
              </button>
            ))}
          </div>
        </div>
      </div>

      {isLoading && <p className="review-quality__note">Loading comment quality...</p>}

      {data && buckets.length === 0 && (
        <p className="review-quality__note">No graded comments in this window yet.</p>
      )}

      {buckets.length > 0 && (
        <>
          <div className="review-quality__summary">
            <div className="review-quality__card">
              <span className="review-quality__card-value">{total}</span>
              <span className="review-quality__card-label">Comments graded</span>
            </div>
            <div className="review-quality__card">
              <span className="review-quality__card-value">{pct((100 * good) / total)}</span>
              <span className="review-quality__card-label">Good</span>
            </div>
            <div className="review-quality__card">
              <span className="review-quality__card-value">{pct((100 * bad) / total)}</span>
              <span className="review-quality__card-label">Bad</span>
            </div>
          </div>

          <div className="review-quality__legend">
            <span><i className="review-quality__swatch review-quality__swatch--good" />Good %</span>
            <span><i className="review-quality__swatch review-quality__swatch--bad" />Bad %</span>
            <span><i className="review-quality__swatch review-quality__swatch--release" />Release</span>
          </div>

          <svg
            className="review-quality__chart"
            viewBox={`0 0 ${W} ${H}`}
            role="img"
            aria-label="Share of good and bad comments per week, with releases marked"
            onMouseLeave={() => setHovered(null)}
          >
            {[0, 25, 50, 75, 100].map((v) => (
              <g key={v}>
                <line className="review-quality__grid" x1={PAD.left} x2={W - PAD.right} y1={y(v)} y2={y(v)} />
                <text className="review-quality__axis" x={PAD.left - 6} y={y(v) + 4} textAnchor="end">{v}%</text>
              </g>
            ))}
            {releases.map((r) => (
              <g key={r.revision}>
                <title>{`${r.revision}, first live ${r.first_seen_at.slice(0, 10)}`}</title>
                <line
                  className="review-quality__release"
                  x1={x(Date.parse(r.first_seen_at))}
                  x2={x(Date.parse(r.first_seen_at))}
                  y1={PAD.top - 8}
                  y2={H - PAD.bottom}
                />
              </g>
            ))}
            <path className="review-quality__line review-quality__line--good" d={line((b) => b.goodPct)} />
            <path className="review-quality__line review-quality__line--bad" d={line((b) => b.badPct)} />
            {buckets.map((b, i) => (
              <g key={b.start}>
                <circle className="review-quality__dot review-quality__dot--good" cx={bx(b)} cy={y(b.goodPct)} r={hovered === i ? 6 : 4} />
                <circle className="review-quality__dot review-quality__dot--bad" cx={bx(b)} cy={y(b.badPct)} r={hovered === i ? 6 : 4} />
                <rect
                  className="review-quality__hit"
                  x={bx(b) - hitWidth / 2}
                  y={PAD.top}
                  width={hitWidth}
                  height={H - PAD.top - PAD.bottom}
                  tabIndex={0}
                  aria-label={describe(b)}
                  onMouseEnter={() => setHovered(i)}
                  onFocus={() => setHovered(i)}
                  onBlur={() => setHovered(null)}
                />
              </g>
            ))}
            <text className="review-quality__end-label" x={bx(last) + 10} y={y(last.goodPct) + 4 - endLabelNudge}>Good {pct(last.goodPct)}</text>
            <text className="review-quality__end-label" x={bx(last) + 10} y={y(last.badPct) + 4 + endLabelNudge}>Bad {pct(last.badPct)}</text>
            <text className="review-quality__axis" x={PAD.left} y={H - 8}>{new Date(start).toISOString().slice(0, 10)}</text>
            <text className="review-quality__axis" x={W - PAD.right} y={H - 8} textAnchor="end">today</text>
          </svg>

          <p className="review-quality__readout" aria-live="polite">{describe(shown)}</p>

          <details className="review-quality__table">
            <summary>Weekly numbers</summary>
            <table>
              <thead>
                <tr><th>Week of</th><th>Graded</th><th>Good</th><th>OK</th><th>Bad</th><th>Good %</th><th>Bad %</th></tr>
              </thead>
              <tbody>
                {buckets.map((b) => (
                  <tr key={b.start}>
                    <td>{b.start}</td><td>{b.total}</td><td>{b.good}</td><td>{b.ok}</td><td>{b.bad}</td>
                    <td>{pct(b.goodPct)}</td><td>{pct(b.badPct)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </details>

          {releases.length > 0 && (
            <details className="review-quality__table">
              <summary>Releases ({releases.length})</summary>
              <table>
                <thead>
                  <tr><th>Revision</th><th>First live (UTC)</th></tr>
                </thead>
                <tbody>
                  {[...releases].reverse().map((r) => (
                    <tr key={r.revision}>
                      <td>{r.revision}</td><td>{r.first_seen_at.slice(0, 16).replace('T', ' ')}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </details>
          )}

          <p className="review-quality__note">
            A model grades each posted comment once, usually the day after it is posted, so read the trend more than any single week.
            Weeks start on Monday (UTC).
          </p>
        </>
      )}
    </div>
  );
}
