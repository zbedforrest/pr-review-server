package server

import (
	"net/http"
	"regexp"
	"strings"
)

const reviewReportCSP = "default-src 'none'; " +
	"script-src 'unsafe-inline' https://cdnjs.cloudflare.com/ajax/libs/highlight.js/11.9.0/; " +
	"style-src 'unsafe-inline' https://cdnjs.cloudflare.com/ajax/libs/highlight.js/11.9.0/; " +
	"img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

var (
	canonicalReviewObject = regexp.MustCompile(`^[A-Za-z0-9._-]+_[0-9]+_[0-9A-Fa-f]{4,64}\.(html|json)$`)
	reviewPathSegment     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reviewPRNumber        = regexp.MustCompile(`^[0-9]+$`)
)

// isServableReviewObject reports whether name (cleaned, slash separated) is a
// review report or findings sidecar: either the canonical
// {owner}_{repo}_{pr}_{sha}.{html,json} alias or an immutable
// runs/{owner}/{repo}/{pr}/{sha}/{run-id}.{html,json} artifact.
func isServableReviewObject(name string) bool {
	if canonicalReviewObject.MatchString(name) {
		return true
	}
	segments := strings.Split(name, "/")
	if len(segments) != 6 || segments[0] != "runs" {
		return false
	}
	if !reviewPathSegment.MatchString(segments[1]) || !reviewPathSegment.MatchString(segments[2]) ||
		!reviewPRNumber.MatchString(segments[3]) || !isSafeSHA(segments[4]) {
		return false
	}
	file := segments[5]
	for _, ext := range []string{".html", ".json"} {
		if strings.HasSuffix(file, ext) {
			return isSafeRunID(strings.TrimSuffix(file, ext))
		}
	}
	return false
}

func setReviewObjectHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if strings.HasPrefix(contentType, "text/html") {
		w.Header().Set("Content-Security-Policy", reviewReportCSP)
	}
}
