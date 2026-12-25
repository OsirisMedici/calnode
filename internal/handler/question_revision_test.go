package handler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/slots"
)

func publicQuestionRevision(t *testing.T, h *handler.Handler, slug, id string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/event-types/"+slug+"/questions", nil)
	req.SetPathValue("slug", slug)
	rec := httptest.NewRecorder()
	h.ListQuestions(rec, req)
	mustStatus(t, rec, http.StatusOK, "public questions")
	var result struct {
		Items []struct {
			ID       string `json:"id"`
			Revision string `json:"revision"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, q := range result.Items {
		if q.ID == id && q.Revision != "" {
			return q.Revision
		}
	}
	t.Fatal("missing public question revision")
	return ""
}

func assertStaleQuestion(t *testing.T, db *sql.DB, rec *httptest.ResponseRecorder) {
	t.Helper()
	mustStatus(t, rec, http.StatusBadRequest, "outdated questions")
	if !strings.Contains(rec.Body.String(), "Reload the page") {
		t.Fatalf("no reload guidance: %s", rec.Body.String())
	}
	var written int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM bookings) + (SELECT count(*) FROM booking_answers) + (SELECT count(*) FROM raven_booking_changes)`).Scan(&written); err != nil || written != 0 {
		t.Fatalf("stale submission wrote %d rows: %v", written, err)
	}
}

func TestQuestionRevisionRejectsStaleConsent(t *testing.T) {
	for name, patch := range map[string]string{
		"wording":  `{"label":"Save my information in the CRM"}`,
		"type":     `{"type":"text"}`,
		"required": `{"required":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, db, key, owner := setupWorkspaceWithDB(t)
			slug, _ := seedEventTypeHTTP(t, h, key)
			seedFullAvailabilityDB(t, db, owner)
			id := seedCheckboxQuestion(t, h, slug, key, "Send appointment reminders", true)
			revision := publicQuestionRevision(t, h, slug, id)

			page := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/book/"+slug, nil)
			req.SetPathValue("slug", slug)
			h.BookPage(page, req)
			mustStatus(t, page, http.StatusOK, "booking form")
			if !strings.Contains(page.Body.String(), `data-revision="`+revision+`"`) || !strings.Contains(page.Body.String(), "revision: el.dataset.revision") {
				t.Fatal("booking page does not submit the displayed revision")
			}

			start := time.Now().UTC().Truncate(24 * time.Hour).Add(250 * time.Hour).Format(time.RFC3339)
			post := func(revision string) *httptest.ResponseRecorder {
				return bookWithAnswer(t, h, slug, start, "guest@example.invalid",
					fmt.Sprintf(`[{"question_id":%q,"value":"yes","revision":%q}]`, id, revision))
			}
			assertStaleQuestion(t, db, post(""))
			edit := authReq(http.MethodPatch, "/v1/event-types/"+slug+"/questions/"+id, patch, key)
			edit.SetPathValue("slug", slug)
			edit.SetPathValue("id", id)
			rec := httptest.NewRecorder()
			h.RequireAuth(h.UpdateQuestion)(rec, edit)
			mustStatus(t, rec, http.StatusOK, "edit question")
			assertStaleQuestion(t, db, post(revision))
			mustStatus(t, post(publicQuestionRevision(t, h, slug, id)), http.StatusCreated, "reviewed new question")
		})
	}
}

// A provider check happens after HTTP validation but before the reservation.
type editQuestionCalendar struct {
	calendar.Provider
	db       *sql.DB
	question string
}

func (c *editQuestionCalendar) Name() string { return "google" }
func (c *editQuestionCalendar) FreeBusy(ctx context.Context, _ string, _, _ time.Time) ([]slots.Interval, error) {
	_, err := c.db.ExecContext(ctx, `UPDATE event_type_questions SET label='Save my information in the CRM' WHERE id=?`, c.question)
	return nil, err
}

func TestQuestionRevisionRecheckedDuringReservation(t *testing.T) {
	h, db, key, owner := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, key)
	seedFullAvailabilityDB(t, db, owner)
	id := seedCheckboxQuestion(t, h, slug, key, "Send appointment reminders", true)
	revision := publicQuestionRevision(t, h, slug, id)
	svc := calendar.NewService(db)
	svc.Register(&editQuestionCalendar{db: db, question: id})
	h.SetCalendar(svc)
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(250 * time.Hour).Format(time.RFC3339)
	rec := bookWithAnswer(t, h, slug, start, "guest@example.invalid",
		fmt.Sprintf(`[{"question_id":%q,"value":"yes","revision":%q}]`, id, revision))
	assertStaleQuestion(t, db, rec)
	if publicQuestionRevision(t, h, slug, id) == revision {
		t.Fatal("provider fixture did not edit the question")
	}
}

func TestEmbedQuestionRevision(t *testing.T) {
	h, _, _ := setupWorkspace(t)
	rec := httptest.NewRecorder()
	h.EmbedJS(rec, httptest.NewRequest(http.MethodGet, "/embed.js", nil))
	mustStatus(t, rec, http.StatusOK, "widget")
	for _, value := range []string{"x.inp.checked", "x.inp.value"} {
		if !strings.Contains(rec.Body.String(), "question_id: x.q.id, revision: x.q.revision, value: "+value) {
			t.Errorf("embed answer %s does not send its displayed question revision", value)
		}
	}
}
