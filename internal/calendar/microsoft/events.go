package microsoft

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

// graphTZ is the UTC wall-clock format Graph expects for event start/end.
const graphTZ = "2006-01-02T15:04:05"

// graphErrBody reads a short snippet of a Graph error response so the HTTP status
// can be logged alongside Graph's own error code (e.g. "MailboxNotEnabledForRESTAPI"
// when the account has no Exchange Online mailbox). Caller still closes resp.Body.
func graphErrBody(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 600))
	return strings.TrimSpace(string(b))
}

type graphAttendee struct {
	EmailAddress struct {
		Address string `json:"address"`
		Name    string `json:"name,omitempty"`
	} `json:"emailAddress"`
	Type string `json:"type"`
}

type graphLocation struct {
	DisplayName string `json:"displayName"`
}

type graphEventReq struct {
	TransactionID         string          `json:"transactionId,omitempty"`
	Subject               string          `json:"subject"`
	Body                  *graphItemBody  `json:"body,omitempty"`
	Start                 graphDateTime   `json:"start"`
	End                   graphDateTime   `json:"end"`
	Location              *graphLocation  `json:"location,omitempty"`
	Attendees             []graphAttendee `json:"attendees,omitempty"`
	IsOnlineMeeting       bool            `json:"isOnlineMeeting,omitempty"`
	OnlineMeetingProvider string          `json:"onlineMeetingProvider,omitempty"`
}

type graphItemBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type graphEventResp struct {
	ID            string `json:"id"`
	OnlineMeeting *struct {
		JoinURL string `json:"joinUrl"`
	} `json:"onlineMeeting"`
}

// CreateEvent creates a Graph event on the user's default calendar and returns its
// ID and, when p.AddMeet is set, the Teams join URL. Graph emails attendees its own
// invite. Returns ("", "", nil) if the user has no is_destination connection.
func (c *Client) CreateEvent(ctx context.Context, userID string, p calendar.CreateEventParams) (string, string, string, error) {
	hc, err := c.eventClient(ctx, userID)
	if err != nil || hc == nil {
		return "", "", "", err
	}

	reqBody := graphEventReq{
		TransactionID: p.EventKey(userID),
		Subject:       p.Summary,
		Start:         graphDateTime{DateTime: p.Start.UTC().Format(graphTZ), TimeZone: "UTC"},
		End:           graphDateTime{DateTime: p.End.UTC().Format(graphTZ), TimeZone: "UTC"},
	}
	if p.Description != "" {
		reqBody.Body = &graphItemBody{ContentType: "text", Content: p.Description}
	}
	if p.Location != "" {
		reqBody.Location = &graphLocation{DisplayName: p.Location}
	}
	if p.OrganizerEmail != "" {
		a := graphAttendee{Type: "required"}
		a.EmailAddress.Address = p.OrganizerEmail
		a.EmailAddress.Name = p.OrganizerName
		reqBody.Attendees = append(reqBody.Attendees, a)
	}
	if p.AddMeet {
		reqBody.IsOnlineMeeting = true
		reqBody.OnlineMeetingProvider = "teamsForBusiness"
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", "", fmt.Errorf("microsoft: create event marshal: %w", err)
	}
	// Default calendar unless the user picked a specific one inside the account. Update and
	// cancel stay on /me/events/{id}, which Graph resolves across all of the user's
	// calendars, so only creation needs to be calendar-scoped.
	createURL := c.apiBase + "/me/events"
	_, destCal, pinned := calendar.EventDestination(ctx)
	if !pinned {
		destCal, err = c.destinationCalendarID(ctx, userID)
	}
	if err != nil {
		return "", "", "", err
	}
	if destCal != "" {
		createURL = c.apiBase + "/me/calendars/" + url.PathEscape(destCal) + "/events"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, createURL, bytes.NewReader(body))
	if err != nil {
		return "", "", "", fmt.Errorf("microsoft: create event request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("microsoft: create event call: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("microsoft: create event status %d: %s", resp.StatusCode, graphErrBody(resp))
	}

	var evResp graphEventResp
	if err := json.NewDecoder(resp.Body).Decode(&evResp); err != nil {
		return "", "", "", fmt.Errorf("microsoft: create event decode: %w", err)
	}
	if evResp.ID == "" {
		return "", "", "", fmt.Errorf("microsoft: create event returned no id")
	}
	join := ""
	if evResp.OnlineMeeting != nil {
		join = evResp.OnlineMeeting.JoinURL
	}
	return evResp.ID, join, destCal, nil
}

// UpdateEvent moves an existing event to a new start/end (reschedule). Graph
// notifies attendees. No-op if eventID is empty or the user has no connection.
//
// calendarID is accepted for interface parity but deliberately unused: Graph addresses an
// event by id at /me/events/{id} regardless of which of the user's calendars holds it, so
// unlike Google and CalDAV there is nothing to re-target.
func (c *Client) UpdateEvent(ctx context.Context, userID, calendarID, eventID string, start, end time.Time) error {
	if eventID == "" {
		return nil
	}
	hc, err := c.eventClient(ctx, userID)
	if err != nil || hc == nil {
		return err
	}

	body, err := json.Marshal(struct {
		Start graphDateTime `json:"start"`
		End   graphDateTime `json:"end"`
	}{
		Start: graphDateTime{DateTime: start.UTC().Format(graphTZ), TimeZone: "UTC"},
		End:   graphDateTime{DateTime: end.UTC().Format(graphTZ), TimeZone: "UTC"},
	})
	if err != nil {
		return fmt.Errorf("microsoft: update event marshal: %w", err)
	}
	apiURL := c.apiBase + "/me/events/" + url.PathEscape(eventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("microsoft: update event request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("microsoft: update event call: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("microsoft: update event status %d", resp.StatusCode)
	}
	return nil
}

// CancelEvent deletes a Graph event by ID (Graph notifies attendees). No-op if
// eventID is empty or the user has no connection.
// calendarID is unused here for the same reason as UpdateEvent: /me/events/{id} resolves
// across all of the user's calendars.
func (c *Client) CancelEvent(ctx context.Context, userID, calendarID, eventID string) error {
	if eventID == "" {
		return nil
	}
	hc, err := c.eventClient(ctx, userID)
	if err != nil || hc == nil {
		return err
	}
	apiURL := c.apiBase + "/me/events/" + url.PathEscape(eventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL, nil)
	if err != nil {
		return fmt.Errorf("microsoft: cancel event request: %w", err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("microsoft: cancel event call: %w", err)
	}
	defer resp.Body.Close()
	// 204 = deleted; 404 = already gone — both fine.
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("microsoft: cancel event status %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) eventClient(ctx context.Context, userID string) (*http.Client, error) {
	if email, _, ok := calendar.EventDestination(ctx); ok {
		hc, err := c.clientForAccount(ctx, userID, email)
		if hc == nil && err == nil {
			err = calendar.ErrReauthRequired
		}
		return hc, err
	}
	return c.httpClient(ctx, userID, -1, 1)
}

// MeetingLink polls the original event for a delayed Teams conference.
func (c *Client) MeetingLink(ctx context.Context, userID, eventID string) (string, error) {
	hc, err := c.eventClient(ctx, userID)
	if err != nil || hc == nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/me/events/"+url.PathEscape(eventID)+"?$select=id,onlineMeeting,isCancelled", nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("microsoft: lookup conference status %d", resp.StatusCode)
	}
	var event struct {
		graphEventResp
		Cancelled bool `json:"isCancelled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&event); err != nil {
		return "", err
	}
	if event.ID != eventID || event.Cancelled {
		return "", fmt.Errorf("microsoft: conference unavailable")
	}
	if event.OnlineMeeting == nil {
		return "", nil
	}
	return event.OnlineMeeting.JoinURL, nil
}

// ReadBookingEvent searches only the attempted slot and destination. Graph
// assigns the event ID, so a matching time or title alone never proves identity.
// Graph returns transactionId only on events whose app set one, so an entry with
// another ID or none is not ours. An incomplete view is inconclusive. A retry
// sends the same transactionId, which Graph uses to avoid a second event.
func (c *Client) ReadBookingEvent(ctx context.Context, user string, p calendar.CreateEventParams) (string, string, error) {
	_, cal, pinned := calendar.EventDestination(ctx)
	key := p.EventKey(user)
	if !pinned || key == "" {
		return "", "", fmt.Errorf("microsoft: missing booking destination")
	}
	hc, err := c.eventClient(ctx, user)
	if err != nil {
		return "", "", err
	}
	base := c.apiBase + "/me/calendarView"
	if cal != "" {
		base = c.apiBase + "/me/calendars/" + url.PathEscape(cal) + "/calendarView"
	}
	q := url.Values{}
	q.Set("startDateTime", p.Start.UTC().Format(time.RFC3339))
	q.Set("endDateTime", p.End.UTC().Format(time.RFC3339))
	q.Set("$select", "id,transactionId,start,end,isCancelled,onlineMeeting")
	q.Set("$top", "200")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Prefer", `outlook.timezone="UTC"`)
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("microsoft: original event lookup status %d", resp.StatusCode)
	}
	var view struct {
		Value []struct {
			graphEventResp
			TransactionID string        `json:"transactionId"`
			Start         graphDateTime `json:"start"`
			End           graphDateTime `json:"end"`
			Cancelled     bool          `json:"isCancelled"`
		} `json:"value"`
		Next string `json:"@odata.nextLink"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		return "", "", err
	}
	if view.Value == nil || view.Next != "" {
		return "", "", fmt.Errorf("microsoft: incomplete booking lookup")
	}
	var id, link string
	for _, ev := range view.Value {
		if ev.TransactionID != key {
			continue
		}
		start, e1 := ev.Start.parse()
		end, e2 := ev.End.parse()
		if id != "" || ev.ID == "" || ev.Cancelled || ev.Start.TimeZone != "UTC" || ev.End.TimeZone != "UTC" ||
			e1 != nil || e2 != nil || !start.Equal(p.Start) || !end.Equal(p.End) {
			return "", "", fmt.Errorf("microsoft: ambiguous or mismatched booking event")
		}
		id = ev.ID
		if ev.OnlineMeeting != nil {
			link = ev.OnlineMeeting.JoinURL
		}
	}
	return id, link, nil
}

// FillLocation is a conditional Graph PATCH, never an event creation or a
// rewrite of attendees, conference metadata, dates, subject or body.
func (c *Client) FillLocation(ctx context.Context, user string, p calendar.LocationUpdate) error {
	_, dest, ok := calendar.EventDestination(ctx)
	if !ok || p.EventID == "" || p.Current == nil {
		return calendar.ErrLocationConflict
	}
	hc, err := c.eventClient(ctx, user)
	if err != nil {
		return err
	}
	if hc == nil {
		return calendar.ErrLocationConflict
	}
	root := c.apiBase + "/me/calendar"
	if dest != "" {
		root = c.apiBase + "/me/calendars/" + url.PathEscape(dest)
	}
	endpoint := root + "/events/" + url.PathEscape(p.EventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?$select=id,transactionId,start,end,attendees,location,onlineMeeting,isCancelled", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Prefer", `outlook.timezone="UTC"`)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var event struct {
		graphEventResp
		Transaction string          `json:"transactionId"`
		ETag        string          `json:"@odata.etag"`
		Location    graphLocation   `json:"location"`
		Attendees   []graphAttendee `json:"attendees"`
		Cancelled   bool            `json:"isCancelled"`
		Start       graphDateTime   `json:"start"`
		End         graphDateTime   `json:"end"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&event) != nil || event.ID != p.EventID || event.Transaction != p.EventKey(user) || event.Cancelled || event.Start.TimeZone != "UTC" || event.End.TimeZone != "UTC" {
		return calendar.ErrLocationConflict
	}
	var attendees []string
	for _, a := range event.Attendees {
		attendees = append(attendees, a.EmailAddress.Address)
	}
	start, e1 := event.Start.parse()
	end, e2 := event.End.parse()
	if e1 != nil || e2 != nil || !p.Matches(start, end, attendees) {
		return calendar.ErrLocationConflict
	}
	if event.Location.DisplayName == p.Location || (event.OnlineMeeting != nil && event.OnlineMeeting.JoinURL == p.Location) {
		return nil
	}
	if event.Location.DisplayName != "" || event.OnlineMeeting != nil || event.ETag == "" || event.ETag == "*" {
		return calendar.ErrLocationConflict
	}
	body, err := json.Marshal(map[string]graphLocation{"location": {DisplayName: p.Location}})
	if err != nil {
		return err
	}
	patch, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	patch.Header.Set("If-Match", event.ETag)
	patch.Header.Set("Content-Type", "application/json")
	if err := p.Current(ctx); err != nil {
		return err
	}
	result, err := hc.Do(patch)
	if err != nil {
		return err
	}
	defer result.Body.Close()
	if result.StatusCode != http.StatusOK {
		return calendar.ErrLocationConflict
	}
	return nil
}
