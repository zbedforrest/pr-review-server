import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { PR, ReviewModelUse } from '@/types/pr';
import { ReviewLinkMenu } from './ReviewLinkMenu';

const useTelemetryMock = vi.fn();
vi.mock('@/hooks/useTelemetry', () => ({
  useTelemetry: () => useTelemetryMock(),
}));

const makePR = (partial: Partial<PR> = {}): PR => ({
  owner: 'test-org',
  repo: 'test-repo',
  number: 1,
  commit_sha: 'abc123',
  last_reviewed_at: '2026-04-15T12:00:00Z',
  review_html_path: 'review.html',
  github_url: 'https://github.com/test-org/test-repo/pull/1',
  review_url: '/reviews/review.html',
  status: 'completed',
  title: 'Example PR',
  author: 'alice',
  generating_since: null,
  approval_count: 0,
  my_review_status: '',
  draft: false,
  ci_state: 'unknown',
  ci_failed_checks: [],
  created_at: '2026-04-15T12:00:00Z',
  is_mine: false,
  via_teams: [],
  critical_count: 0,
  medium_count: 0,
  low_count: 0,
  notes: '',
  ...partial,
});

const badge = () => screen.queryByRole('img', { name: 'Verdict: request changes' });

const renderMenu = (overrides: Partial<React.ComponentProps<typeof ReviewLinkMenu>> = {}) => {
  const props = {
    pr: makePR(),
    reviewUrl: '/reviews/review.html',
    onTriggerReview: vi.fn(),
    reviewPending: false,
    publishAllowed: true,
    ...overrides,
  };
  render(<ReviewLinkMenu {...props} />);
  return props;
};

describe('ReviewLinkMenu verdict badge', () => {
  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
  });
  afterEach(() => cleanup());

  it('renders the red R badge when the verdict is request_changes', () => {
    renderMenu({ pr: makePR({ review_verdict: 'request_changes' }) });
    const el = badge();
    expect(el).toBeTruthy();
    expect(el?.textContent).toBe('R');
    expect(el?.className).toContain('review-menu__verdict-badge');
    // The View link itself is unchanged next to the badge.
    expect(screen.getByRole('link', { name: /view/i })).toBeTruthy();
  });

  it('renders no badge for an approve verdict', () => {
    renderMenu({ pr: makePR({ review_verdict: 'approve' }) });
    expect(badge()).toBeNull();
  });

  it('renders no badge for approve_suggestions', () => {
    renderMenu({ pr: makePR({ review_verdict: 'approve_suggestions' }) });
    expect(badge()).toBeNull();
  });

  it('renders no badge when the verdict is empty', () => {
    renderMenu({ pr: makePR({ review_verdict: '' }) });
    expect(badge()).toBeNull();
  });

  it('renders no badge when the verdict field is absent (older payloads)', () => {
    renderMenu({ pr: makePR() });
    expect(badge()).toBeNull();
  });

  it('renders no badge without a review URL even if the verdict is request_changes', () => {
    renderMenu({ pr: makePR({ review_verdict: 'request_changes' }), reviewUrl: '' });
    expect(badge()).toBeNull();
  });
});

describe('ReviewLinkMenu model-fallback badge', () => {
  const fallbackBadge = () =>
    screen.queryByRole('img', { name: 'Review generated on a fallback model' });

  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
  });
  afterEach(() => cleanup());

  it('renders the orange F badge when the review ran on a fallback model', () => {
    renderMenu({ pr: makePR({ model_fallback: true }) });
    const el = fallbackBadge();
    expect(el).toBeTruthy();
    expect(el?.textContent).toBe('F');
    expect(el?.className).toContain('review-menu__fallback-badge');
  });

  it('renders both badges when a fallback review requests changes', () => {
    renderMenu({ pr: makePR({ model_fallback: true, review_verdict: 'request_changes' }) });
    expect(fallbackBadge()).toBeTruthy();
    expect(badge()).toBeTruthy();
  });

  it('renders no F badge when the field is false or absent', () => {
    renderMenu({ pr: makePR({ model_fallback: false }) });
    expect(fallbackBadge()).toBeNull();
    cleanup();
    renderMenu({ pr: makePR() });
    expect(fallbackBadge()).toBeNull();
  });

  it('renders no F badge without a review URL', () => {
    renderMenu({ pr: makePR({ model_fallback: true }), reviewUrl: '' });
    expect(fallbackBadge()).toBeNull();
  });
});

describe('ReviewLinkMenu review-run metadata', () => {
  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
    vi.useFakeTimers();
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it('shows the model pipeline and short run ID in the review menu', () => {
    renderMenu({
      pr: makePR({
        review_run: {
          run_id: 'run-0123456789abcdef0123456789abcdef',
          html_path: 'runs/test-org/test-repo/1/abc123/run-0123456789abcdef0123456789abcdef.html',
          json_path: 'runs/test-org/test-repo/1/abc123/run-0123456789abcdef0123456789abcdef.json',
          started_at: '2026-08-18T12:00:00Z',
          completed_at: '2026-08-18T12:02:00Z',
          duration_ms: 120000,
          models: [
            {
              stage: 'first_pass',
              provider: 'google',
              backend: 'gemini_api',
              requested_model: 'gemini-3.1-pro-preview',
              serving_model_verified: false,
              fallback: false,
            },
            {
              stage: 'agent',
              provider: 'openrouter',
              backend: 'openrouter',
              requested_model: 'openai/gpt-5.6-sol',
              serving_model_verified: false,
              fallback: false,
            },
          ],
        },
      }),
    });

    fireEvent.mouseEnter(screen.getByRole('link', { name: /view/i }).parentElement!);
    act(() => vi.advanceTimersByTime(300));

    expect(screen.getByLabelText('Models used').textContent).toContain('gemini-3.1-pro-preview');
    expect(screen.getByLabelText('Models used').textContent).toContain('gpt-5.6-sol');
    const runLink = screen.getByRole('link', { name: 'Run 01234567 ↗' });
    expect(runLink.getAttribute('href')).toContain('/reviews/runs/test-org/test-repo/1/abc123/');
  });
});

describe('ReviewLinkMenu grouped model line', () => {
  let errorSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
    vi.useFakeTimers();
    errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    errorSpy.mockRestore();
  });

  const use = (stage: string, model: string, extra: Partial<ReviewModelUse> = {}): ReviewModelUse => ({
    stage, provider: 'openrouter', requested_model: model, serving_model_verified: false, fallback: false, ...extra,
  });

  const modelsLine = (models: ReviewModelUse[]) => {
    renderMenu({
      pr: makePR({
        review_run: {
          run_id: 'run-0123456789abcdef0123456789abcdef',
          started_at: '2026-12-01T12:00:00Z',
          completed_at: '2026-12-01T12:02:00Z',
          duration_ms: 120000,
          models,
        },
      }),
    });
    fireEvent.mouseEnter(screen.getByRole('link', { name: /view/i }).parentElement!);
    act(() => vi.advanceTimersByTime(300));
    return screen.getByLabelText('Models used');
  };

  const duplicateKeyWarnings = () =>
    errorSpy.mock.calls.filter((args: unknown[]) => String(args[0]).includes('same key'));

  it('collapses parallel finder runs and labels each stage without arrows', () => {
    const line = modelsLine([
      use('agent', 'acme/flash'),
      use('agent', 'acme/flash'),
      use('agent', 'acme/flash'),
      use('agent', 'acme/flash'),
      use('ensemble_merge', 'acme/opus'),
      use('verify_agent', 'acme/opus'),
      use('quality_gate', 'acme/fable'),
    ]);
    expect(line.textContent).toBe(
      'Modelsfinders flash\u00a0×4 · merge opus · verify agent opus · quality gate fable'
    );
    expect(line.textContent).not.toContain('→');
    expect(line.querySelectorAll('.review-menu__model')).toHaveLength(4);
    expect(duplicateKeyWarnings()).toEqual([]);
  });

  it('keeps the arrow when a stage was retried on another model', () => {
    const line = modelsLine([
      use('ensemble_merge', 'acme/opus'),
      use('ensemble_merge', 'acme/fable'),
      use('quality_gate', 'acme/flash'),
    ]);
    expect(line.textContent).toBe('Modelsmerge opus → fable · quality gate flash');
    expect(duplicateKeyWarnings()).toEqual([]);
  });

  it('keeps the verify and verify agent stages apart', () => {
    const line = modelsLine([use('verify', 'acme/flash'), use('verify_agent', 'acme/opus')]);
    expect(line.textContent).toBe('Modelsverify flash · verify agent opus');
  });

  it('lists parallel finders on different models without an arrow', () => {
    const line = modelsLine([
      use('agent', 'acme/flash'),
      use('agent', 'acme/flash'),
      use('agent', 'acme/opus'),
      use('quality_gate', 'acme/fable'),
    ]);
    expect(line.textContent).toBe('Modelsfinders flash\u00a0×2, opus · quality gate fable');
  });

  it('shows requested and served models for an entry flagged as a fallback', () => {
    const line = modelsLine([
      use('first_pass', 'acme/flash'),
      use('agent', 'acme/fable', { served_model: 'acme/opus', serving_model_verified: true, fallback: true }),
    ]);
    expect(line.textContent).toBe('Modelsfirst pass flash · agent fable → opus');
  });

  it('renders a single entry as the bare model name', () => {
    const line = modelsLine([use('agent', 'acme/fable')]);
    expect(line.textContent).toBe('Modelsfable');
    const models = line.querySelectorAll('.review-menu__model');
    expect(models).toHaveLength(1);
    expect(models[0].innerHTML).toBe('fable');
    expect(models[0].getAttribute('title')).toBe('agent: requested acme/fable; serving model not reported');
    expect(duplicateKeyWarnings()).toEqual([]);
  });
});

describe('ReviewLinkMenu profile and cost', () => {
  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
    vi.useFakeTimers();
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  const openMenu = () => {
    fireEvent.mouseEnter(screen.getByRole('link', { name: /view/i }).parentElement!);
    act(() => vi.advanceTimersByTime(300));
  };

  it('shows the profile and cost beside the model list', () => {
    renderMenu({
      pr: makePR({
        review_run: {
          run_id: 'run-0123456789abcdef0123456789abcdef',
          started_at: '2026-09-18T12:00:00Z',
          completed_at: '2026-09-18T12:02:00Z',
          duration_ms: 120000,
          profile: 'lite',
          profile_label: 'Lite',
          models: [
            {
              stage: 'first_pass', provider: 'openrouter', requested_model: 'openai/gpt-5.6-sol',
              serving_model_verified: false, fallback: false, cost_usd: 0.1,
            },
            {
              stage: 'agent', provider: 'anthropic', backend: 'claude', requested_model: 'claude-fable-5-1',
              served_model: 'claude-fable-5-1', serving_model_verified: true, fallback: false, cost_usd: 0.4321,
            },
          ],
        },
      }),
    });
    openMenu();
    const meta = screen.getByLabelText('Review profile');
    expect(meta.textContent).toBe('Profile Lite · $0.53');
    expect(within(meta).getByText('$0.53').getAttribute('title')).toContain('all stages');
    expect(screen.getByLabelText('Models used').textContent).toContain('claude-fable-5-1');
  });

  it('omits the profile line for a legacy run without profile or cost', () => {
    renderMenu({
      pr: makePR({
        review_run: {
          run_id: 'run-0123456789abcdef0123456789abcdef',
          started_at: '2026-09-18T12:00:00Z',
          completed_at: '2026-09-18T12:02:00Z',
          duration_ms: 120000,
          models: [{ stage: 'agent', provider: 'anthropic', requested_model: 'claude-fable-5', serving_model_verified: false, fallback: false }],
        },
      }),
    });
    openMenu();
    expect(screen.queryByLabelText('Review profile')).toBeNull();
  });
});

describe('ReviewLinkMenu regenerate action', () => {
  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
    vi.useFakeTimers();
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  // The panel opens off hover timers on the anchor span wrapping the View link.
  const openPanel = () => {
    const anchor = screen.getByRole('link', { name: /view/i }).parentElement!;
    fireEvent.mouseEnter(anchor);
    act(() => {
      vi.advanceTimersByTime(300);
    });
  };

  const postItem = () =>
    screen.getByRole('menuitem', { name: /regenerate and post pr comment/i }) as HTMLButtonElement;
  const dashboardItem = () =>
    screen.getByRole('menuitem', { name: /regenerate review HTML only/i }) as HTMLButtonElement;

  it('exposes post-to-PR and dashboard-only regenerate items in the hover panel', () => {
    renderMenu();
    openPanel();
    expect(postItem()).toBeTruthy();
    expect(dashboardItem()).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: /^🔄 regenerate review$/i })).toBeNull();
  });

  it('calls onTriggerReview(true) and closes the panel from the post item', () => {
    const { onTriggerReview } = renderMenu();
    openPanel();
    fireEvent.click(postItem());
    expect(onTriggerReview).toHaveBeenCalledTimes(1);
    expect(onTriggerReview).toHaveBeenCalledWith(true);
    expect(screen.queryByRole('menu')).toBeNull();
  });

  it('calls onTriggerReview(false) and closes the panel from the dashboard-only item', () => {
    const { onTriggerReview } = renderMenu();
    openPanel();
    fireEvent.click(dashboardItem());
    expect(onTriggerReview).toHaveBeenCalledWith(false);
    expect(screen.queryByRole('menu')).toBeNull();
  });

  it('disables both items while the trigger is pending', () => {
    renderMenu({ reviewPending: true });
    openPanel();
    expect(postItem().disabled).toBe(true);
    expect(dashboardItem().disabled).toBe(true);
  });

  it('disables both items while the PR is already generating', () => {
    renderMenu({ pr: makePR({ status: 'agent_reviewing' }) });
    openPanel();
    expect(postItem().disabled).toBe(true);
    expect(dashboardItem().disabled).toBe(true);
  });

  it('disables only the post item, with the pilot title, when the author is not in the pilot', () => {
    const { onTriggerReview } = renderMenu({ publishAllowed: false });
    openPanel();
    expect(postItem().disabled).toBe(true);
    expect(postItem().getAttribute('title')).toBe('Author is not in the comment pilot');
    expect(dashboardItem().disabled).toBe(false);
    fireEvent.click(dashboardItem());
    expect(onTriggerReview).toHaveBeenCalledWith(false);
  });
});

describe('ReviewLinkMenu published indicator', () => {
  beforeEach(() => {
    useTelemetryMock.mockReturnValue({ track: vi.fn() });
    vi.useFakeTimers();
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  const glyph = () => screen.queryByRole('img', { name: /posted to pr/i });

  it('shows a 💬 glyph in the View button with the round count when the review was posted', () => {
    renderMenu({ pr: makePR({ published_to_github: true, published_rounds: 3 }) });
    const el = glyph();
    expect(el).toBeTruthy();
    expect(el?.textContent).toBe('💬');
    expect(el?.getAttribute('aria-label')).toBe('Posted to PR · Reviews (3)');
    expect(screen.getByRole('link', { name: /view/i }).contains(el!)).toBe(true);
  });

  it('shows a matching meta line in the hover panel', () => {
    renderMenu({ pr: makePR({ published_to_github: true, published_rounds: 3 }) });
    fireEvent.mouseEnter(screen.getByRole('link', { name: /view/i }).parentElement!);
    act(() => vi.advanceTimersByTime(300));
    expect(screen.getByText('Posted to PR · 3 rounds')).toBeTruthy();
  });

  it('renders no glyph or meta line when the review was not posted or the field is absent', () => {
    renderMenu({ pr: makePR({ published_to_github: false, published_rounds: 0 }) });
    expect(glyph()).toBeNull();
    cleanup();
    renderMenu({ pr: makePR() });
    expect(glyph()).toBeNull();
    fireEvent.mouseEnter(screen.getByRole('link', { name: /view/i }).parentElement!);
    act(() => vi.advanceTimersByTime(300));
    expect(screen.queryByText(/posted to pr/i)).toBeNull();
  });
});
