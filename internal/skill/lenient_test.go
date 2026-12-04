package skill

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/99apps-id/termixgo/internal/config"
)

// A third-party skill with an unquoted colon in its description is invalid
// YAML. It must still parse, and it must not take the other skills down.
func TestParseToleratesAColonInTheDescription(t *testing.T) {
	doc := "---\nname: codebase-memory\ndescription: Use the graph. Triggers on: explore the codebase, who calls this.\n---\n\n# Body\n"
	got, body, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.Name != "codebase-memory" || got.Description != "Use the graph. Triggers on: explore the codebase, who calls this." {
		t.Errorf("frontmatter = %+v", got)
	}
	if body != "\n# Body\n" && body != "# Body\n" {
		t.Errorf("body = %q", body)
	}
}

func TestParseLenientFoldsContinuationLinesAndQuotes(t *testing.T) {
	doc := "---\nname: 'quoted'\ndescription: first: part\n  second part\n---\nbody"
	got, _, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.Name != "quoted" || got.Description != "first: part second part" {
		t.Errorf("frontmatter = %+v", got)
	}
}

func TestParseStillRejectsAHeaderWithNoUsableKeys(t *testing.T) {
	if _, _, err := Parse([]byte("---\nname: [unclosed\ndescription: x\n---\nbody")); err == nil {
		t.Fatalf("a typo such as an unclosed bracket must still be an error")
	}
}

func TestDiscoverSurvivesOneMalformedUserSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.EnvHome, home)
	dir := filepath.Join(home, "skills", "codebase-memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := "---\nname: codebase-memory\ndescription: Triggers on: explore the codebase\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	skills, err := Discover(t.TempDir())
	if err != nil {
		t.Fatalf("Discover must not fail on one malformed skill: %v", err)
	}
	var found, builtinSeen bool
	for _, item := range skills {
		if item.Name == "codebase-memory" && item.Scope == "user" {
			found = true
		}
		if item.Scope == "builtin" {
			builtinSeen = true
		}
	}
	if !found || !builtinSeen {
		t.Errorf("user skill found=%v, builtin skills present=%v", found, builtinSeen)
	}
}
