package agentservice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestReplySinkBoundaries(t *testing.T) {
	text := strings.Repeat("a", 2047) + "🦊" + strings.Repeat("界", 1100)
	var chunks []string
	emit := ReplySink(func(_ context.Context, part string) error {
		if part == "" || !utf8.ValidString(part) || len(part) > 2048 {
			t.Error("invalid fragment")
		}
		chunks = append(chunks, part)
		return nil
	})
	live := func() error { return nil }
	if err := emit.WriteReviewed(t.Context(), text, live); err != nil || len(chunks) < 2 || strings.Join(chunks, "") != text {
		t.Fatalf("lost output: %d chunks, err=%v", len(chunks), err)
	}
	chunks = nil
	if err := emit.WriteReviewed(t.Context(), text+"\xff", live); !errors.Is(err, pluginlife.ErrOperation) || len(chunks) != 0 {
		t.Fatal("invalid suffix released a prefix")
	}
	if err := emit.WriteReviewed(t.Context(), text, nil); !errors.Is(err, pluginlife.ErrOperation) || len(chunks) != 0 {
		t.Fatal("stream missing its owner check")
	}
	checks := 0
	err := emit.WriteReviewed(t.Context(), "last", func() error {
		checks++
		if checks > 1 {
			return pluginlife.ErrRetired
		}
		return nil
	})
	if !errors.Is(err, pluginlife.ErrRetired) || len(chunks) != 1 {
		t.Fatal("retirement in the last callback was ignored")
	}
}
