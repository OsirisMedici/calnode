package caldav

import (
	"context"
	"github.com/calnode/calnode/internal/calendar"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBusyExclusionKeepsNestedExternalResource(t *testing.T) {
	c := newTestClient(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(`<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:response><D:href>/cal/own.ics</D:href><D:propstat><D:prop><C:calendar-data>BEGIN:VCALENDAR
BEGIN:VEVENT
UID:owned
DTSTART:20310106T090000Z
DTEND:20310106T100000Z
END:VEVENT
END:VCALENDAR</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response><D:response><D:href>/cal/external.ics</D:href><D:propstat><D:prop><C:calendar-data>BEGIN:VCALENDAR
BEGIN:VEVENT
UID:external
DTSTART:20310106T094000Z
DTEND:20310106T095000Z
END:VEVENT
END:VCALENDAR</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`))
	}))
	defer server.Close()
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	cn := conn{calURL: server.URL + "/cal/"}
	refs := []calendar.EventExclusion{{Provider: "caldav", CalendarID: cn.calURL, EventID: cn.calURL + "own.ics", Start: start, End: end}}
	busy, err := c.freeBusyForConnExcluding(context.Background(), cn, "test", refs)
	if err != nil || len(busy) != 1 || !busy[0].Start.Equal(start.Add(40*time.Minute)) {
		t.Fatalf("nested external resource lost: %v %v", busy, err)
	}
}
