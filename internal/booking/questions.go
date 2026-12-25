package booking

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// ErrQuestionsChanged tells callers the presented intake form is stale.
var ErrQuestionsChanged = errors.New("booking questions changed")

// IntakeQuestion is the exact question displayed to a guest.
type IntakeQuestion struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Type     string   `json:"type"`
	Options  []string `json:"options,omitempty"`
	Required bool     `json:"required"`
	Revision string   `json:"revision"`
}

// QuestionRevision binds the answer to the wording and choices the guest saw.
// Reordering independent questions does not change their meaning.
func QuestionRevision(id, label, kind string, options []string, required bool) string {
	if kind != "select" {
		options = nil
	}
	data, _ := json.Marshal([]any{id, label, kind, options, required})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// LoadIntakeQuestions uses the same representation for rendering, validation
// and the final check inside the reservation transaction.
func LoadIntakeQuestions(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, eventID string) ([]IntakeQuestion, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, label, type, COALESCE(options, ''), required
		FROM event_type_questions WHERE event_type_id = ? ORDER BY position, id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	questions := []IntakeQuestion{}
	for rows.Next() {
		var q IntakeQuestion
		var opts string
		if err := rows.Scan(&q.ID, &q.Label, &q.Type, &opts, &q.Required); err != nil {
			return nil, err
		}
		if opts != "" {
			if err := json.Unmarshal([]byte(opts), &q.Options); err != nil {
				return nil, err
			}
		}
		q.Revision = QuestionRevision(q.ID, q.Label, q.Type, q.Options, q.Required)
		questions = append(questions, q)
	}
	return questions, rows.Err()
}

func checkQuestionRevisions(ctx context.Context, tx *sql.Tx, eventID string, answers []Answer) error {
	questions, err := LoadIntakeQuestions(ctx, tx, eventID)
	if err != nil {
		return err
	}
	revisions := make(map[string]string, len(answers))
	for _, a := range answers {
		revisions[a.QuestionID] = a.Revision
	}
	if len(revisions) != len(answers) {
		return ErrQuestionsChanged
	}
	for _, q := range questions {
		revision, answered := revisions[q.ID]
		if (!answered && q.Required) || (answered && revision != q.Revision) {
			return ErrQuestionsChanged
		}
		delete(revisions, q.ID)
	}
	if len(revisions) != 0 { // A question was removed or moved to another event.
		return ErrQuestionsChanged
	}
	return nil
}
