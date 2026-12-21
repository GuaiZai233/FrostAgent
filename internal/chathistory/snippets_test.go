package chathistory

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestSnippetsShareBudgetBetweenContentAndImageDescription(t *testing.T) {
	record := fixtureRecord("fixture-image-budget", "needle 描述正文")
	record.ImageDescription = strings.Repeat("图", 2000) + "TAIL-MARKER"
	originalImage := record.ImageDescription

	hits := Snippets([]Record{record}, []string{"needle"})
	if len(hits) != 1 {
		t.Fatalf("expected one hit, got %d", len(hits))
	}
	hit := hits[0]
	contentRunes, imageRunes := len([]rune(hit.Content)), len([]rune(hit.ImageDescription))
	if !hit.Truncated || hit.Content != "needle 描述正文" || contentRunes+imageRunes != 1200 {
		t.Fatalf("content and image description must share the per-record budget: content=%d image=%d truncated=%t", contentRunes, imageRunes, hit.Truncated)
	}
	if !strings.HasPrefix(originalImage, hit.ImageDescription) || strings.Contains(hit.ImageDescription, "TAIL-MARKER") {
		t.Fatalf("image description is not a bounded exact prefix: len=%d", imageRunes)
	}
	if record.ImageDescription != originalImage {
		t.Fatal("Snippets modified the caller's record")
	}
}

func TestSnippetsKeepMatchedContentBeforeImageDescription(t *testing.T) {
	record := fixtureRecord("fixture-content-full", strings.Repeat("原", 5000)+"关键词"+strings.Repeat("文", 5000))
	record.ImageDescription = "附图描述"
	originalContent := record.Content

	hits := Snippets([]Record{record}, []string{"关键词"})
	if len(hits) != 1 {
		t.Fatalf("expected one hit, got %d", len(hits))
	}
	hit := hits[0]
	if !hit.Truncated || len([]rune(hit.Content)) != 1200 || !strings.Contains(hit.Content, "关键词") {
		t.Fatalf("matched text must keep the full per-record budget: truncated=%t contentLen=%d", hit.Truncated, len([]rune(hit.Content)))
	}
	if hit.ImageDescription != "" {
		t.Fatalf("image description must be empty when matched text uses the whole budget, got %d runes", len([]rune(hit.ImageDescription)))
	}
	if record.Content != originalContent || record.ImageDescription != "附图描述" {
		t.Fatal("Snippets modified the caller's record")
	}
}

func TestSnippetsExactBudgetIsNotTruncated(t *testing.T) {
	record := fixtureRecord("fixture-fit", "0123456789")
	record.ImageDescription = strings.Repeat("描", 1190)
	hit := Snippets([]Record{record}, []string{"0123456789"})[0]
	if hit.Truncated || hit.Content != record.Content || hit.ImageDescription != record.ImageDescription {
		t.Fatalf("exact budget must be preserved: %+v", hit)
	}
}

func TestSnippetsTotalBudgetIncludesImageDescriptions(t *testing.T) {
	records := make([]Record, 10)
	for i := range records {
		records[i] = fixtureRecord("fixture-budget-"+string(rune('a'+i)), strings.Repeat("正", 600))
		records[i].ImageDescription = strings.Repeat("图", 600)
	}
	hits := Snippets(records, []string{"needle"})
	if len(hits) != 7 {
		t.Fatalf("expected 6 full hits and one partially kept hit, got %d", len(hits))
	}
	total := 0
	for i, hit := range hits {
		contentRunes, imageRunes := len([]rune(hit.Content)), len([]rune(hit.ImageDescription))
		if contentRunes+imageRunes > 1200 {
			t.Fatalf("hit %d exceeds the per-record budget: content=%d image=%d", i, contentRunes, imageRunes)
		}
		total += contentRunes + imageRunes
		if i < 6 {
			if hit.Truncated || contentRunes != 600 || imageRunes != 600 {
				t.Fatalf("hit %d should fit completely inside the total budget: content=%d image=%d truncated=%t", i, contentRunes, imageRunes, hit.Truncated)
			}
			continue
		}
		if !hit.Truncated || contentRunes != 600 || imageRunes != 200 {
			t.Fatalf("last hit must spend the remaining budget on its image description: content=%d image=%d truncated=%t", contentRunes, imageRunes, hit.Truncated)
		}
	}
	if total != 8000 {
		t.Fatalf("total snippet budget = %d, want 8000", total)
	}
}

func TestSnippetsDoNotAlterStoredOriginals(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "fixture-instance", Name: "Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	store := NewStore(db, "fixture-instance")
	original := fixtureRecord("fixture-stored-image", "needle 数据库正文")
	original.ImageDescription = strings.Repeat("图", 2000) + "原始终点"
	if err := store.Save(ctx, original); err != nil {
		t.Fatal(err)
	}
	found, err := store.Search(ctx, original.Scope, Query{Keywords: []string{"needle"}})
	if err != nil || len(found) != 1 {
		t.Fatalf("search stored record: %+v %v", found, err)
	}
	hits := Snippets(found, []string{"needle"})
	if len(hits) != 1 || !hits[0].Truncated || strings.Contains(hits[0].ImageDescription, "原始终点") {
		t.Fatalf("stored image description was not bounded: %+v", hits)
	}
	exported, err := store.Export(ctx)
	if err != nil || len(exported) != 1 || exported[0].Content != original.Content || exported[0].ImageDescription != original.ImageDescription {
		t.Fatalf("database originals changed after Snippets: %+v %v", exported, err)
	}
}

func TestSnippetsKeepKeywordWhenRemainingBudgetIsSmall(t *testing.T) {
	records := make([]Record, 0, 8)
	for i := 0; i < 6; i++ {
		record := fixtureRecord("fixture-tight-full-"+fmt.Sprint(i), "needle")
		record.ImageDescription = strings.Repeat("图", 1194)
		records = append(records, record)
	}
	seventh := fixtureRecord("fixture-tight-seventh", "needle")
	seventh.ImageDescription = strings.Repeat("图", 744)
	records = append(records, seventh)
	records = append(records, fixtureRecord("fixture-tight-last", strings.Repeat("A", 200)+"needle"))

	hits := Snippets(records, []string{"needle"})
	if len(hits) != 8 {
		t.Fatalf("expected all eight hits, got %d", len(hits))
	}
	last := hits[7]
	if !last.Truncated || last.Content != strings.Repeat("A", 44)+"needle" {
		t.Fatalf("remaining 50-rune budget must reserve room for the keyword: %q", last.Content)
	}
	total := 0
	for _, hit := range hits {
		total += len([]rune(hit.Content)) + len([]rune(hit.ImageDescription))
	}
	if total != 8000 {
		t.Fatalf("total snippet budget = %d, want 8000", total)
	}
}

func TestSnippetsDoNotReturnUnrelatedPrefixWhenKeywordDoesNotFit(t *testing.T) {
	records := make([]Record, 0, 8)
	for i := 0; i < 6; i++ {
		records = append(records, fixtureRecord("fixture-tiny-full-"+fmt.Sprint(i), strings.Repeat("正", 1200)))
	}
	records = append(records, fixtureRecord("fixture-tiny-seventh", strings.Repeat("文", 797)))
	records = append(records, fixtureRecord("fixture-tiny-last", strings.Repeat("A", 200)+"needle"))

	hits := Snippets(records, []string{"needle"})
	if len(hits) != 8 {
		t.Fatalf("expected all eight hits, got %d", len(hits))
	}
	last := hits[7]
	if !last.Truncated || last.Content != "nee" {
		t.Fatalf("3-rune budget cannot fit needle and must return its leading part, got %q", last.Content)
	}
}
