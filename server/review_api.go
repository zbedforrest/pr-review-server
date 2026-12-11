package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"pr-review-server/auth"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/pkg/reviewer/payload"
)

// reviewAPIPathPrefix is the route prefix for the JSON review fetch endpoint.
// Registered in server.go alongside the other /api/* handlers.
const reviewAPIPathPrefix = "/api/review/"

// reviewAPIResponse is the JSON payload returned by GET /api/review/{owner}/{repo}/{pr}.
//
// `findings` is the structured form of the review: each item has the cited
// file/line, the unified-diff hunk that contains the line, and a window of
// surrounding post-image source. This is the shape an LLM/CLI consumer
// should use; the rendered HTML at `review_url` is still available for
// humans (and via ?format=html for raw passthrough).
//
// `pr_status` and `is_in_flight` let the caller distinguish the three states
// the prior shape couldn't: (a) review never generated, (b) review currently
// in flight, (c) stale review present while a fresh one is generating.
//
// `findings_available` is false when the underlying review predates the
// JSON sidecar (older reviews on disk): regenerate the review to populate it.
type reviewAPIResponse struct {
	Owner             string                 `json:"owner"`
	Repo              string                 `json:"repo"`
	PRNumber          int                    `json:"pr_number"`
	PRStatus          string                 `json:"pr_status"`
	IsInFlight        bool                   `json:"is_in_flight"`
	ErrorMessage      string                 `json:"error_message,omitempty"`
	CommitSHA         string                 `json:"commit_sha,omitempty"`
	HeadSHA           string                 `json:"head_sha"`
	IsStale           bool                   `json:"is_stale"`
	GeneratedAt       *time.Time             `json:"generated_at,omitempty"`
	ReviewPath        string                 `json:"review_path,omitempty"`
	ReviewURL         string                 `json:"review_url,omitempty"`
	RunReviewURL      string                 `json:"run_review_url,omitempty"`
	RunFindingsURL    string                 `json:"run_findings_url,omitempty"`
	Counts            reviewAPICounts        `json:"counts"`
	FindingsAvailable bool                   `json:"findings_available"`
	Findings          []payload.Finding      `json:"findings,omitempty"`
	SchemaVersion     string                 `json:"schema_version,omitempty"`
	ReviewRun         *payload.ReviewRunInfo `json:"review_run,omitempty"`
}

// isInFlightStatus reports whether the PR currently has a review actively
// being generated. Mirrors the poller's status vocabulary in db/gorm_prs.go.
func isInFlightStatus(status string) bool {
	return status == "generating" || status == "agent_reviewing"
}

type reviewAPICounts struct {
	Critical int `json:"critical"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
}

type caseInsensitivePRLookup interface {
	GetPRCaseInsensitive(owner, repo string, prNumber int) (*db.PR, error)
}

// handleGetReview serves GET /api/review/{owner}/{repo}/{pr}.
//
// Path:    /api/review/{owner}/{repo}/{pr}
// Query:   ?sha=<full_or_short_sha>   pin to a specific commit's latest review
//
//	         ?sha=<sha>&run_id=<id>     pin to one immutable execution
//
//		?format=html                return raw HTML body instead of JSON
//		?format=md                  return the compact Markdown export (attachment)
//
// Auth:    handled by the same middleware that protects /api/* routes.
//
// Errors: 400 for malformed path or path traversal in ?sha, 401 from middleware,
// 404 when the PR is unknown / has no review / the pinned sha has no file,
// 502 when storage is configured but unreachable.
func (s *Server) handleGetReview(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")

	user := auth.GetCurrentUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	owner, repo, prNumber, err := parseReviewPath(r.URL.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	pr, err := s.db.GetPR(owner, repo, prNumber)
	if err == nil && pr == nil {
		if lookup, ok := s.db.(caseInsensitivePRLookup); ok {
			pr, err = lookup.GetPRCaseInsensitive(owner, repo, prNumber)
		}
	}
	if err != nil {
		log.Printf("[API/review] db error %s/%s#%d: %v", owner, repo, prNumber, err)
		http.Error(w, "Failed to look up PR", http.StatusInternalServerError)
		return
	}
	banner := ""
	if pr == nil {
		pr = s.closedPRFromRuns(owner, repo, prNumber, strings.TrimSpace(r.URL.Query().Get("run_id")))
		if pr == nil {
			http.Error(w, "PR not found", http.StatusNotFound)
			return
		}
		banner = closedPRBanner
	}
	if pr.RepoOwner != "" {
		owner = pr.RepoOwner
	}
	if pr.RepoName != "" {
		repo = pr.RepoName
	}

	inFlight := isInFlightStatus(pr.Status)
	wantHTML := r.URL.Query().Get("format") == "html"

	// Resolve which review filename to serve, if any.
	pinnedSHA := strings.TrimSpace(r.URL.Query().Get("sha"))
	runID := strings.TrimSpace(r.URL.Query().Get("run_id"))
	var filename string
	pinnedRunPath := ""
	if runID != "" {
		if !isSafeRunID(runID) {
			http.Error(w, "Invalid run_id", http.StatusBadRequest)
			return
		}
		if !isSafeSHA(pinnedSHA) {
			http.Error(w, "sha is required with run_id", http.StatusBadRequest)
			return
		}
		filename = gcs.ReviewRunFileName(owner, repo, prNumber, pinnedSHA, runID)
		// Run objects keep the owner/repo casing they were stored under, which can differ from the PR row.
		if run, runErr := s.db.GetReviewRun(runID); runErr == nil && run != nil && run.HTMLPath != "" &&
			strings.EqualFold(run.RepoOwner, owner) && strings.EqualFold(run.RepoName, repo) &&
			run.PRNumber == prNumber && shaPrefixMatch(pinnedSHA, run.CommitSHA) {
			filename = run.HTMLPath
		}
	} else if pinnedSHA != "" {
		if !isSafeSHA(pinnedSHA) {
			http.Error(w, "Invalid sha", http.StatusBadRequest)
			return
		}
		if isFullSHA(pinnedSHA) {
			runs, err := s.db.ListReviewRuns(db.ReviewRunFilter{
				RepoOwner: owner, RepoName: repo, PRNumber: prNumber,
				CommitSHA: strings.ToLower(pinnedSHA), Status: db.ReviewRunStatusCompleted, Limit: 20,
			})
			if err != nil {
				log.Printf("[API/review] list review runs error %s/%s#%d: %v", owner, repo, prNumber, err)
			} else {
				var fallbackPath string
				for _, run := range runs {
					if run.HTMLPath == "" {
						continue
					}
					if run.PublicationStatus == "published" {
						filename = run.HTMLPath
						pinnedRunPath = run.HTMLPath
						break
					}
					if fallbackPath == "" {
						fallbackPath = run.HTMLPath
					}
				}
				if filename == "" && fallbackPath != "" {
					filename = fallbackPath
					pinnedRunPath = fallbackPath
				}
			}
		}
		if filename == "" {
			filename = gcs.ReviewFileName(owner, repo, prNumber, pinnedSHA)
		}
	} else {
		filename = pr.ReviewHTMLPath
	}

	// A new head clears review_path even when the diff did not change and no
	// review follows, so a person opening the report sees the last run instead
	// of a pending stub. API callers keep the pending status they poll on.
	restored := ""
	if filename == "" && wantHTML && runID == "" {
		if fallback := immutableReviewPath(pr.ReviewRunJSON, owner, repo, prNumber); fallback != "" &&
			(pinnedSHA == "" || shaPrefixMatch(pinnedSHA, commitSHAFromFilename(fallback))) {
			filename, restored = fallback, fallback
			banner = movedPRBanner(inFlight)
		}
	}

	// No review file for this PR yet. Three sub-cases, distinguished by
	// pr.Status so the caller can decide whether to retry, surface an
	// error, or give up.
	if filename == "" {
		base := reviewAPIResponse{
			Owner:        owner,
			Repo:         repo,
			PRNumber:     prNumber,
			PRStatus:     pr.Status,
			IsInFlight:   inFlight,
			ErrorMessage: pr.ErrorMessage,
			HeadSHA:      pr.LastCommitSHA,
		}
		switch {
		case inFlight:
			// 202 Accepted: a review is being generated. CLI consumers
			// (the prism-review skill) should retry shortly.
			writeReviewJSON(w, http.StatusAccepted, base)
		case pr.Status == "error":
			writeReviewJSON(w, http.StatusFailedDependency, base)
		default:
			writeReviewJSON(w, http.StatusNotFound, base)
		}
		return
	}

	// Defense-in-depth path-traversal guard, mirroring handleReviewFromGCS.
	cleaned := filepath.Clean(filename)
	cleanedSlash := filepath.ToSlash(cleaned)
	trustedRunPath := strings.HasPrefix(cleanedSlash, "runs/") && (runID != "" || (pinnedSHA == "" && filename == pr.ReviewHTMLPath) || filename == restored || (pinnedRunPath != "" && filename == pinnedRunPath))
	if strings.Contains(cleanedSlash, "..") || filepath.IsAbs(cleaned) || (!trustedRunPath && strings.ContainsRune(cleanedSlash, '/')) {
		http.Error(w, "Invalid review path", http.StatusBadRequest)
		return
	}
	filename = cleaned

	// Confirm the HTML object still exists before claiming the review is
	// available. A published run projects a rolling-deploy-compatible canonical
	// path before writing that mutable alias, so unpinned reads fall back to the
	// already-durable immutable path recorded in review_run_json.
	html, fetchErr := s.fetchReviewBytes(r.Context(), filename)
	if errors.Is(fetchErr, errReviewNotFound) && runID == "" {
		if fallback := immutableReviewPath(pr.ReviewRunJSON, owner, repo, prNumber); fallback != "" && fallback != filename {
			fallbackMatchesPin := pinnedSHA == "" || shaPrefixMatch(pinnedSHA, commitSHAFromFilename(fallback))
			if fallbackMatchesPin {
				if fallbackHTML, fallbackErr := s.fetchReviewBytes(r.Context(), fallback); fallbackErr == nil {
					filename = fallback
					html = fallbackHTML
					fetchErr = nil
				} else if !errors.Is(fallbackErr, errReviewNotFound) {
					fetchErr = fallbackErr
				}
			}
		}
	}
	if fetchErr != nil {
		if errors.Is(fetchErr, errReviewNotFound) {
			http.Error(w, "Review file not found", http.StatusNotFound)
			return
		}
		log.Printf("[API/review] fetch error for %s: %v", filename, fetchErr)
		http.Error(w, "Failed to fetch review", http.StatusBadGateway)
		return
	}

	// ?format=html keeps the raw HTML escape hatch for humans / debugging.
	if wantHTML && pinnedSHA == "" {
		if banner != "" {
			html = withBanner(html, fmt.Sprintf(banner, shortSHA(commitSHAFromFilename(filename))))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(html) // nolint:errcheck
		return
	}

	// Try to load the structured findings sidecar. If absent (review predates
	// the sidecar) or malformed, return the envelope with findings_available
	// false so the CLI can tell the user to regenerate. Don't 5xx — the HTML
	// view at review_url still works.
	sidecarName := gcs.ReviewJSONFileName(filename)
	sidecarBytes, sidecarErr := s.fetchReviewBytes(r.Context(), sidecarName)
	if errors.Is(sidecarErr, errReviewNotFound) && runID == "" {
		if fallback := immutableReviewArtifactPath(pr.ReviewRunJSON, owner, repo, prNumber, ".json"); fallback != "" && fallback != sidecarName {
			fallbackHTML := strings.TrimSuffix(fallback, ".json") + ".html"
			fallbackMatchesPin := pinnedSHA == "" || shaPrefixMatch(pinnedSHA, commitSHAFromFilename(fallbackHTML))
			if fallbackMatchesPin {
				if fallbackBytes, fallbackErr := s.fetchReviewBytes(r.Context(), fallback); fallbackErr == nil {
					sidecarName = fallback
					sidecarBytes = fallbackBytes
					sidecarErr = nil
				} else if !errors.Is(fallbackErr, errReviewNotFound) {
					sidecarErr = fallbackErr
				}
			}
		}
	}
	var sidecar *payload.Payload
	if sidecarErr == nil {
		pl, err := payload.Decode(sidecarBytes)
		if err != nil {
			log.Printf("[API/review] malformed sidecar %s: %v", sidecarName, err)
		} else {
			sidecar = &pl
		}
	} else if !errors.Is(sidecarErr, errReviewNotFound) {
		// Non-not-found sidecar error: log but don't fail. HTML view still works.
		log.Printf("[API/review] sidecar fetch error for %s: %v", sidecarName, sidecarErr)
	}

	reviewSHA := s.servedReviewSHA(pr, owner, repo, prNumber, filename, runID, sidecar)
	if pinnedSHA != "" && !pinnedSHAMatches(pinnedSHA, reviewSHA) {
		http.Error(w, "Review file not found", http.StatusNotFound)
		return
	}

	if wantHTML {
		if banner != "" {
			html = withBanner(html, fmt.Sprintf(banner, shortSHA(reviewSHA)))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(html) // nolint:errcheck
		return
	}

	resp := reviewAPIResponse{
		Owner:        owner,
		Repo:         repo,
		PRNumber:     prNumber,
		PRStatus:     pr.Status,
		IsInFlight:   inFlight,
		ErrorMessage: pr.ErrorMessage,
		CommitSHA:    reviewSHA,
		HeadSHA:      pr.LastCommitSHA,
		IsStale:      !shaPrefixMatch(reviewSHA, pr.LastCommitSHA),
		GeneratedAt:  pr.LastReviewedAt,
		ReviewPath:   filename,
		ReviewURL:    buildReviewURL(r, filename),
		Counts: reviewAPICounts{
			Critical: pr.CriticalCount,
			Medium:   pr.MediumCount,
			Low:      pr.LowCount,
		},
	}

	if sidecar != nil {
		resp.Findings = sidecar.Findings
		resp.SchemaVersion = sidecar.SchemaVersion
		resp.ReviewRun = sidecar.ReviewRun
		if sidecar.ReviewRun != nil {
			if sidecar.ReviewRun.HTMLPath != "" {
				resp.RunReviewURL = buildReviewURL(r, sidecar.ReviewRun.HTMLPath)
			}
			if sidecar.ReviewRun.JSONPath != "" {
				resp.RunFindingsURL = buildReviewURL(r, sidecar.ReviewRun.JSONPath)
			}
		}
		resp.Counts = reviewAPICounts{
			Critical: sidecar.Counts.Critical,
			Medium:   sidecar.Counts.Medium,
			Low:      sidecar.Counts.Low,
		}
		if sidecar.ReviewRun != nil && !sidecar.ReviewRun.CompletedAt.IsZero() {
			completedAt := sidecar.ReviewRun.CompletedAt
			resp.GeneratedAt = &completedAt
		}
		resp.FindingsAvailable = true
	}

	// ?format=md returns the compact, coding-agent-optimized Markdown export as
	// a downloadable attachment. Built from the same structured findings as the
	// JSON response, via the canonical payload formatter.
	if f := r.URL.Query().Get("format"); f == "md" || f == "markdown" {
		genAt := ""
		if resp.GeneratedAt != nil {
			genAt = resp.GeneratedAt.Format(time.RFC3339)
		}
		pl := payload.Payload{
			SchemaVersion: resp.SchemaVersion,
			Owner:         owner,
			Repo:          repo,
			PRNumber:      prNumber,
			CommitSHA:     reviewSHA,
			Counts: payload.Counts{
				Critical: resp.Counts.Critical,
				Medium:   resp.Counts.Medium,
				Low:      resp.Counts.Low,
			},
			Findings:  resp.Findings,
			ReviewRun: resp.ReviewRun,
		}
		md := pl.ToCompactMarkdown(payload.CompactMeta{
			HeadSHA:           resp.HeadSHA,
			IsStale:           resp.IsStale,
			IsInFlight:        resp.IsInFlight,
			GeneratedAt:       genAt,
			ReviewURL:         resp.ReviewURL,
			FindingsAvailable: resp.FindingsAvailable,
		})
		downloadName := strings.TrimSuffix(filepath.Base(filename), ".html") + ".md"
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", downloadName))
		_, _ = w.Write([]byte(md)) // nolint:errcheck
		return
	}

	writeReviewJSON(w, http.StatusOK, resp)
}

// writeReviewJSON encodes the response body and sets the right Content-Type +
// status code. Centralized so the no-review branches stay terse.
func writeReviewJSON(w http.ResponseWriter, status int, body reviewAPIResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // nolint:errcheck
}

// parseReviewPath extracts owner/repo/pr from a path of the form
// /api/review/{owner}/{repo}/{pr}. Trailing slashes are tolerated.
func parseReviewPath(urlPath string) (string, string, int, error) {
	rest := strings.TrimPrefix(urlPath, reviewAPIPathPrefix)
	rest = strings.Trim(rest, "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return "", "", 0, fmt.Errorf("path must be /api/review/{owner}/{repo}/{pr}")
	}
	owner, repo, prStr := parts[0], parts[1], parts[2]
	if owner == "" || repo == "" {
		return "", "", 0, fmt.Errorf("owner and repo are required")
	}
	if !isSafeRepoSegment(owner) || !isSafeRepoSegment(repo) {
		return "", "", 0, fmt.Errorf("owner and repo may only contain letters, digits, '.', '-' and '_'")
	}
	prNumber, err := strconv.Atoi(prStr)
	if err != nil || prNumber <= 0 {
		return "", "", 0, fmt.Errorf("pr must be a positive integer")
	}
	return owner, repo, prNumber, nil
}

// errReviewNotFound is returned by fetchReviewBytes when the file is absent
// from both GCS and the local fallback directory. Callers should map it to 404.
var errReviewNotFound = errors.New("review not found")

// fetchReviewBytes loads the review HTML for the given filename, trying GCS
// first (if configured) and falling back to the local ReviewsDir. Mirrors the
// resolution order in handleReviewFromGCS so both endpoints serve identical
// bytes for the same filename.
func (s *Server) fetchReviewBytes(ctx context.Context, filename string) ([]byte, error) {
	if s.gcsClient != nil && s.gcsClient.BucketName() != "" {
		// Bound the GCS fetch with a 10s timeout. It still inherits cancellation
		// from the request context, so a client disconnect aborts the fetch —
		// which is the behavior we want.
		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		content, err := s.gcsClient.GetReviewContent(fetchCtx, filename)
		if err == nil {
			return content, nil
		}
		if !strings.Contains(err.Error(), "not found") {
			log.Printf("[API/review] GCS error for %s: %v (falling back to local)", filename, err)
		}
	}

	localPath := filepath.Join(s.cfg.ReviewsDir, filename)
	content, err := os.ReadFile(localPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errReviewNotFound
		}
		return nil, err
	}
	return content, nil
}

// commitSHAFromFilename parses the SHA segment out of either an immutable run
// path or a canonical review filename. Returns empty string if the filename is
// malformed.
func commitSHAFromFilename(filename string) string {
	if !strings.HasSuffix(filename, ".html") {
		return ""
	}
	trimmed := strings.TrimSuffix(filepath.ToSlash(filename), ".html")
	segments := strings.Split(trimmed, "/")
	if len(segments) == 6 && segments[0] == "runs" {
		return segments[4]
	}
	trimmed = filepath.Base(trimmed)
	idx := strings.LastIndex(trimmed, "_")
	if idx < 0 || idx == len(trimmed)-1 {
		return ""
	}
	return trimmed[idx+1:]
}

func immutableReviewPath(reviewRunJSON, owner, repo string, prNumber int) string {
	return immutableReviewArtifactPath(reviewRunJSON, owner, repo, prNumber, ".html")
}

func immutableReviewArtifactPath(reviewRunJSON, owner, repo string, prNumber int, extension string) string {
	if reviewRunJSON == "" {
		return ""
	}
	var info payload.ReviewRunInfo
	if err := json.Unmarshal([]byte(reviewRunJSON), &info); err != nil || !isSafeRunID(info.RunID) {
		return ""
	}
	artifactPath := info.HTMLPath
	if extension == ".json" {
		artifactPath = info.JSONPath
	} else if extension != ".html" {
		return ""
	}
	cleaned := filepath.ToSlash(filepath.Clean(artifactPath))
	segments := strings.Split(cleaned, "/")
	if len(segments) != 6 || segments[0] != "runs" || segments[1] != owner || segments[2] != repo ||
		segments[3] != strconv.Itoa(prNumber) || !isSafeSHA(segments[4]) || segments[5] != info.RunID+extension {
		return ""
	}
	return cleaned
}

// shaPrefixMatch returns true if either SHA is a prefix of the other. Used to
// compare a short (7-char) SHA from a filename against the full SHA stored on
// the PR row.
func shaPrefixMatch(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if len(a) <= len(b) {
		return strings.HasPrefix(b, a)
	}
	return strings.HasPrefix(a, b)
}

func pinnedSHAMatches(pin, served string) bool {
	if pin == "" {
		return true
	}
	if served == "" {
		return false
	}
	pin = strings.ToLower(pin)
	served = strings.ToLower(served)
	if isFullSHA(pin) {
		return pin == served
	}
	return shaPrefixMatch(pin, served)
}

func runIDFromFilename(filename string) string {
	if !strings.HasSuffix(filename, ".html") {
		return ""
	}
	trimmed := strings.TrimSuffix(filepath.ToSlash(filename), ".html")
	segments := strings.Split(trimmed, "/")
	if len(segments) == 6 && segments[0] == "runs" && isSafeRunID(segments[5]) {
		return segments[5]
	}
	return ""
}

func (s *Server) servedReviewSHA(pr *db.PR, owner, repo string, prNumber int, filename, runID string, sidecar *payload.Payload) string {
	if sidecar != nil && sidecar.CommitSHA != "" {
		return sidecar.CommitSHA
	}
	fileRunID := runID
	if fileRunID == "" {
		fileRunID = runIDFromFilename(filename)
	}
	if fileRunID != "" {
		if run, err := s.db.GetReviewRun(fileRunID); err == nil && run != nil &&
			strings.EqualFold(run.RepoOwner, owner) && strings.EqualFold(run.RepoName, repo) &&
			run.PRNumber == prNumber && run.CommitSHA != "" {
			return run.CommitSHA
		}
	}
	fileSHA := commitSHAFromFilename(filename)
	if pr != nil && pr.Status == "completed" && pr.ReviewHTMLPath != "" &&
		filename == filepath.Clean(pr.ReviewHTMLPath) && pr.LastCommitSHA != "" &&
		(fileSHA == "" || shaPrefixMatch(strings.ToLower(fileSHA), strings.ToLower(pr.LastCommitSHA))) {
		return pr.LastCommitSHA
	}
	return fileSHA
}

// isSafeSHA validates a user-supplied ?sha= value: hex chars only, length 4-64.
// Rejects anything that could be smuggled into a filesystem path.
func isSafeSHA(s string) bool {
	if len(s) < 4 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// isSafeRunID validates the generated run-{32 lowercase hex} identifier before
// it is interpolated into either a GCS object name or a local filesystem path.
func isSafeRunID(s string) bool {
	if len(s) != 36 || !strings.HasPrefix(s, "run-") {
		return false
	}
	for _, r := range strings.TrimPrefix(s, "run-") {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// buildReviewURL composes the public URL for the rendered HTML view of a
// review, so a caller can hand the link to the user. Scheme resolution order:
// X-Forwarded-Proto (set by typical reverse proxies / managed runtimes),
// then r.TLS, then http as the dev-loop fallback.
func buildReviewURL(r *http.Request, filename string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	// X-Forwarded-Proto may carry a comma-separated list across chained
	// proxies (e.g. "https, http"); use only the first hop, and ignore the
	// header entirely unless it's a recognized scheme so a smuggled value
	// can't leak into the URL.
	if fwd := r.Header.Get("X-Forwarded-Proto"); fwd != "" {
		first := strings.ToLower(strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0]))
		if first == "http" || first == "https" {
			scheme = first
		}
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return fmt.Sprintf("%s://%s/reviews/%s", scheme, host, filename)
}
