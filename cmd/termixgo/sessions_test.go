package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/99apps-id/termixgo/internal/agent"
)

// The changelog ships beside the binary in a release and at the repository
// root in a checkout, so printing it must work from the source tree.
func TestRunChangelogPrintsTheReleaseNotes(t *testing.T) {
	var buf bytes.Buffer
	if err := runChangelog(&buf); err != nil {
		t.Fatalf("runChangelog: %v", err)
	}
	if !strings.Contains(buf.String(), "# Changelog") {
		t.Errorf("changelog output does not start with the release notes")
	}
}

func TestRunSessionsCLI(t *testing.T) {
	// Set isolated state dir
	home := t.TempDir()
	t.Setenv("TERMIXGO_HOME", home)

	var buf bytes.Buffer

	// 1. List when empty
	buf.Reset()
	if err := runSessions([]string{"list"}, &buf); err != nil {
		t.Fatalf("runSessions list: %v", err)
	}
	if !strings.Contains(buf.String(), "No saved sessions yet") {
		t.Errorf("expected empty sessions message, got: %s", buf.String())
	}

	// 2. Create a dummy session
	session := agent.NewSession("test-model", "test-workspace")
	session.SetTitle("Feature Implementation")
	session.AddUser("Please implement this")
	session.AddAssistant("Here is the solution", "", nil, nil)
	if err := session.Save(); err != nil {
		t.Fatalf("save session: %v", err)
	}
	id := session.ID()

	// 3. List with session
	buf.Reset()
	if err := runSessions([]string{"list"}, &buf); err != nil {
		t.Fatalf("runSessions list: %v", err)
	}
	if !strings.Contains(buf.String(), "Saved sessions (1)") || !strings.Contains(buf.String(), id) {
		t.Errorf("expected session in list output, got: %s", buf.String())
	}

	// 4. Search session
	buf.Reset()
	if err := runSessions([]string{"search", "Feature"}, &buf); err != nil {
		t.Fatalf("runSessions search: %v", err)
	}
	if !strings.Contains(buf.String(), "Matching sessions (1)") || !strings.Contains(buf.String(), "Feature Implementation") {
		t.Errorf("expected matching session in search output, got: %s", buf.String())
	}

	// 5. Export session
	buf.Reset()
	if err := runSessions([]string{"export", id}, &buf); err != nil {
		t.Fatalf("runSessions export: %v", err)
	}
	if !strings.Contains(buf.String(), "# Feature Implementation") || !strings.Contains(buf.String(), "Please implement this") {
		t.Errorf("expected markdown export, got: %s", buf.String())
	}

	// 6. Rename session
	buf.Reset()
	if err := runSessions([]string{"rename", id, "New Title Here"}, &buf); err != nil {
		t.Fatalf("runSessions rename: %v", err)
	}
	if !strings.Contains(buf.String(), "Renamed session") || !strings.Contains(buf.String(), "New Title Here") {
		t.Errorf("expected rename output, got: %s", buf.String())
	}

	// 7. Delete session
	buf.Reset()
	if err := runSessions([]string{"delete", id}, &buf); err != nil {
		t.Fatalf("runSessions delete: %v", err)
	}
	if !strings.Contains(buf.String(), "Deleted session") {
		t.Errorf("expected delete output, got: %s", buf.String())
	}
}

// Fork copies a session under a new id without touching the original, and
// clean removes only sessions older than the cutoff.
func TestRunSessionsForkAndClean(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TERMIXGO_HOME", home)

	session := agent.NewSession("test-model", "test-workspace")
	session.SetTitle("Original")
	session.AddUser("Please implement this")
	session.AddAssistant("Here is the solution", "", nil, nil)
	if err := session.Save(); err != nil {
		t.Fatalf("save session: %v", err)
	}
	original := session.ID()

	var buf bytes.Buffer
	if err := runSessions([]string{"fork", original, "--title", "Branch"}, &buf); err != nil {
		t.Fatalf("runSessions fork: %v", err)
	}
	if !strings.Contains(buf.String(), "Forked session "+original+" to ") {
		t.Errorf("expected fork output, got: %s", buf.String())
	}
	forked := strings.TrimSpace(strings.TrimPrefix(buf.String(), "Forked session "+original+" to "))
	if forked == "" || forked == original {
		t.Fatalf("fork must mint a new id, got %q", buf.String())
	}
	if summaries, err := agent.ListSessions(); err != nil || len(summaries) != 2 {
		t.Fatalf("list after fork = %v, %v; want 2 sessions", summaries, err)
	}

	// A default clean keeps fresh sessions; a 1ns cutoff removes them.
	buf.Reset()
	if err := runSessions([]string{"clean", "--dry-run"}, &buf); err != nil {
		t.Fatalf("runSessions clean dry-run: %v", err)
	}
	if !strings.Contains(buf.String(), "0 session(s)") {
		t.Errorf("fresh sessions must survive the default clean, got: %s", buf.String())
	}
	buf.Reset()
	if err := runSessions([]string{"clean", "--older-than", "1ns"}, &buf); err != nil {
		t.Fatalf("runSessions clean: %v", err)
	}
	if !strings.Contains(buf.String(), "Deleted 2 session(s)") {
		t.Errorf("expected both sessions deleted, got: %s", buf.String())
	}

	// Bad ages are refused before anything is touched.
	if err := runSessions([]string{"clean", "--older-than", "soon"}, &buf); err == nil {
		t.Errorf("an unparsable age must fail")
	}
}

func TestParseOlderThan(t *testing.T) {
	for input, want := range map[string]time.Duration{
		"30d": 30 * 24 * time.Hour,
		"2w":  2 * 7 * 24 * time.Hour,
		"12h": 12 * time.Hour,
		"45m": 45 * time.Minute,
	} {
		if got, err := parseOlderThan(input); err != nil || got != want {
			t.Errorf("parseOlderThan(%q) = %v, %v; want %v", input, got, err, want)
		}
	}
	for _, bad := range []string{"", "0d", "-3d", "soon", "1x"} {
		if _, err := parseOlderThan(bad); err == nil {
			t.Errorf("parseOlderThan(%q) must fail", bad)
		}
	}
}
