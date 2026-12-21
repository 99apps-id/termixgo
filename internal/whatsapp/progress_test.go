package whatsapp

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

// TestProgressTrackerSendsThenEdits pins the WhatsApp progress card: the
// first line of a turn sends one message, later tool lines edit that same
// message, and the next turn's opening line starts a fresh message, which
// is how the terminal and Telegram surface tool calls.
func TestProgressTrackerSendsThenEdits(t *testing.T) {
	var sent []string
	var edited []string
	editFail := false
	tracker := &progressTracker{
		ids: map[string]types.MessageID{},
		send: func(_ context.Context, _, text string) (types.MessageID, error) {
			sent = append(sent, text)
			return types.MessageID("m1"), nil
		},
		edit: func(_ context.Context, _ string, _ types.MessageID, text string) error {
			if editFail {
				return errors.New("edit refused")
			}
			edited = append(edited, text)
			return nil
		},
	}
	ctx := context.Background()
	tracker.show(ctx, "chat@s.whatsapp.net", "Working...")
	if len(sent) != 0 {
		t.Fatalf("sent=%v, want no Working... placeholder message", sent)
	}
	tracker.show(ctx, "chat@s.whatsapp.net", "Running read_file...")
	tracker.show(ctx, "chat@s.whatsapp.net", "Ran read_file")
	if len(sent) != 1 || len(edited) != 1 {
		t.Fatalf("sent=%v edited=%v, want one send and one edit", sent, edited)
	}
	// A failed edit falls back to a fresh send so progress never goes dark.
	editFail = true
	tracker.show(ctx, "chat@s.whatsapp.net", "Running run_command...")
	if len(sent) != 2 {
		t.Fatalf("sent=%v, want a fallback send after the failed edit", sent)
	}
	// The next turn opens with "Working..." which sends nothing and resets the
	// message ID so the next real status line starts a fresh message.
	editFail = false
	tracker.show(ctx, "chat@s.whatsapp.net", "Working...")
	if len(sent) != 2 {
		t.Fatalf("sent=%v, want no Working... message on new turn", sent)
	}
	tracker.show(ctx, "chat@s.whatsapp.net", "Running grep_search...")
	if len(sent) != 3 {
		t.Fatalf("sent=%v, want a fresh message for the new turn", sent)
	}
	// Blank lines and unknown chats send nothing.
	tracker.show(ctx, "", "Running read_file...")
	tracker.show(ctx, "chat@s.whatsapp.net", "  ")
	if len(sent) != 3 {
		t.Fatalf("sent=%v, want no send for blank input", sent)
	}
}
