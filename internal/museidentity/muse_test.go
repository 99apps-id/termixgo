package museidentity

import (
	"regexp"
	"strings"
	"testing"
)

// TestUserAgentCarriesTheCapturedIdentity pins the shape a real `muse exec`
// 1.4.25 sent: the version, the mode, the platform and the 40-hex build id.
func TestUserAgentCarriesTheCapturedIdentity(t *testing.T) {
	agent := UserAgent()
	if !strings.HasPrefix(agent, "muse-build/1.4.25 (non-interactive; ") {
		t.Errorf("User-Agent = %q, want the muse-build 1.4.25 non-interactive identity", agent)
	}
	if !strings.HasSuffix(agent, "; build 277a7fe7b7a0138f86e86ee242b96cdde25dfe2b)") {
		t.Errorf("User-Agent = %q, want the captured build id", agent)
	}
	if !regexp.MustCompile(`^muse-build/\d+\.\d+\.\d+ \(non-interactive; [a-z]+-[a-z0-9_]+; build [0-9a-f]{40}\)$`).MatchString(agent) {
		t.Errorf("User-Agent = %q does not have the real client's shape", agent)
	}
}
