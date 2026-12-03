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

func TestApprovalAdmissionRejectsSHA256Heads(t *testing.T) {
	s, _, user, _ := newApprovalAPITestServer(t)
	w := approvalAPICall(s, user, "POST", "/api/v1/approval-scans", approvalAPIBody(strings.Repeat("a", 64), 1), "sha256-key")
	assert.Equal(t, 400, w.Code, w.Body.String())
}
