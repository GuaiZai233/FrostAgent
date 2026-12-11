package toolhistory

import (
	"encoding/json"
	"errors"
	"time"
)

const maxReadChars = 8000

var ErrReadOffset = errors.New("tool history read offset exceeds record length")

type ReadArgs struct {
	Ref    string `json:"read_target_ref_id"`
	Offset int    `json:"offset"`
	Limit  *int   `json:"limit"`
}

func (a ReadArgs) limit() int {
	if a.Limit == nil {
		return maxReadChars
	}
	return *a.Limit
}

func (a ReadArgs) ValidPage() bool {
	return a.Offset >= 0 && a.limit() >= 1 && a.limit() <= maxReadChars
}

// EncodePage serializes an already projected record in the read_tool_history
// format. The same encoder verifies archived copies of a redacted record.
func (a ReadArgs) EncodePage(record Record) (string, error) {
	if !a.ValidPage() {
		return "", errors.New("invalid tool history read arguments")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	text := []rune(string(data))
	if a.Offset > len(text) {
		return "", ErrReadOffset
	}
	limit := a.limit()
	if a.Offset == 0 && len(text) <= limit {
		return string(data), nil
	}
	end := a.Offset + min(limit, len(text)-a.Offset)
	var next *int
	if end < len(text) {
		next = &end
	}
	page := struct {
		Ref    string `json:"ref_id"`
		Offset int    `json:"offset"`
		Next   *int   `json:"next_offset"`
		Total  int    `json:"total_chars"`
		JSON   string `json:"record_json"`
	}{record.RefID, a.Offset, next, len(text), string(text[a.Offset:end])}
	data, err = json.Marshal(page)
	return string(data), err
}

func (a ReadArgs) matchesProjection(projected Record, body string) bool {
	matches := func(candidate Record) bool {
		page, err := a.EncodePage(candidate)
		return err == nil && page == body
	}
	if matches(projected) {
		return true
	}
	if projected.State == "running" || projected.CompletedAt.IsZero() {
		return false
	}

	// Before completion the archive exposes no tool data or model result.
	// An executed record already has the execution timestamp retained at completion.
	earlier := projected
	earlier.Restricted = true
	earlier.ModelResultRaw = ""
	if projected.State == "complete" {
		earlier.State = "executed"
		if matches(earlier.ForModel()) {
			return true
		}
	}
	earlier.State = "running"
	earlier.CompletedAt = time.Time{}
	return matches(earlier.ForModel())
}
