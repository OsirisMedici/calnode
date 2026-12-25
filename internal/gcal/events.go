package gcal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/uid"
)

type calEventDateTime struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

type calEventAttendee struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName,omitempty"`
}

// conferenceData create-request: asks Google to allocate a Meet link for the event.
type calConferenceSolutionKey struct {
	Type string `json:"type"`
}
type calCreateConferenceRequest struct {
	RequestID             string                   `json:"requestId"`
	ConferenceSolutionKey calConferenceSolutionKey `json:"conferenceSolutionKey"`
}
type calConferenceData struct {
	CreateRequest *calCreateConferenceRequest `json:"createRequest,omitempty"`
}

type calEventReq struct {
	ID             string             `json:"id,omitempty"`
	Summary        string             `json:"summary"`
	Description    string             `json:"description,omitempty"`
	Location       string             `json:"location,omitempty"`
	Start          calEventDateTime   `json:"start"`
	End            calEventDateTime   `json:"end"`
	Attendees      []calEventAttendee `json:"attendees"`
	ConferenceData *calConferenceData `json:"conferenceData,omitempty"`
}

type calEntryPoint struct {
	EntryPointType string `json:"entryPointType"`
	URI            string `json:"uri"`
}

type calEventResp struct {
	Status         string           `json:"status"`
	Start          calEventDateTime `json:"start"`
	End            calEventDateTime `json:"end"`
	ID             string           `json:"id"`
	HangoutLink    string           `json:"hangoutLink"`
	ConferenceData *struct {
		EntryPoints []calEntryPoint `json:"entryPoints"`
	} `json:"conferenceData"`
}

// meetLink extracts the Google Meet URL from a created event, preferring the
// top-level hangoutLink and falling back to the video conference entry point.
func (r calEventResp) meetLink() string {
	if r.HangoutLink != "" {
		return r.HangoutLink
	}
	if r.ConferenceData != nil {
		for _, ep := range r.ConferenceData.EntryPoints {
			if ep.EntryPointType == "video" && ep.URI != "" {
				return ep.URI
			}
		}
	}
	return ""
}

// CreateEvent creates a Google Calendar event and returns its event ID and, when
// p.AddMeet is set, the generated Google Meet URL. Returns ("", "", nil) if the
// user has no is_destination connection.
func (c *Client) CreateEvent(ctx context.Context, userID string, p calendar.CreateEventParams) (string, string, string, error) {
	hc, calID, err := c.DestinationClient(ctx, userID)
	if err != nil || hc == nil {
		return "", "", "", err
	}

	attendees := []calEventAttendee{}
	if p.OrganizerEmail != "" {
		attendees = append(attendees, calEventAttendee{
			Email:       p.OrganizerEmail,
			DisplayName: p.OrganizerName,
		})
	}

	reqBody := calEventReq{
		ID:          p.EventKey(userID),
		Summary:     p.Summary,
		Description: p.Description,
		Location:    p.Location,
		Start:       calEventDateTime{DateTime: p.Start.UTC().Format(time.RFC3339), TimeZone: "UTC"},
		End:         calEventDateTime{DateTime: p.End.UTC().Format(time.RFC3339), TimeZone: "UTC"},
		Attendees:   attendees,
	}
	if p.AddMeet {
		requestID := reqBody.ID
		if requestID == "" {
			requestID = uid.New()
		}
		reqBody.ConferenceData = &calConferenceData{
			CreateRequest: &calCreateConferenceRequest{
				RequestID:             requestID,
				ConferenceSolutionKey: calConferenceSolutionKey{Type: "hangoutsMeet"},
			},
		}
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", "", fmt.Errorf("gcal: create event marshal: %w", err)
	}

	apiURL := c.apiBase + "/calendars/" + url.PathEscape(calID) + "/events?sendUpdates=all"
	if p.AddMeet {
		apiURL += "&conferenceDataVersion=1" // required for conferenceData.createRequest to take effect
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return "", "", "", fmt.Errorf("gcal: create event request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("gcal: create event call: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict && reqBody.ID != "" {
		// Use the same ownership checks as the read-before-retry path.
		id, link, err := c.readBookingEvent(ctx, hc, calID, reqBody.ID, p)
		if err != nil {
			return "", "", "", err
		}
		if id == "" {
			return "", "", "", fmt.Errorf("gcal: conflicting event unavailable")
		}
		return id, link, calID, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("gcal: create or recover event status %d", resp.StatusCode)
	}

	var evResp calEventResp
	if err := json.NewDecoder(resp.Body).Decode(&evResp); err != nil {
		return "", "", "", fmt.Errorf("gcal: create event decode: %w", err)
	}
	if evResp.ID == "" || evResp.Status == "cancelled" || (reqBody.ID != "" && evResp.ID != reqBody.ID) {
		return "", "", "", fmt.Errorf("gcal: missing or mismatched calendar event")
	}
	return evResp.ID, evResp.meetLink(), calID, nil
}

// UpdateEvent moves an existing event to a new start/end (used on reschedule).
// Returns nil if eventID is empty or the user has no connection. sendUpdates=all
// so the attendee is notified of the new time.
func (c *Client) UpdateEvent(ctx context.Context, userID, calendarID, eventID string, start, end time.Time) error {
	if eventID == "" {
		return nil
	}
	hc, calID, err := c.DestinationClient(ctx, userID)
	if err != nil || hc == nil {
		return err
	}
	// Legacy calls supply their recorded calendar directly. A pinned
	// booking already resolves both the account and calendar together.
	if _, _, pinned := calendar.EventDestination(ctx); !pinned && calendarID != "" {
		calID = calendarID
	}

	body, err := json.Marshal(struct {
		Start calEventDateTime `json:"start"`
		End   calEventDateTime `json:"end"`
	}{
		Start: calEventDateTime{DateTime: start.UTC().Format(time.RFC3339), TimeZone: "UTC"},
		End:   calEventDateTime{DateTime: end.UTC().Format(time.RFC3339), TimeZone: "UTC"},
	})
	if err != nil {
		return fmt.Errorf("gcal: update event marshal: %w", err)
	}

	apiURL := c.apiBase + "/calendars/" + url.PathEscape(calID) + "/events/" + url.PathEscape(eventID) + "?sendUpdates=all"
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("gcal: update event request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("gcal: update event call: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gcal: update event status %d", resp.StatusCode)
	}
	return nil
}

// CancelEvent deletes a Google Calendar event by its event ID.
// Returns nil if eventID is empty or the user has no connection.
func (c *Client) CancelEvent(ctx context.Context, userID, calendarID, eventID string) error {
	if eventID == "" {
		return nil
	}
	hc, calID, err := c.DestinationClient(ctx, userID)
	if err != nil || hc == nil {
		return err
	}
	// Legacy calls supply their recorded calendar directly. A pinned
	// booking already resolves both the account and calendar together.
	if _, _, pinned := calendar.EventDestination(ctx); !pinned && calendarID != "" {
		calID = calendarID
	}

	apiURL := c.apiBase + "/calendars/" + url.PathEscape(calID) + "/events/" + url.PathEscape(eventID) + "?sendUpdates=all"
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL, nil)
	if err != nil {
		return fmt.Errorf("gcal: cancel event request: %w", err)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("gcal: cancel event call: %w", err)
	}
	defer resp.Body.Close()

	// 204 No Content = deleted; 410 Gone = already deleted — both are fine.
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusGone {
		return fmt.Errorf("gcal: cancel event status %d", resp.StatusCode)
	}
	return nil
}

// MeetingLink fetches the result of an asynchronous conferenceData request.
func (c *Client) MeetingLink(ctx context.Context, userID, eventID string) (string, error) {
	hc, cal, err := c.DestinationClient(ctx, userID)
	if err != nil || hc == nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/calendars/"+url.PathEscape(cal)+"/events/"+url.PathEscape(eventID), nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gcal: lookup conference status %d", resp.StatusCode)
	}
	var event calEventResp
	if err := json.NewDecoder(resp.Body).Decode(&event); err != nil {
		return "", err
	}
	if event.ID != eventID || event.Status == "cancelled" {
		return "", fmt.Errorf("gcal: conference unavailable")
	}
	return event.meetLink(), nil
}

// ReadBookingEvent reads the host-specific event from the pinned calendar.
// It is used after a lost response, including when a booking has since moved.
func (c *Client) ReadBookingEvent(ctx context.Context, user string, p calendar.CreateEventParams) (string, string, error) {
	id := p.EventKey(user)
	if _, cal, ok := calendar.EventDestination(ctx); !ok || cal == "" || id == "" {
		return "", "", fmt.Errorf("gcal: missing booking destination")
	}
	hc, cal, err := c.DestinationClient(ctx, user)
	if err != nil {
		return "", "", err
	}
	return c.readBookingEvent(ctx, hc, cal, id, p)
}

func (c *Client) readBookingEvent(ctx context.Context, hc *http.Client, cal, id string, p calendar.CreateEventParams) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/calendars/"+url.PathEscape(cal)+"/events/"+id, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("gcal: original event lookup status %d", resp.StatusCode)
	}
	var ev calEventResp
	if err := json.NewDecoder(resp.Body).Decode(&ev); err != nil {
		return "", "", err
	}
	start, e1 := time.Parse(time.RFC3339, ev.Start.DateTime)
	end, e2 := time.Parse(time.RFC3339, ev.End.DateTime)
	if ev.ID != id || ev.Status == "cancelled" || e1 != nil || e2 != nil || !start.Equal(p.Start) || !end.Equal(p.End) {
		return "", "", fmt.Errorf("gcal: original event does not match booking")
	}
	return id, ev.meetLink(), nil
}

// FillLocation changes only a missing location and retains all original
// recipients. Never send updates from the private copy of another invite.
func (c *Client) FillLocation(ctx context.Context, user string, p calendar.LocationUpdate) error {
	_, dest, ok := calendar.EventDestination(ctx)
	if !ok || dest == "" || p.EventID != p.EventKey(user) || p.Current == nil {
		return calendar.ErrLocationConflict
	}
	hc, cal, err := c.DestinationClient(ctx, user)
	if err != nil {
		return err
	}
	if hc == nil || cal != dest {
		return calendar.ErrLocationConflict
	}
	endpoint := c.apiBase + "/calendars/" + url.PathEscape(cal) + "/events/" + url.PathEscape(p.EventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var event struct {
		calEventResp
		ETag      string             `json:"etag"`
		Location  string             `json:"location"`
		Attendees []calEventAttendee `json:"attendees"`
		Omitted   bool               `json:"attendeesOmitted"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&event) != nil || event.ID != p.EventID || event.Status != "confirmed" || event.Omitted {
		return calendar.ErrLocationConflict
	}
	var attendees []string
	for _, a := range event.Attendees {
		attendees = append(attendees, a.Email)
	}
	start, e1 := time.Parse(time.RFC3339, event.Start.DateTime)
	end, e2 := time.Parse(time.RFC3339, event.End.DateTime)
	if e1 != nil || e2 != nil || !p.Matches(start, end, attendees) {
		return calendar.ErrLocationConflict
	}
	if event.Location == p.Location || event.meetLink() == p.Location {
		return nil
	}
	if event.Location != "" || event.meetLink() != "" || event.ETag == "" || event.ETag == "*" {
		return calendar.ErrLocationConflict
	}
	updates := "none"
	if p.OrganizerEmail != "" {
		updates = "all"
	}
	body, err := json.Marshal(map[string]string{"location": p.Location})
	if err != nil {
		return err
	}
	patch, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint+"?sendUpdates="+updates, bytes.NewReader(body))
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
