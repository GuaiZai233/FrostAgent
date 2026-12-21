package chathistory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type Store struct {
	db         *storage.DB
	instanceID string
}

func NewStore(db *storage.DB, instanceID string) *Store {
	return &Store{db: db, instanceID: instanceID}
}

const recordColumns = `id, platform, message_type, target_id, message_id, sender_id, sender_name, role, content, reply_to, occurred_at, delivery_status, model, image_description`

func (s *Store) Save(ctx context.Context, r Record) error {
	return s.SaveTx(ctx, s.db.SQL, r)
}

// SaveTx supports atomic archive imports as well as idempotent live writes.
func (s *Store) SaveTx(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, r Record) error {
	r.Scope = r.Scope.Canonical()
	if err := r.Validate(); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, s.db.Bind(`INSERT INTO chat_history
		(instance_id, `+recordColumns+`, search_text) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (instance_id, id) DO NOTHING`), s.instanceID, r.ID, r.Platform, r.MessageType,
		r.TargetID, r.MessageID, r.SenderID, r.SenderName, r.Role, r.Content, r.ReplyTo,
		r.OccurredAt.UnixMilli(), r.DeliveryStatus, r.Model, r.ImageDescription, strings.ToLower(r.Content))
	return err
}

func (s *Store) Search(ctx context.Context, scope Scope, query Query) ([]Record, error) {
	scope = scope.Canonical()
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if query.Match != "" && query.Match != "all" && query.Match != "any" {
		return nil, fmt.Errorf("keyword match must be all or any")
	}
	keywords := make([]string, 0, len(query.Keywords))
	seen := map[string]bool{}
	for _, term := range query.Keywords {
		term = strings.ToLower(strings.TrimSpace(term))
		if term == "" {
			continue
		}
		if len([]rune(term)) > 128 {
			return nil, fmt.Errorf("keyword is too long")
		}
		if !seen[term] {
			keywords = append(keywords, term)
			seen[term] = true
		}
	}
	if query.Keywords != nil && (len(keywords) == 0 || len(keywords) > 6) {
		return nil, fmt.Errorf("provide 1 to 6 keywords or omit the filter")
	}
	if !query.After.IsZero() && !query.Before.IsZero() && !query.After.Before(query.Before) {
		return nil, fmt.Errorf("after must precede before")
	}
	limit := query.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > MaxSearchResults {
		limit = MaxSearchResults
	}
	where := `instance_id = ? AND platform = ? AND message_type = ? AND target_id = ?`
	args := []any{s.instanceID, scope.Platform, scope.MessageType, scope.TargetID}
	clauses := make([]string, 0, len(keywords))
	for _, term := range keywords {
		// Treat SQL wildcard characters as literal parts of the keyword.
		term = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(term)
		clauses = append(clauses, `search_text LIKE ? ESCAPE '!'`)
		args = append(args, "%"+term+"%")
	}
	if len(clauses) > 0 {
		join := " AND "
		if query.Match == "any" {
			join = " OR "
		}
		where += " AND (" + strings.Join(clauses, join) + ")"
	}
	if !query.After.IsZero() {
		where += " AND occurred_at >= ?"
		args = append(args, query.After.UnixMilli())
	}
	if !query.Before.IsZero() {
		where += " AND occurred_at < ?"
		args = append(args, query.Before.UnixMilli())
	}
	args = append(args, limit)
	rows, err := s.db.SQL.QueryContext(ctx, s.db.Bind(`SELECT `+recordColumns+` FROM chat_history WHERE `+where+` ORDER BY occurred_at DESC, id DESC LIMIT ?`), args...)
	if err != nil {
		return nil, err
	}
	return readRecords(rows)
}

// Export retains complete originals. Retrieval snippets never replace them.
func (s *Store) Export(ctx context.Context) ([]Record, error) {
	rows, err := s.db.SQL.QueryContext(ctx, s.db.Bind(`SELECT `+recordColumns+` FROM chat_history WHERE instance_id = ? ORDER BY occurred_at, id`), s.instanceID)
	if err != nil {
		return nil, err
	}
	return readRecords(rows)
}

func readRecords(rows *sql.Rows) ([]Record, error) {
	defer rows.Close()
	result := []Record{}
	for rows.Next() {
		var r Record
		var occurred int64
		if err := rows.Scan(&r.ID, &r.Platform, &r.MessageType, &r.TargetID, &r.MessageID, &r.SenderID, &r.SenderName, &r.Role, &r.Content, &r.ReplyTo, &occurred, &r.DeliveryStatus, &r.Model, &r.ImageDescription); err != nil {
			return nil, err
		}
		r.OccurredAt = time.UnixMilli(occurred).UTC()
		result = append(result, r)
	}
	return result, rows.Err()
}

type Hit struct {
	Record
	Truncated bool `json:"truncated,omitempty"`
}

// Snippets limits the tool result while preserving exact original text slices.
// A hit's matched text and its image description share one per-record budget;
// matched text is kept first and the image description receives what remains
// of both the per-record and overall budgets. The source records stay intact.
func Snippets(records []Record, keywords []string) []Hit {
	result := make([]Hit, 0, len(records))
	remaining := 8000
	for _, record := range records {
		if remaining <= 0 {
			break
		}
		text := []rune(record.Content)
		limit := min(1200, remaining)
		contentTruncated := len(text) > limit
		if contentTruncated {
			lower := []rune(strings.ToLower(record.Content))
			keywordStart, keywordRunes := -1, 0
			for _, keyword := range keywords {
				keyword = strings.ToLower(strings.TrimSpace(keyword))
				if keyword == "" {
					continue
				}
				if index := strings.Index(string(lower), keyword); index >= 0 {
					keywordStart = len([]rune(string(lower)[:index]))
					keywordRunes = len([]rune(keyword))
					break
				}
			}
			start := 0
			switch {
			case keywordStart >= 0 && limit < keywordRunes:
				// The budget cannot hold one complete keyword. Do not spend it
				// on unrelated prefix text; return the keyword's leading part.
				start = min(keywordStart, len(text)-limit)
			case keywordStart >= 0:
				// Reserve room for the whole keyword first, then spend what is
				// left of this record's budget on preceding context (at most 100).
				before := min(100, limit-keywordRunes, keywordStart)
				start = min(keywordStart-before, len(text)-limit)
			}
			record.Content = string(text[start : start+limit])
		}
		kept := len([]rune(record.Content))
		remaining -= kept
		description := []rune(record.ImageDescription)
		imageLimit := min(1200-kept, remaining)
		imageTruncated := len(description) > imageLimit
		if imageTruncated {
			record.ImageDescription = string(description[:imageLimit])
		}
		remaining -= len([]rune(record.ImageDescription))
		result = append(result, Hit{Record: record, Truncated: contentTruncated || imageTruncated})
	}
	return result
}

// SetImageDescription annotates an already archived user message. It never
// inserts: a message that was not collected stays absent, so a later policy
// change or a duplicate event cannot create or duplicate originals.
func (s *Store) SetImageDescription(ctx context.Context, scope Scope, id, description string) error {
	scope = scope.Canonical()
	if err := scope.Validate(); err != nil {
		return err
	}
	if id == "" || len(description) > MaxContentBytes {
		return fmt.Errorf("invalid chat history annotation")
	}
	_, err := s.db.SQL.ExecContext(ctx, s.db.Bind(`UPDATE chat_history SET image_description = ?
		WHERE instance_id = ? AND id = ? AND platform = ? AND message_type = ? AND target_id = ? AND role = 'user'`),
		description, s.instanceID, id, scope.Platform, scope.MessageType, scope.TargetID)
	return err
}
