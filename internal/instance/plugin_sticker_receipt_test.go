//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/admincmd"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
)

func TestPluginStickerCommittedCollectionSurvivesFormatterLoss(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "duplicate"}[duplicate], func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "receipt").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			admin := enableStickerPlugin(t, m, id)
			item := m.instances[id]
			r := item.runtime
			assets := r.assembly.services.stickers
			call := stickerCall{stickerHost: activeStickerHost(t, r), run: stickerRun(id)}
			call.run.TempChat = &llm.TempChat{NoMemory: true}
			if err := item.config.Update(admincmd.AdminQQIDsEnv, call.run.ActorUserID, false); err != nil {
				t.Fatal(err)
			}
			data := []byte("GIF89a receipt fixture")
			key := sticker.HashBytes(data)
			weight := 1
			if duplicate {
				if err := assets.store.Add(key, key+".gif", data); err != nil {
					t.Fatal(err)
				}
				weight++
			}
			const message = "fixture-message"
			assets.stealer.ObserveScoped(call.run.SessionID, message, 0, call.run.ObservationScope, nil, false)
			loads := 0
			call.run.LoadObservedSticker = func(context.Context, string, int) ([]byte, error) {
				loads++
				// Invocation already produced a valid decision. Lose the formatter
				// deterministically without revoking the host's commit permission.
				return data, call.session.Close()
			}
			verify := func(out string) {
				t.Helper()
				var got struct {
					Success   bool   `json:"success"`
					StickerID string `json:"sticker_id"`
					MessageID string `json:"message_id"`
					Duplicate *bool  `json:"duplicate"`
				}
				if json.Unmarshal([]byte(out), &got) != nil || !got.Success || got.StickerID != key || got.MessageID != message || got.Duplicate == nil || *got.Duplicate != duplicate {
					t.Fatalf("lost committed collection receipt: %s", out)
				}
				if entry, ok := assets.store.Get(key); !ok || entry.Weight != weight || loads != 1 {
					t.Fatalf("lost or replayed collection: %+v loads=%d", entry, loads)
				}
			}
			verify(stickerDialogue(t, r, call.run, "steal_sticker", `{}`, true))
			if err := r.reloadPlugin(t.Context(), admin.id); err != nil {
				t.Fatal(err)
			}
			verify(call.collectionReceipt(t.Context(), sticker.StealResult{ID: key, Duplicate: duplicate}, message))
			admin.action("disable")
			verify(call.collectionReceipt(t.Context(), sticker.StealResult{ID: key, Duplicate: duplicate}, message))
		})
	}
}
