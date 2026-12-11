package server

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsFullSHAAcceptsSHA1AndSHA256(t *testing.T) {
	assert.True(t, isFullSHA(strings.Repeat("a", 40)))
	assert.True(t, isFullSHA(strings.Repeat("a", 64)))
	assert.False(t, isFullSHA(strings.Repeat("a", 41)))
	assert.False(t, isFullSHA(strings.Repeat("a", 7)))
}

func TestApprovalAdmissionAcceptsSHA256Heads(t *testing.T) {
	s, _, user, f := newApprovalAPITestServer(t)
	sha := strings.Repeat("a", 64)
	f.mu.Lock()
	f.head = sha
	f.base = strings.Repeat("b", 64)
	f.mu.Unlock()
	w := approvalAPICall(s, user, "POST", "/api/v1/approval-scans", approvalAPIBody(sha, 1), "sha256-key")
	assert.Equal(t, 202, w.Code, w.Body.String())

	bad := approvalAPICall(s, user, "POST", "/api/v1/approval-scans", approvalAPIBody(strings.Repeat("a", 41), 1), "bad-sha-key")
	assert.Equal(t, 400, bad.Code, bad.Body.String())
}
