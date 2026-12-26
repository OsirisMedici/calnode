package zoom

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/calnode/calnode/internal/uid"
)

// ErrUnverified deliberately carries no Zoom payload, candidate ID, host URL,
// OAuth error, or distinction between a missing and a mismatched account.
var ErrUnverified = errors.New("Zoom could not verify the original account and meeting")

type account struct {
	User    string `json:"id"`
	Account string `json:"account_id"`
}

type recoveryProof struct {
	Owner     account   `json:"owner"`
	Marker    string    `json:"marker"`
	Start     time.Time `json:"start"`
	Duration  int       `json:"duration"`
	Requested time.Time `json:"requested"`
}

func (c *Client) readZoom(ctx context.Context, cl *http.Client, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+path, nil)
	if err != nil {
		return ErrUnverified
	}
	resp, err := cl.Do(req)
	if err != nil {
		return ErrUnverified
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out) != nil {
		return ErrUnverified
	}
	return nil
}

func (c *Client) identity(ctx context.Context, cl *http.Client) (account, error) {
	var a account
	if c.readZoom(ctx, cl, "/users/me", &a) != nil || a.User == "" || a.Account == "" {
		return account{}, ErrUnverified
	}
	return a, nil
}

// Remember the identity from the very same OAuth client that will send the
// POST. A random reference is the only booking metadata added to Zoom's
// agenda. A legacy write-only grant can still create meetings, but an
// uncertain response without an identity cannot be recovered automatically.
func (c *Client) prepareRecovery(ctx context.Context, cl *http.Client, user string, p MeetingParams) (string, error) {
	a, err := c.identity(ctx, cl)
	if err != nil {
		return "", nil
	}
	proof := recoveryProof{Owner: a, Marker: "Calnode reference " + uid.New(), Start: p.Start.UTC().Truncate(time.Second), Duration: p.DurationMinutes, Requested: time.Now().UTC()}
	raw, err := json.Marshal(proof)
	if err != nil {
		return "", err
	}
	result, err := c.db.ExecContext(ctx, `
  UPDATE zoom_booking_sync SET recovery_proof=?
  WHERE booking_id=? AND owner_id=? AND recovery_proof=''
    AND EXISTS(SELECT 1 FROM bookings WHERE id=? AND host_id=? AND status='confirmed' AND zoom_meeting_id='')`,
		string(raw), p.BookingID, user, p.BookingID, user)
	if err != nil {
		return "", err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", ErrUnverified
	}
	return proof.Marker, nil
}

type scheduledMeeting struct {
	ID       json.Number `json:"id"`
	Host     string      `json:"host_id"`
	Type     int         `json:"type"`
	Agenda   string      `json:"agenda"`
	Start    time.Time   `json:"start_time"`
	Duration int         `json:"duration"`
	Created  time.Time   `json:"created_at"`
	Join     string      `json:"join_url"`
}

func (m scheduledMeeting) matches(p recoveryProof) bool {
	id, err := m.ID.Int64()
	// Exclude personal/recurring meetings, edited slots and copies made
	// outside a narrow window around the original create request.
	return err == nil && id > 0 && m.Type == 2 && m.Host == p.Owner.User &&
		m.Agenda == p.Marker && m.Start.Equal(p.Start) && m.Duration == p.Duration &&
		!m.Created.Before(p.Requested.Add(-time.Minute)) && !m.Created.After(p.Requested.Add(2*time.Minute))
}

// RecoverMeeting never accepts a meeting ID from a caller. The complete
// result set must contain one match. A partial list, duplicate marker or
// a missing field leaves the original claim intact for operator review.
func (c *Client) RecoverMeeting(ctx context.Context, user, raw string) (string, string, error) {
	var p recoveryProof
	if json.Unmarshal([]byte(raw), &p) != nil || p.Marker == "" || p.Start.IsZero() || p.Duration <= 0 || p.Requested.IsZero() {
		return "", "", ErrUnverified
	}
	cl, err := c.authedClient(ctx, user)
	if err != nil || cl == nil {
		return "", "", ErrUnverified
	}
	if a, err := c.identity(ctx, cl); err != nil || a != p.Owner {
		return "", "", ErrUnverified
	}
	var candidate, next string
	seen, total := 0, -1
	for page := 0; ; page++ {
		if page >= 10 {
			return "", "", ErrUnverified
		}
		var list struct {
			Meetings []struct {
				ID     json.Number `json:"id"`
				Agenda string      `json:"agenda"`
			} `json:"meetings"`
			Next  string `json:"next_page_token"`
			Total *int   `json:"total_records"`
		}
		path := "/users/me/meetings?type=scheduled&page_size=100"
		if next != "" {
			path += "&next_page_token=" + url.QueryEscape(next)
		}
		if c.readZoom(ctx, cl, path, &list) != nil || list.Meetings == nil {
			return "", "", ErrUnverified
		}
		seen += len(list.Meetings)
		if list.Total != nil {
			if *list.Total < seen || (total >= 0 && total != *list.Total) {
				return "", "", ErrUnverified
			}
			total = *list.Total
		}
		for _, meeting := range list.Meetings {
			if meeting.Agenda != p.Marker {
				continue
			}
			id, err := meeting.ID.Int64()
			if candidate != "" || err != nil || id <= 0 {
				return "", "", ErrUnverified
			}
			candidate = meeting.ID.String()
		}
		next = list.Next
		if next == "" {
			break
		}
	}
	if candidate == "" || total >= 0 && seen != total {
		return "", "", ErrUnverified
	}
	var detail scheduledMeeting
	if c.readZoom(ctx, cl, "/meetings/"+candidate, &detail) != nil || !detail.matches(p) || detail.ID.String() != candidate {
		return "", "", ErrUnverified
	}
	join, err := url.Parse(detail.Join)
	if err != nil || join.Scheme != "https" || !validJoinURL(join, candidate) {
		return "", "", ErrUnverified
	}
	return candidate, detail.Join, nil
}

// Meeting mutations must keep using the original account. In particular,
// a 404 from an unrelated account cannot acknowledge a pending cancellation.
func (c *Client) meetingClient(ctx context.Context, user, meeting string) (*http.Client, error) {
	cl, err := c.authedClient(ctx, user)
	if err != nil || cl == nil {
		return nil, ErrUnverified
	}
	var raw string
	err = c.db.QueryRowContext(ctx, `SELECT s.recovery_proof FROM zoom_booking_sync s JOIN bookings b ON b.id=s.booking_id
 WHERE s.owner_id=? AND b.zoom_meeting_id=? AND s.recovery_proof<>''`, user, meeting).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cl, nil
	}
	var p recoveryProof
	if err != nil || json.Unmarshal([]byte(raw), &p) != nil {
		return nil, ErrUnverified
	}
	if a, err := c.identity(ctx, cl); err != nil || a != p.Owner {
		return nil, ErrUnverified
	}
	return cl, nil
}
