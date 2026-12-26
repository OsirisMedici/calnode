package gcal

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
	"net/http"
	"net/url"
	"time"
)

// Aggregated free/busy cannot distinguish an owned event from another event
// inside its interval. Read individual events only on calendars with exclusions.
func (c *Client) FreeBusyExcluding(ctx context.Context, userID string, from, to time.Time, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	conns, err := c.freeBusyConnections(ctx, userID)
	if err != nil {
		return nil, err
	}
	var accounts int
	if err := c.db.QueryRowContext(ctx, "SELECT count(*) FROM calendar_connections WHERE user_id=? AND provider='google'", userID).Scan(&accounts); err != nil {
		return nil, err
	}
	var out []slots.Interval
	for _, conn := range conns {
		var ordinary []string
		for _, calID := range conn.calIDs {
			var selected []calendar.EventExclusion
			for _, ref := range refs {
				if ref.Provider != "google" {
					continue
				}
				exact := ref.CalendarID == calID && (calID != "primary" || accounts == 1)
				alias := conn.accountEmail != "" && ((calID == "primary" && ref.CalendarID == conn.accountEmail) || (accounts == 1 && ref.CalendarID == "primary" && calID == conn.accountEmail))
				if exact || alias {
					ref.CalendarID = calID
					selected = append(selected, ref)
				}
			}
			if len(selected) == 0 {
				ordinary = append(ordinary, calID)
				continue
			}
			busy, err := c.eventBusy(ctx, conn.hc, calID, from, to, selected)
			if err != nil {
				return nil, err
			}
			out = append(out, busy...)
		}
		if len(ordinary) > 0 {
			conn.calIDs = ordinary
			busy, err := c.freeBusyForConn(ctx, conn, from, to)
			if err != nil {
				return nil, err
			}
			out = append(out, busy...)
		}
	}
	return out, nil
}

type busyEventTime struct {
	DateTime string `json:"dateTime"`
	Date     string `json:"date"`
	TimeZone string `json:"timeZone"`
}

func (v busyEventTime) parse(calendarZone string) (time.Time, error) {
	if v.DateTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, v.DateTime); err == nil {
			return t, nil
		}
		zone, err := time.LoadLocation(v.TimeZone)
		if err != nil || v.TimeZone == "" {
			return time.Time{}, fmt.Errorf("gcal: unavailable event timezone")
		}
		return time.ParseInLocation("2006-01-02T15:04:05", v.DateTime, zone)
	}
	zone, err := time.LoadLocation(calendarZone)
	if err != nil || calendarZone == "" || v.Date == "" {
		return time.Time{}, fmt.Errorf("gcal: unavailable all-day event time")
	}
	return time.ParseInLocation("2006-01-02", v.Date, zone)
}

func (c *Client) eventBusy(ctx context.Context, hc *http.Client, calendarID string, from, to time.Time, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	q := url.Values{}
	q.Set("timeMin", from.UTC().Format(time.RFC3339))
	q.Set("timeMax", to.UTC().Format(time.RFC3339))
	q.Set("singleEvents", "true")
	q.Set("maxResults", "2500")
	q.Set("fields", "nextPageToken,timeZone,items(id,status,transparency,start,end,attendees(self,responseStatus))")
	var out []slots.Interval
	seen := map[string]bool{}
	for page := 0; page < 1000; page++ {
		token := q.Get("pageToken")
		if seen[token] {
			return nil, fmt.Errorf("gcal: repeated event page")
		}
		seen[token] = true
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+"/calendars/"+url.PathEscape(calendarID)+"/events?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			if closeErr := resp.Body.Close(); closeErr != nil {
				return nil, fmt.Errorf("gcal: event availability status %d, close response: %w", resp.StatusCode, closeErr)
			}
			if resp.StatusCode == http.StatusUnauthorized {
				return nil, fmt.Errorf("gcal: event availability: %w", calendar.ErrReauthRequired)
			}
			return nil, fmt.Errorf("gcal: event availability status %d", resp.StatusCode)
		}
		var data struct {
			TimeZone      string `json:"timeZone"`
			NextPageToken string `json:"nextPageToken"`
			Items         []struct {
				ID           string        `json:"id"`
				Status       string        `json:"status"`
				Transparency string        `json:"transparency"`
				Start        busyEventTime `json:"start"`
				End          busyEventTime `json:"end"`
				Attendees    []struct {
					Self     bool   `json:"self"`
					Response string `json:"responseStatus"`
				} `json:"attendees"`
			} `json:"items"`
		}
		err = json.NewDecoder(resp.Body).Decode(&data)
		closeErr := resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, fmt.Errorf("gcal: close event availability response: %w", closeErr)
		}
		for _, event := range data.Items {
			if event.Status == "cancelled" || event.Transparency == "transparent" {
				continue
			}
			declined := false
			for _, attendee := range event.Attendees {
				if attendee.Self && attendee.Response == "declined" {
					declined = true
				}
			}
			if declined {
				continue
			}
			start, e1 := event.Start.parse(data.TimeZone)
			end, e2 := event.End.parse(data.TimeZone)
			if e1 != nil || e2 != nil || !end.After(start) {
				return nil, fmt.Errorf("gcal: invalid individual busy event")
			}
			if calendar.ExcludesBusyEvent(refs, calendarID, event.ID, start, end) {
				continue
			}
			if start.Before(to) && end.After(from) {
				out = append(out, slots.Interval{Start: start, End: end})
			}
		}
		if data.NextPageToken == "" {
			return out, nil
		}
		q.Set("pageToken", data.NextPageToken)
	}
	return nil, fmt.Errorf("gcal: incomplete event availability")
}
