package telegram

import (
	"strings"
	"testing"
)

func TestActivityCardAddInvalidUTF8DoesNotPanic(t *testing.T) {
	var card activityCard
	invalid := strings.Repeat("\x80", activityRowLimit+10)
	card.add("run_command", invalid, true, false)
	if len(card.rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(card.rows))
	}
	if !strings.HasSuffix(card.rows[0].text, "...") {
		t.Fatalf("text = %q, want ellipsis suffix", card.rows[0].text)
	}
}

func TestActivityCardAddIgnoresBlankLines(t *testing.T) {
	var card activityCard
	card.add("run_command", "   \n\t  ", true, false)
	if len(card.rows) != 0 {
		t.Fatalf("rows = %d, want 0", len(card.rows))
	}
}
