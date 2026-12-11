import { cleanup, createEvent, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { APIError } from '@/api/client';
import type { PR } from '@/types/pr';
import { PRTableRow, type PRRowVariant } from './PRTableRow';

const { triggerMutate, deleteMutate, setHiddenMutate, quickActionMutateAsync, trackMock, useSettingsMock, useCurrentUserMock } =
  vi.hoisted(() => ({
    triggerMutate: vi.fn(),
    deleteMutate: vi.fn(),
    setHiddenMutate: vi.fn(),
    quickActionMutateAsync: vi.fn(),
    trackMock: vi.fn(),
    useSettingsMock: vi.fn(),
    useCurrentUserMock: vi.fn(),
  }));

vi.mock('@/hooks/usePRs', () => ({
  useDeletePR: () => ({ mutate: deleteMutate, isPending: false }),
  useSetPRHidden: () => ({ mutate: setHiddenMutate, isPending: false }),
  useTriggerReview: () => ({ mutate: triggerMutate, isPending: false }),
}));
vi.mock('@/hooks/useSettings', () => ({
  useSettings: () => useSettingsMock(),
}));
vi.mock('@/hooks/useCurrentUser', () => ({
  useCurrentUser: () => useCurrentUserMock(),
}));
vi.mock('@/hooks/usePRActions', () => ({
  useSubmitQuickAction: () => ({ mutateAsync: quickActionMutateAsync, isPending: false, error: null, reset: vi.fn() }),
}));
vi.mock('@/hooks/useTelemetry', () => ({
  useTelemetry: () => ({ track: trackMock }),
}));
vi.mock('@/components/common', () => ({
  CommitSha: () => <span>sha</span>,
}));
vi.mock('./CIStatusIndicator', () => ({ CIStatusIndicator: () => <span>ci</span> }));
vi.mock('./NotesCell', () => ({ NotesCell: () => <span>notes</span> }));
vi.mock('./RowActionsMenu', () => ({
  RowActionsMenu: (props: {
    publishAllowed: boolean;
    onTriggerReview: (publish: boolean) => void;
    quickActions?: { onSubmit: (action: string, body: string, sha: string) => Promise<unknown>; onCopyLink: () => void };
  }) => (
    <span data-testid="actions" data-publish-allowed={String(props.publishAllowed)} data-quick-actions={String(!!props.quickActions)}>
      <button type="button" onClick={() => props.onTriggerReview(false)}>actions-dashboard-only</button>
      {props.quickActions && (
        <>
          <button type="button" onClick={() => props.quickActions?.onSubmit('approve', 'LGTM', 'abc123').catch(() => {})}>
            quick-approve
          </button>
          <button type="button" onClick={() => props.quickActions?.onCopyLink()}>quick-copy</button>
        </>
      )}
    </span>
  ),
}));
vi.mock('./ReviewLinkMenu', () => ({
  ReviewLinkMenu: (props: { publishAllowed: boolean; onTriggerReview: (publish: boolean) => void }) => (
    <span data-testid="review-link-menu" data-publish-allowed={String(props.publishAllowed)}>
      <button type="button" onClick={() => props.onTriggerReview(true)}>menu-post</button>
    </span>
  ),
}));

const makePR = (partial: Partial<PR> = {}): PR => ({
  owner: 'test-org',
  repo: 'test-repo',
  number: 1,
  commit_sha: 'abc123',
  last_reviewed_at: null,
  review_html_path: '',
  github_url: 'https://github.com/test-org/test-repo/pull/1',
  review_url: '',
  status: 'pending',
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

const renderRow = (pr: PR, variant: PRRowVariant = 'default') =>
  render(
    <table>
      <tbody>
        <PRTableRow pr={pr} variant={variant} />
      </tbody>
    </table>
  );

const generateButton = () => screen.getByRole('button', { name: /^🔄 Generate$/ });
const queryGenerateButton = () => screen.queryByRole('button', { name: /^🔄 Generate$/ });

describe('PRTableRow review cell', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    useCurrentUserMock.mockReturnValue({ data: undefined });
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
  });
  afterEach(() => cleanup());

  it('shows "Generating…" in yellow (gemini) while a Gemini review runs', () => {
    renderRow(makePR({ status: 'generating' }));
    const el = screen.getByText(/Generating/);
    expect(el.className).toContain('pr-table__review-generating--gemini');
    expect(screen.queryByTestId('review-link-menu')).toBeNull();
  });

  it('shows "Generating…" in orange (agent) during the agent pass', () => {
    renderRow(makePR({ status: 'agent_reviewing' }));
    const el = screen.getByText(/Generating/);
    expect(el.className).toContain('pr-table__review-generating--agent');
  });

  it('renders the review link menu when a completed review exists', () => {
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html' }));
    expect(screen.queryByTestId('review-link-menu')).toBeTruthy();
    expect(screen.queryByText(/Generating/)).toBeNull();
  });

  it('shows ERROR when the review failed', () => {
    renderRow(makePR({ status: 'error', error_message: 'boom' }));
    expect(screen.getByText('ERROR')).toBeTruthy();
    expect(screen.queryByText(/Generating/)).toBeNull();
  });

  it('shows the specific failure cause and omits review links when a failed run has a terminal code', () => {
    renderRow(makePR({
      status: 'error',
      review_url: '/reviews/stale.html',
      failure_code: 'wall_clock_timeout',
      failure_message: 'the review agent timed out before finishing',
    }));
    const reason = screen.getByText('Timed out');
    expect(reason).toBeTruthy();
    expect(reason.getAttribute('title')).toContain('the review agent timed out before finishing');
    expect(reason.getAttribute('title')).toContain('wall_clock_timeout');
    expect(screen.queryByTestId('review-link-menu')).toBeNull();

    cleanup();
    renderRow(makePR({
      status: 'error',
      failure_code: 'fallback_timeout',
      failure_message: 'first-pass finders failed and the backup review agent timed out',
    }));
    expect(screen.getByText('Fallback timed out')).toBeTruthy();

    cleanup();
    renderRow(makePR({
      status: 'error',
      failure_code: 'fallback_failed',
      failure_message: 'first-pass finders failed and the backup review agent failed',
    }));
    expect(screen.getByText('Fallback failed')).toBeTruthy();

    cleanup();
    renderRow(makePR({
      status: 'error',
      failure_code: 'lease_abandoned',
      failure_message: 'the review exceeded its execution budget',
    }));
    expect(screen.getByText('Abandoned')).toBeTruthy();

    cleanup();
    renderRow(makePR({
      status: 'error',
      failure_code: 'review_failed',
      failure_message: 'review generation failed',
    }));
    const errBadge = screen.getByText('ERROR');
    expect(errBadge.getAttribute('title')).toContain('review generation failed');
    expect(screen.queryByText('review generation failed')).toBeNull();
  });

  it('shows a Generate split button when a PR has no review yet', () => {
    renderRow(makePR({ status: 'pending', review_url: '' }));
    expect(generateButton()).toBeTruthy();
    expect(screen.getByRole('button', { name: 'More generate options' })).toBeTruthy();
    expect(screen.queryByTestId('review-link-menu')).toBeNull();
    expect(screen.queryByText(/Generating/)).toBeNull();
  });

  it('shows Generate (not the review menu) once a stale review has been cleared to pending', () => {
    // A new commit resets the PR to pending and clears review_url server-side.
    renderRow(makePR({ status: 'pending', review_url: '', last_reviewed_at: null }));
    expect(generateButton()).toBeTruthy();
    expect(screen.queryByTestId('review-link-menu')).toBeNull();
  });

  it('triggers a published review when Generate is clicked and the author is in the pilot', () => {
    const pr = makePR({ status: 'pending', review_url: '' });
    renderRow(pr);
    fireEvent.click(generateButton());
    expect(triggerMutate).toHaveBeenCalledTimes(1);
    expect(triggerMutate).toHaveBeenCalledWith({ owner: pr.owner, repo: pr.repo, number: pr.number, publish: true });
    expect(trackMock).toHaveBeenCalledWith('trigger_review', {
      pr_owner: pr.owner,
      pr_repo: pr.repo,
      pr_number: pr.number,
      publish: true,
    });
  });

  it('sends publish=false when the dashboard-only option is chosen from the split menu', () => {
    const pr = makePR({ status: 'pending', review_url: '' });
    renderRow(pr);
    fireEvent.click(screen.getByRole('button', { name: 'More generate options' }));
    fireEvent.click(screen.getByRole('menuitem', { name: /generate review HTML only/i }));
    expect(triggerMutate).toHaveBeenCalledWith({ owner: pr.owner, repo: pr.repo, number: pr.number, publish: false });
    expect(trackMock).toHaveBeenCalledWith('trigger_review', expect.objectContaining({ publish: false }));
  });

  it('defaults Generate to dashboard-only when the author is outside the pilot', () => {
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: 'bob,carol' } });
    const pr = makePR({ status: 'pending', review_url: '', author: 'alice' });
    renderRow(pr);
    fireEvent.click(generateButton());
    expect(triggerMutate).toHaveBeenCalledWith({ owner: pr.owner, repo: pr.repo, number: pr.number, publish: false });
    fireEvent.click(screen.getByRole('button', { name: 'More generate options' }));
    expect((screen.getByRole('menuitem', { name: /generate and post pr comment/i }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('passes publishAllowed to the review menu and actions menu', () => {
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: 'Alice' } });
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', author: 'alice' }));
    expect(screen.getByTestId('review-link-menu').getAttribute('data-publish-allowed')).toBe('true');
    expect(screen.getByTestId('actions').getAttribute('data-publish-allowed')).toBe('true');
    cleanup();
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: 'bob' } });
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', author: 'alice' }));
    expect(screen.getByTestId('review-link-menu').getAttribute('data-publish-allowed')).toBe('false');
    expect(screen.getByTestId('actions').getAttribute('data-publish-allowed')).toBe('false');
  });

  it('allows a member of a listed team through the resolved members in the settings payload', () => {
    useSettingsMock.mockReturnValue({
      data: {
        auto_review_requested_prs: true,
        publish_enabled_authors: 'bob,team:core',
        author_list_teams: { core: { members: ['Alice'], resolved_at: '2026-09-28T12:00:00Z' } },
      },
    });
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', author: 'alice' }));
    expect(screen.getByTestId('review-link-menu').getAttribute('data-publish-allowed')).toBe('true');
    cleanup();
    useSettingsMock.mockReturnValue({
      data: { auto_review_requested_prs: true, publish_enabled_authors: 'bob,team:core' },
    });
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', author: 'alice' }));
    expect(screen.getByTestId('review-link-menu').getAttribute('data-publish-allowed')).toBe('false');
  });

  it('treats settings that have not loaded yet as allowed so the control does not flicker', () => {
    useSettingsMock.mockReturnValue({ data: undefined });
    const pr = makePR({ status: 'pending', review_url: '' });
    renderRow(pr);
    fireEvent.click(generateButton());
    expect(triggerMutate).toHaveBeenCalledWith(expect.objectContaining({ publish: true }));
  });

  it('treats a loaded settings payload without the field as nobody allowed', () => {
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true } });
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html' }));
    expect(screen.getByTestId('review-link-menu').getAttribute('data-publish-allowed')).toBe('false');
  });

  it('forwards the publish flag chosen inside the review and actions menus', () => {
    const pr = makePR({ status: 'completed', review_url: '/reviews/x.html' });
    renderRow(pr);
    fireEvent.click(screen.getByRole('button', { name: 'menu-post' }));
    expect(triggerMutate).toHaveBeenLastCalledWith({ owner: pr.owner, repo: pr.repo, number: pr.number, publish: true });
    fireEvent.click(screen.getByRole('button', { name: 'actions-dashboard-only' }));
    expect(triggerMutate).toHaveBeenLastCalledWith({ owner: pr.owner, repo: pr.repo, number: pr.number, publish: false });
  });

  it('does not show Generate while a review is generating', () => {
    renderRow(makePR({ status: 'generating' }));
    expect(queryGenerateButton()).toBeNull();
  });

  it('does not show Generate while the agent pass is running', () => {
    renderRow(makePR({ status: 'agent_reviewing' }));
    expect(queryGenerateButton()).toBeNull();
  });

  it('does not show Generate when an up-to-date review exists', () => {
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html' }));
    expect(queryGenerateButton()).toBeNull();
    expect(screen.queryByTestId('review-link-menu')).toBeTruthy();
  });

  it('does not show Generate when the review errored (ERROR shown instead)', () => {
    renderRow(makePR({ status: 'error', error_message: 'boom' }));
    expect(queryGenerateButton()).toBeNull();
    expect(screen.getByText('ERROR')).toBeTruthy();
  });

  it('falls back to Generate when status is completed but no review_url is present', () => {
    renderRow(makePR({ status: 'completed', review_url: '' }));
    expect(generateButton()).toBeTruthy();
  });
});

const reviewRun = (profile?: 'full' | 'lite' | 'lite_plus', profile_label?: string): PR['review_run'] => ({
  run_id: 'run-0123456789abcdef0123456789abcdef',
  started_at: '2026-09-18T12:00:00Z',
  completed_at: '2026-09-18T12:02:00Z',
  duration_ms: 120000,
  models: [],
  profile,
  profile_label,
});

describe('PRTableRow profile chip', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
  });
  afterEach(() => cleanup());

  it('shows a Lite chip when the latest review ran the lite profile', () => {
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', review_run: reviewRun('lite', 'Lite') }));
    const chip = screen.getByText('Lite');
    expect(chip.className).toContain('pr-table__profile-chip--lite');
    expect(chip.getAttribute('title')).toBe('Review profile: Lite');
  });

  it('shows a Lite+ chip for lite_plus and names the overrides of a custom run', () => {
    renderRow(makePR({
      status: 'completed', review_url: '/reviews/x.html',
      review_run: reviewRun('lite_plus', 'Custom (based on Lite+): effort high (default medium)'),
    }));
    const chip = screen.getByText('Lite+');
    expect(chip.className).toContain('pr-table__profile-chip--lite_plus');
    expect(chip.getAttribute('title')).toBe('Review profile: Custom (based on Lite+): effort high (default medium)');
  });

  it('shows no chip for full-profile or legacy reviews', () => {
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', review_run: reviewRun('full', 'Full') }));
    expect(screen.queryByText('Lite')).toBeNull();
    expect(document.querySelector('.pr-table__profile-chip')).toBeNull();
    cleanup();
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', review_run: reviewRun() }));
    expect(document.querySelector('.pr-table__profile-chip')).toBeNull();
  });

  it('does not show the chip while a review is generating', () => {
    renderRow(makePR({ status: 'agent_reviewing', review_run: reviewRun('lite', 'Lite') }));
    expect(document.querySelector('.pr-table__profile-chip')).toBeNull();
    expect(screen.getByText('Generating…')).toBeTruthy();
  });

  it('forwards an explicit profile from the generate menu to the review request', () => {
    renderRow(makePR());
    fireEvent.click(screen.getByRole('button', { name: 'More generate options' }));
    fireEvent.click(screen.getByRole('menuitem', { name: /^Lite review/ }));
    expect(triggerMutate).toHaveBeenCalledWith({ owner: 'test-org', repo: 'test-repo', number: 1, publish: true, profile: 'lite' });
    expect(trackMock).toHaveBeenCalledWith('trigger_review', expect.objectContaining({ publish: true, profile: 'lite' }));
  });

  it('shows an Unchanged chip when the review was carried forward from an earlier commit', () => {
    renderRow(makePR({
      status: 'completed',
      review_url: '/reviews/review-test-org-test-repo-1-1111111.html',
      review_run: { ...reviewRun('full', 'Full')!, carried_from_sha: '1111111111111111111111111111111111111111' },
    }));
    const chip = screen.getByText('Unchanged');
    expect(chip.className).toContain('pr-table__unchanged-chip');
    expect(chip.getAttribute('title')).toBe('Diff unchanged since 1111111; showing earlier review');
  });
});

describe('PRTableRow default variant', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    useCurrentUserMock.mockReturnValue({ data: undefined });
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
  });
  afterEach(() => cleanup());

  it('does not render the re-review badge, GitHub review link, or attention row class', () => {
    renderRow(makePR({ needs_attention: true }));
    expect(screen.queryByText('Updated since your review')).toBeNull();
    expect(screen.queryByRole('link', { name: 'Review on GitHub' })).toBeNull();
    expect(screen.getByRole('row').className).not.toContain('pr-table__row--attention');
  });
});

describe('PRTableRow confidence cell', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    useCurrentUserMock.mockReturnValue({ data: undefined });
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
  });
  afterEach(() => cleanup());

  const confidenceCell = () => document.querySelector('td.pr-table__confidence') as HTMLElement;

  it('renders the medal for a completed PR with a score', () => {
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html', merge_confidence: 4 }));
    const medal = screen.getByRole('img', { name: 'Merge confidence 4/5' });
    expect(confidenceCell().contains(medal)).toBe(true);
    expect(medal.querySelector('svg')).toBeTruthy();
  });

  it('renders the dash for a pending PR with a null score', () => {
    renderRow(makePR({ status: 'pending', merge_confidence: null }));
    const dash = screen.getByRole('img', { name: 'No merge confidence yet' });
    expect(confidenceCell().contains(dash)).toBe(true);
    expect(dash.textContent).toBe('-');
  });

  it('renders the dash when the payload omits the field', () => {
    renderRow(makePR({ status: 'completed', review_url: '/reviews/x.html' }));
    expect(screen.getByRole('img', { name: 'No merge confidence yet' }).textContent).toBe('-');
    expect(screen.queryByRole('img', { name: /^Merge confidence/ })).toBeNull();
  });
});

describe('PRTableRow approvals cell', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    useCurrentUserMock.mockReturnValue({ data: undefined });
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
  });
  afterEach(() => cleanup());

  const approvalsCell = () => document.querySelector('td.pr-table__approval-count') as HTMLElement;

  it('shows the ready-to-merge check immediately after the count', () => {
    renderRow(makePR({ approval_count: 2, ready_to_merge: true, merge_state_status: 'CLEAN', review_decision: 'APPROVED' }));
    expect(approvalsCell().textContent?.replace(/\s+/g, '')).toBe('2✅');
    const check = screen.getByRole('img', { name: /^Ready to merge: 2 approvals, required reviews approved/ });
    expect(approvalsCell().contains(check)).toBe(true);
  });

  it('shows only the count when the payload omits ready_to_merge', () => {
    renderRow(makePR({ approval_count: 2 }));
    expect(approvalsCell().textContent).toBe('2');
    expect(screen.queryByRole('img', { name: /^Ready to merge:/ })).toBeNull();
  });

  it('keeps the positive/zero count classes unchanged when the check is present', () => {
    renderRow(makePR({ approval_count: 2, ready_to_merge: true }));
    expect(approvalsCell().className).toBe('pr-table__approval-count pr-table__approval-count--positive');
    cleanup();
    renderRow(makePR({ approval_count: 0, ready_to_merge: true }));
    expect(approvalsCell().className).toBe('pr-table__approval-count pr-table__approval-count--zero');
    expect(approvalsCell().textContent?.replace(/\s+/g, '')).toBe('0✅');
  });
});

describe('PRTableRow PR link click behavior', () => {
  const PR_URL = 'https://github.com/test-org/test-repo/pull/1';
  const originalLocation = window.location;
  let assignSpy: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    vi.clearAllMocks();
    useCurrentUserMock.mockReturnValue({ data: undefined });
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
    assignSpy = vi.fn();
    // jsdom's window.location.assign is non-configurable, so replace the whole
    // location object for the duration of these tests.
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { href: originalLocation.href, origin: originalLocation.origin, assign: assignSpy },
    });
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    Object.defineProperty(window, 'location', { configurable: true, value: originalLocation });
  });

  const getLink = () => screen.getByRole('link', { name: /test-org\/test-repo #1/ });

  it('keeps the new-tab default: link still targets _blank with noopener', () => {
    renderRow(makePR());
    const link = getLink();
    expect(link.getAttribute('target')).toBe('_blank');
    expect(link.getAttribute('rel') ?? '').toContain('noopener');
    expect(link.getAttribute('href')).toBe(PR_URL);
  });

  it('on a plain click, does not intercept — lets the browser open a new tab', () => {
    renderRow(makePR());
    const ev = createEvent.click(getLink());
    fireEvent(getLink(), ev);
    expect(ev.defaultPrevented).toBe(false);
    expect(assignSpy).not.toHaveBeenCalled();
  });

  it('on Alt/Option+click, opens the PR in the SAME tab', () => {
    renderRow(makePR());
    const ev = createEvent.click(getLink(), { altKey: true });
    fireEvent(getLink(), ev);
    expect(ev.defaultPrevented).toBe(true);
    expect(assignSpy).toHaveBeenCalledTimes(1);
    expect(assignSpy).toHaveBeenCalledWith(PR_URL);
  });

  it('only Alt is intercepted — Ctrl/Cmd/Shift+click stay new-tab', () => {
    renderRow(makePR());
    const link = getLink();
    for (const mods of [{ ctrlKey: true }, { metaKey: true }, { shiftKey: true }]) {
      const ev = createEvent.click(link, mods);
      fireEvent(link, ev);
      expect(ev.defaultPrevented).toBe(false);
    }
    expect(assignSpy).not.toHaveBeenCalled();
  });

  it('does not intercept Alt combined with another modifier (e.g. Cmd+Alt, Ctrl+Alt)', () => {
    renderRow(makePR());
    const link = getLink();
    for (const mods of [
      { altKey: true, metaKey: true },
      { altKey: true, ctrlKey: true },
      { altKey: true, shiftKey: true },
    ]) {
      const ev = createEvent.click(link, mods);
      fireEvent(link, ev);
      expect(ev.defaultPrevented).toBe(false);
    }
    expect(assignSpy).not.toHaveBeenCalled();
  });

  it('fires open_pr_github telemetry on both plain and Alt+click', () => {
    renderRow(makePR());
    fireEvent.click(getLink());
    fireEvent.click(getLink(), { altKey: true });
    const opens = trackMock.mock.calls.filter((c) => c[0] === 'open_pr_github');
    expect(opens).toHaveLength(2);
    expect(opens[0][1]).toMatchObject({ pr_owner: 'test-org', pr_repo: 'test-repo', pr_number: 1 });
  });
});

describe('PRTableRow "Review on GitHub" link click behavior', () => {
  const FILES_URL = 'https://github.com/test-org/test-repo/pull/1/files';
  const originalLocation = window.location;
  let assignSpy: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    vi.clearAllMocks();
    useCurrentUserMock.mockReturnValue({ data: undefined });
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
    assignSpy = vi.fn();
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { href: originalLocation.href, origin: originalLocation.origin, assign: assignSpy },
    });
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    Object.defineProperty(window, 'location', { configurable: true, value: originalLocation });
  });

  const getLink = () => screen.getByRole('link', { name: 'Review on GitHub' });

  it('advertises the same Alt/Option-click convention as the PR link', () => {
    renderRow(makePR({ needs_attention: true }), 'attention');
    expect(getLink().getAttribute('title')).toBe('Alt/Option-click to open in this tab');
  });

  it('on a plain click, does not intercept and lets the browser open a new tab', () => {
    renderRow(makePR({ needs_attention: true }), 'attention');
    const ev = createEvent.click(getLink());
    fireEvent(getLink(), ev);
    expect(ev.defaultPrevented).toBe(false);
    expect(assignSpy).not.toHaveBeenCalled();
  });

  it('on Alt/Option+click, opens the files tab in the SAME tab', () => {
    renderRow(makePR({ needs_attention: true }), 'attention');
    const ev = createEvent.click(getLink(), { altKey: true });
    fireEvent(getLink(), ev);
    expect(ev.defaultPrevented).toBe(true);
    expect(assignSpy).toHaveBeenCalledTimes(1);
    expect(assignSpy).toHaveBeenCalledWith(FILES_URL);
  });

  it('does not intercept Alt combined with another modifier', () => {
    renderRow(makePR({ needs_attention: true }), 'attention');
    const link = getLink();
    for (const mods of [
      { altKey: true, metaKey: true },
      { altKey: true, ctrlKey: true },
      { altKey: true, shiftKey: true },
    ]) {
      const ev = createEvent.click(link, mods);
      fireEvent(link, ev);
      expect(ev.defaultPrevented).toBe(false);
    }
    expect(assignSpy).not.toHaveBeenCalled();
  });

  it('tracks the click as open_pr_github labelled needs_re_review', () => {
    renderRow(makePR({ needs_attention: true }), 'attention');
    fireEvent.click(getLink());
    expect(trackMock).toHaveBeenCalledWith('open_pr_github', {
      pr_owner: 'test-org',
      pr_repo: 'test-repo',
      pr_number: 1,
      label: 'needs_re_review',
    });
  });
});

describe('PRTableRow quick actions', () => {
  const user = { id: 1, github_username: 'alice', github_avatar_url: '', is_admin: false, quick_actions_enabled: true, github_actions_available: true };

  beforeEach(() => {
    vi.clearAllMocks();
    useSettingsMock.mockReturnValue({ data: { auto_review_requested_prs: true, publish_enabled_authors: '*' } });
    useCurrentUserMock.mockReturnValue({ data: user });
  });
  afterEach(() => cleanup());

  it('passes no quick actions wiring when the flag is off', () => {
    useCurrentUserMock.mockReturnValue({ data: { ...user, quick_actions_enabled: false } });
    renderRow(makePR());
    expect(screen.getByTestId('actions').getAttribute('data-quick-actions')).toBe('false');
  });

  it('tracks quick_action_approve and calls mutate with expected_head_sha', async () => {
    quickActionMutateAsync.mockResolvedValue({
      status: 'success', action: 'approve', review_id: 7, html_url: 'https://github.com/test-org/test-repo/pull/1#pullrequestreview-7',
      state: 'APPROVED', head_sha: 'abc123', actor: 'alice',
    });
    renderRow(makePR());
    fireEvent.click(screen.getByRole('button', { name: 'quick-approve' }));
    await waitFor(() => expect(trackMock).toHaveBeenCalledWith('quick_action_approve', {
      pr_owner: 'test-org', pr_repo: 'test-repo', pr_number: 1, label: 'ok',
    }));
    expect(quickActionMutateAsync).toHaveBeenCalledWith(expect.objectContaining({
      owner: 'test-org', repo: 'test-repo', number: 1, action: 'approve', body: 'LGTM', expected_head_sha: 'abc123',
    }));
    const requestId = quickActionMutateAsync.mock.calls[0][0].request_id as string;
    expect(requestId.length).toBeGreaterThanOrEqual(8);
  });

  it('labels the telemetry with the error code when the action fails', async () => {
    quickActionMutateAsync.mockRejectedValue(new APIError('own', 422, 'Unprocessable', 'own_pr'));
    renderRow(makePR());
    fireEvent.click(screen.getByRole('button', { name: 'quick-approve' }));
    await waitFor(() => expect(trackMock).toHaveBeenCalledWith('quick_action_approve', expect.objectContaining({ label: 'own_pr' })));
  });

  it('tracks quick_action_copy_link', () => {
    renderRow(makePR());
    fireEvent.click(screen.getByRole('button', { name: 'quick-copy' }));
    expect(trackMock).toHaveBeenCalledWith('quick_action_copy_link', { pr_owner: 'test-org', pr_repo: 'test-repo', pr_number: 1 });
  });
});
