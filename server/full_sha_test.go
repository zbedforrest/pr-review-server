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
