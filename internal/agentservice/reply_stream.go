package agentservice

import (
	"context"
	"errors"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// ReplySink receives only consecutive fragments of the final reviewed text.
// Calls are synchronous and ordered. A blocking sink must observe ctx.Done().
// Returning nil accepts a fragment, not a platform delivery acknowledgement.
type ReplySink func(ctx context.Context, text string) error

// WriteReviewed is for trusted bindings after review and terminal policy. Never
// attach the sink to a model, a tool, a partial draft or a progress event.
// The live check belongs to the caller, not the recipient of the text.
func (emit ReplySink) WriteReviewed(ctx context.Context, text string, live func() error) (err error) {
	if emit == nil || ctx == nil || live == nil || !utf8.ValidString(text) {
		return pluginlife.ErrOperation
	}
	defer func() {
		if recover() != nil {
			err = errors.New("agent reply callback panicked")
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := live(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil || text == "" {
			return err
		}
		// Chunk size is a transport detail, not a limit on the total reply.
		n := min(len(text), 2048)
		for n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		if err := emit(ctx, text[:n]); err != nil {
			return err
		}
		text = text[n:]
	}
}
