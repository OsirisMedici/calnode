package handler

import (
	"bytes"
	"context"
	"testing"

	"github.com/calnode/calnode/internal/zoom"
)

type fakeZoomWriter struct {
	create                        func()
	creates                       int
	deleted                       []string
	moves                         []zoomMove
	duringMove                    func()
	createErr, moveErr, deleteErr error
}

func (z *fakeZoomWriter) Connected(context.Context, string) (bool, error) { return true, nil }
func (z *fakeZoomWriter) CreateMeeting(_ context.Context, host string, _ zoom.MeetingParams) (string, string, error) {
	z.creates++
	if z.createErr != nil {
		return "", "", z.createErr
	}
	if z.create != nil {
		z.create()
	}
	return "https://zoom.us/j/123", "123", nil
}
func (z *fakeZoomWriter) DeleteMeeting(_ context.Context, host, id string) error {
	z.deleted = append(z.deleted, host+"/"+id)
	return z.deleteErr
}

func TestZoomBookingLinkRetryAndRace(t *testing.T) {
	for _, tc := range []struct {
		name, duringCreate, want string
		deleteUnused             bool
	}{
		{"sequential dispatch reuses saved meeting", "", "https://zoom.us/j/123", false},
		{"cancel during create", `UPDATE bookings SET status='cancelled'`, "", true},
		{"concurrent dispatch won", `UPDATE bookings SET zoom_meeting_id='456',location_value='https://zoom.us/j/456'`, "https://zoom.us/j/456", true},
		{"same provider response", `UPDATE bookings SET zoom_meeting_id='123',location_value='https://zoom.us/j/123'`, "https://zoom.us/j/123", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h, database, bid := newReconcileFixture(t, "confirmed", &logs)
			z := &fakeZoomWriter{}
			if tc.duringCreate != "" {
				z.create = func() {
					if _, err := database.Exec(tc.duringCreate); err != nil {
						t.Fatal(err)
					}
				}
			}
			for range 2 {
				if link := h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{}); link != tc.want {
					t.Fatalf("got link %q logs=%s", link, logs.String())
				}
			}
			if z.creates != 1 {
				t.Fatalf("created %d Zoom meetings", z.creates)
			}
			if tc.deleteUnused {
				if len(z.deleted) != 1 || z.deleted[0] != "host-1/123" {
					t.Fatalf("wrong cleanup %v", z.deleted)
				}
			} else if len(z.deleted) > 0 {
				t.Fatalf("deleted referenced meeting %v", z.deleted)
			}
		})
	}
}
