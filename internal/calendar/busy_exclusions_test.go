package calendar

import (
	"context"
	"github.com/calnode/calnode/internal/slots"
	"testing"
	"time"
)

type unidentifiedBusyProvider struct {
	recordProvider
	busy []slots.Interval
}

func (p *unidentifiedBusyProvider) FreeBusy(context.Context, string, time.Time, time.Time) ([]slots.Interval, error) {
	return p.busy, nil
}

type identifiedBusyProvider struct {
	recordProvider
	refs []EventExclusion
}

func (p *identifiedBusyProvider) FreeBusyExcluding(_ context.Context, _ string, _, _ time.Time, refs []EventExclusion) ([]slots.Interval, error) {
	p.refs = refs
	return nil, nil
}
func TestBusyExclusionsAreProviderScopedAndUnsupportedProvidersKeepBusyTime(t *testing.T) {
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	unknown := &unidentifiedBusyProvider{recordProvider: recordProvider{name: "legacy"}, busy: []slots.Interval{{Start: start, End: end}}}
	known := &identifiedBusyProvider{recordProvider: recordProvider{name: "google"}}
	service := NewService(nil)
	service.Register(unknown)
	service.Register(known)
	refs := []EventExclusion{{Provider: "legacy", CalendarID: "primary", EventID: "legacy-event", Start: start, End: end}, {Provider: "google", CalendarID: "primary", EventID: "google-event", Start: start, End: end}}
	busy, err := service.FreeBusyExcluding(context.Background(), "host", start, end, refs)
	if err != nil || len(busy) != 1 {
		t.Fatalf("unsupported provider's occupancy removed: %v %v", busy, err)
	}
	if len(known.refs) != 1 || known.refs[0].Provider != "google" {
		t.Fatal("cross-provider event ids forwarded", known.refs)
	}
}
