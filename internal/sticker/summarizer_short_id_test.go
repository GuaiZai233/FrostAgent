package sticker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSummarizerShortImportedID(t *testing.T) {
	for _, mode := range []string{"success", "read failure", "vision failure", "canceled commit"} {
		t.Run(mode, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "短"
			if err := store.Add(id, "fixture.gif", []byte("GIF89a fixture")); err != nil {
				t.Fatal(err)
			}
			vision := &mockVisionCaller{desc: "fixture"}
			worker := NewInactiveSummarizer(store, vision, nil)
			if mode == "read failure" {
				if err := os.Remove(filepath.Join(store.Dir(), "fixture.gif")); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "vision failure" {
				vision.err = errors.New("vision unavailable")
			}
			if mode == "canceled commit" {
				NewStealer(store, worker).SetPolicy(&CollectionPolicy{Commit: func(fn func() error) error {
					if vision.getCalled() != 0 {
						return context.Canceled
					}
					return fn()
				}})
			}
			worker.process(summaryJob{id, worker.gate.snapshot()})
			entry, ok := store.Get(id)
			if !ok || (vision.getCalled() == 1) != (mode != "read failure") {
				t.Fatalf("entry=%+v calls=%d", entry, vision.getCalled())
			}
			if mode == "success" {
				if entry.Status != StatusReady || entry.Description != vision.desc {
					t.Fatal(entry)
				}
			} else if entry.Status != StatusUnsummarized || entry.Description != "" {
				t.Fatal(entry)
			}
		})
	}
}
