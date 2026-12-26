package microsoft

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
)

// graphDateTime is Graph's start/end shape: an ISO-8601 wall-clock string plus a
// timezone name. With the Prefer: outlook.timezone="UTC" header, values come back
// in UTC without an offset, e.g. "2026-06-22T21:00:00.0000000".
type graphDateTime struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

// parse interprets the (offset-less, UTC) Graph dateTime.
func (g graphDateTime) parse() (time.Time, error) {
	return time.Parse("2006-01-02T15:04:05.999999999", g.DateTime)
}

type calendarViewResp struct {
	Value []struct {
		ID             string        `json:"id"`
		Start          graphDateTime `json:"start"`
		End            graphDateTime `json:"end"`
		ShowAs         string        `json:"showAs"`
		IsCancelled    bool          `json:"isCancelled"`
		ResponseStatus *struct {
			Response string `json:"response"`
		} `json:"responseStatus"`
	} `json:"value"`
	NextLink string `json:"@odata.nextLink"`
}

func (c *Client) FreeBusy(ctx context.Context, userID string, from, to time.Time) ([]slots.Interval, error) {
	conns, err := c.freeBusyConnections(ctx, userID)
	if err != nil {
		return nil, err
	}
	var out []slots.Interval
	for _, fc := range conns {
		intervals, err := c.freeBusyForConn(ctx, fc, from, to)
		if err != nil {
			return nil, err
		}
		out = append(out, intervals...)
	}
	return out, nil
}

// FreeBusyExcluding filters exact provider event ids before busy intervals are unioned.
func (c *Client) FreeBusyExcluding(ctx context.Context, userID string, from, to time.Time, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	conns, err := c.freeBusyConnections(ctx, userID)
	if err != nil {
		return nil, err
	}
	var accounts int
	if err := c.db.QueryRowContext(ctx, "SELECT count(*) FROM calendar_connections WHERE user_id=? AND provider='microsoft'", userID).Scan(&accounts); err != nil {
		return nil, err
	}
	var selected []calendar.EventExclusion
	for _, ref := range refs {
		if ref.Provider == "microsoft" && (ref.CalendarID != "primary" || accounts == 1) {
			selected = append(selected, ref)
		}
	}
	var out []slots.Interval
	for _, fc := range conns {
		busy, err := c.freeBusyForConnExcluding(ctx, fc, from, to, selected)
		if err != nil {
			return nil, err
		}
		out = append(out, busy...)
	}
	return out, nil
}

// freeBusyForConn reads every selected calendar of one account for busy intervals in [from, to),
// unioning them. Unconfigured accounts read the default calendar view (/me/calendarView);
// picker-selected calendars read /me/calendars/{id}/calendarView.
func (c *Client) freeBusyForConn(ctx context.Context, fc msFBConn, from, to time.Time) ([]slots.Interval, error) {
	return c.freeBusyForConnExcluding(ctx, fc, from, to, nil)
}

func (c *Client) freeBusyForConnExcluding(ctx context.Context, fc msFBConn, from, to time.Time, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	var out []slots.Interval
	if fc.useDefault {
		return c.calendarViewExcluding(ctx, fc.hc, c.apiBase+"/me/calendarView", from, to, fc.calIDs[0], refs)
	}
	for _, calID := range fc.calIDs {
		base := c.apiBase + "/me/calendars/" + url.PathEscape(calID) + "/calendarView"
		iv, err := c.calendarViewExcluding(ctx, fc.hc, base, from, to, calID, refs)
		if err != nil {
			return nil, err
		}
		out = append(out, iv...)
	}
	return out, nil
}

// calendarView pages through one calendar-view endpoint (base URL, no query string) and returns
// its busy intervals in [from, to).
func (c *Client) calendarView(ctx context.Context, hc *http.Client, base string, from, to time.Time) ([]slots.Interval, error) {
	return c.calendarViewExcluding(ctx, hc, base, from, to, "", nil)
}

func (c *Client) calendarViewExcluding(ctx context.Context, hc *http.Client, base string, from, to time.Time, calendarID string, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	q := url.Values{}
	q.Set("startDateTime", from.UTC().Format(time.RFC3339))
	q.Set("endDateTime", to.UTC().Format(time.RFC3339))
	// showAs/isCancelled/responseStatus decide whether an entry blocks time at all; see
	// blocksTime. Graph omits any property not $select-ed, so they must be asked for.
	q.Set("$select", "id,start,end,showAs,isCancelled,responseStatus")
	q.Set("$top", "200")
	next := base + "?" + q.Encode()

	var out []slots.Interval
	seen := map[string]bool{}
	for next != "" {
		if seen[next] || len(seen) >= 1000 {
			return nil, fmt.Errorf("microsoft: incomplete calendar availability")
		}
		seen[next] = true
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, fmt.Errorf("microsoft: calendarView request: %w", err)
		}
		req.Header.Set("Prefer", `outlook.timezone="UTC"`)

		resp, err := hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("microsoft: calendarView call: %w", err)
		}
		var cv calendarViewResp
		if resp.StatusCode != http.StatusOK {
			msg := graphErrBody(resp)
			resp.Body.Close() // #nosec G104 -- already returning a more specific error; nothing actionable on close error
			if resp.StatusCode == http.StatusUnauthorized {
				return nil, fmt.Errorf("microsoft: calendarView: %w", calendar.ErrReauthRequired)
			}
			return nil, fmt.Errorf("microsoft: calendarView status %d: %s", resp.StatusCode, msg)
		}
		derr := json.NewDecoder(resp.Body).Decode(&cv)
		resp.Body.Close() // #nosec G104 -- body already decoded above; nothing actionable on close error
		if derr != nil {
			return nil, fmt.Errorf("microsoft: calendarView decode: %w", derr)
		}
		for _, ev := range cv.Value {
			response := ""
			if ev.ResponseStatus != nil {
				response = ev.ResponseStatus.Response
			}
			if !blocksTime(ev.ShowAs, ev.IsCancelled, response) {
				continue
			}
			s, err1 := ev.Start.parse()
			e, err2 := ev.End.parse()
			if err1 != nil || err2 != nil || !e.After(s) {
				return nil, fmt.Errorf("microsoft: invalid busy interval")
			}
			if calendar.ExcludesBusyEvent(refs, calendarID, ev.ID, s, e) {
				continue
			}
			out = append(out, slots.Interval{Start: s.UTC(), End: e.UTC()})
		}
		next = cv.NextLink
	}
	return out, nil
}

// blocksTime reports whether a calendarView entry makes its owner busy. calendarView lists
// every entry, unlike Google's freeBusy (which already applies transparency), so the
// filter is ours: an entry shown as "free" (reminders, all-day holidays from subscribed
// calendars, an OOO notice someone else sent), a cancelled meeting still on the calendar,
// and an invitation the owner declined all leave them available. Without this a single
// all-day "free" entry blocked a collective's whole day for every other host. Tentative,
// busy, out-of-office and working-elsewhere still block, as Outlook's own scheduling
// assistant treats them.
func blocksTime(showAs string, cancelled bool, response string) bool {
	if cancelled || strings.EqualFold(response, "declined") {
		return false
	}
	return !strings.EqualFold(showAs, "free")
}
