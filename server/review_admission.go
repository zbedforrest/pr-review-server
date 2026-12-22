package server

import (
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"pr-review-server/db"
)

// reviewAdmissionDenial is why a user-requested review was refused before it
// reached the poller.
type reviewAdmissionDenial struct {
	status  int
	code    string
	message string
}

// checkReviewTarget refuses a user-requested review of a repository outside
// the configured organization and REVIEW_EXTRA_TARGETS.
func (s *Server) checkReviewTarget(owner, repo string) *reviewAdmissionDenial {
	if s.cfg != nil && !s.cfg.ReviewTargetAllowed(owner, repo) {
		return &reviewAdmissionDenial{http.StatusForbidden, "target_not_allowed",
			fmt.Sprintf("%s/%s is outside the repositories this deployment reviews", owner, repo)}
	}
	return nil
}

// checkUserReviewCap refuses a non-admin's request once they have requested
// USER_REVIEW_DAILY_CAP reviews this UTC day. A count that cannot be read
// refuses too, since reviews spend money.
func (s *Server) checkUserReviewCap(user *db.User) *reviewAdmissionDenial {
	if user == nil || s.cfg == nil || s.cfg.UserReviewDailyCap <= 0 || s.isAdmin(user) {
		return nil
	}
	limit := s.cfg.UserReviewDailyCap
	used, err := s.userReviewsToday(user.ID, time.Now(), limit)
	if err != nil {
		log.Printf("[API] review admission: could not count today's reviews for user %d: %v", user.ID, err)
		return &reviewAdmissionDenial{http.StatusInternalServerError, "database_error", "failed to count today's review requests"}
	}
	if used >= limit {
		return &reviewAdmissionDenial{http.StatusTooManyRequests, "daily_review_cap",
			fmt.Sprintf("you have requested %d reviews today, the daily limit. It resets at 00:00 UTC", limit)}
	}
	return nil
}

// userReviewsToday counts the runs this user requested since midnight UTC,
// whatever became of them, stopping at limit.
func (s *Server) userReviewsToday(userID int, now time.Time, limit int) (int, error) {
	runs, err := s.db.ListReviewRuns(db.ReviewRunFilter{RequestedBy: userID, Limit: min(limit, db.MaxReviewRunListLimit)})
	if err != nil {
		return 0, err
	}
	y, m, d := now.UTC().Date()
	since := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	n := 0
	for _, run := range runs {
		if !run.AcceptedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

// admitUnderUserCap rechecks the user's daily cap and runs admit while holding
// that user's admission lock, so parallel requests cannot all pass one count
// before any of their runs exists. admit must create the run row before it
// returns.
func (s *Server) admitUnderUserCap(user *db.User, admit func() error) (*reviewAdmissionDenial, error) {
	if user == nil {
		return nil, admit()
	}
	lock, _ := s.userAdmissionLocks.LoadOrStore(user.ID, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if denial := s.checkUserReviewCap(user); denial != nil {
		return denial, nil
	}
	return nil, admit()
}

// admitLegacyReview applies the target and per-user limits for the legacy
// review endpoints, writing the refusal as plain text.
func (s *Server) admitLegacyReview(w http.ResponseWriter, endpoint string, user *db.User, owner, repo string) bool {
	denial := s.checkReviewTarget(owner, repo)
	if denial == nil {
		denial = s.checkUserReviewCap(user)
	}
	if denial == nil {
		return true
	}
	writeLegacyDenial(w, endpoint, owner, repo, denial)
	return false
}

func writeLegacyDenial(w http.ResponseWriter, endpoint, owner, repo string, denial *reviewAdmissionDenial) {
	log.Printf("[API] %s: refused %s/%s: %s", endpoint, owner, repo, denial.code)
	http.Error(w, denial.message, denial.status)
}

func userIDOf(user *db.User) *int {
	if user == nil {
		return nil
	}
	return &user.ID
}
