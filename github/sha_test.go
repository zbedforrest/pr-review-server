package github

import (
	"strings"
	"testing"
)

func TestFullSHAHelpers(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("b", 64)
	upperSHA256 := strings.Repeat("B", 64)

	for _, valid := range []string{sha1, sha256, upperSHA256} {
		if !IsFullSHA(valid) {
			t.Errorf("IsFullSHA(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("g", 40), strings.Repeat("g", 64)} {
		if IsFullSHA(invalid) {
			t.Errorf("IsFullSHA(%q) = true, want false", invalid)
		}
		if IsLowerFullSHA(invalid) {
			t.Errorf("IsLowerFullSHA(%q) = true, want false", invalid)
		}
	}
	if !IsLowerFullSHA(sha1) || !IsLowerFullSHA(sha256) {
		t.Error("IsLowerFullSHA rejected lowercase 40/64-char SHA")
	}
	if IsLowerFullSHA(upperSHA256) {
		t.Error("IsLowerFullSHA accepted uppercase hex")
	}
}
