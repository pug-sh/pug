package trackinghealth

import (
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	sharedhealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
)

// responseToRPC returns the app's answer as the apps connected to the project read it, field for field. A field the
// app's answer leaves unset stays unset, since a check that couldn't tell a number didn't count 0.
func responseToRPC(r *healthv1.GetTrackingHealthResponse) *sharedhealthv1.GetTrackingHealthResponse {
	return sharedhealthv1.GetTrackingHealthResponse_builder{
		StartTime: r.GetStartTime(),
		EndTime:   r.GetEndTime(),
		Checks:    each(r.GetChecks(), checkToRPC),
	}.Build()
}

func each[From, To any](from []From, toRPC func(From) To) []To {
	to := make([]To, len(from))
	for i, v := range from {
		to[i] = toRPC(v)
	}
	return to
}

func ifSet[T any](set bool, v T) *T {
	if !set {
		return nil
	}
	return &v
}

func checkToRPC(c *healthv1.TrackingCheck) *sharedhealthv1.TrackingCheck {
	return sharedhealthv1.TrackingCheck_builder{
		Kind:             ifSet(c.HasKind(), sharedhealthv1.TrackingCheckKind(c.GetKind())),
		State:            ifSet(c.HasState(), sharedhealthv1.TrackingCheckState(c.GetState())),
		EventCount:       ifSet(c.HasEventCount(), c.GetEventCount()),
		OldestEventTime:  c.GetOldestEventTime(),
		NewestEventTime:  c.GetNewestEventTime(),
		OldBrowserSdk:    oldBrowserSDKToRPC(c.GetOldBrowserSdk()),
		EmailAddresses:   emailAddressesToRPC(c.GetEmailAddresses()),
		ClocksAhead:      clocksAheadToRPC(c.GetClocksAhead()),
		BeforeProject:    beforeProjectToRPC(c.GetBeforeProject()),
		StoppedEvents:    stoppedEventsToRPC(c.GetStoppedEvents()),
		NonstandardNames: nonstandardNamesToRPC(c.GetNonstandardNames()),
	}.Build()
}

func oldBrowserSDKToRPC(d *healthv1.OldBrowserSdkDetails) *sharedhealthv1.OldBrowserSdkDetails {
	if d == nil {
		return nil
	}
	return sharedhealthv1.OldBrowserSdkDetails_builder{
		Versions: each(d.GetVersions(), func(v *healthv1.SdkVersionCount) *sharedhealthv1.SdkVersionCount {
			return sharedhealthv1.SdkVersionCount_builder{
				Version:    ifSet(v.HasVersion(), v.GetVersion()),
				EventCount: ifSet(v.HasEventCount(), v.GetEventCount()),
			}.Build()
		}),
		FirstFixedVersion: ifSet(d.HasFirstFixedVersion(), d.GetFirstFixedVersion()),
	}.Build()
}

func emailAddressesToRPC(d *healthv1.EmailAddressDetails) *sharedhealthv1.EmailAddressDetails {
	if d == nil {
		return nil
	}
	return sharedhealthv1.EmailAddressDetails_builder{
		Places: each(d.GetPlaces(), func(p *healthv1.EmailAddressPlace) *sharedhealthv1.EmailAddressPlace {
			return sharedhealthv1.EmailAddressPlace_builder{
				Kind:                      ifSet(p.HasKind(), sharedhealthv1.EmailAddressPlaceKind(p.GetKind())),
				Name:                      ifSet(p.HasName(), p.GetName()),
				EventCount:                ifSet(p.HasEventCount(), p.GetEventCount()),
				AddressCount:              ifSet(p.HasAddressCount(), p.GetAddressCount()),
				ExternalAddressCount:      ifSet(p.HasExternalAddressCount(), p.GetExternalAddressCount()),
				NewestExternalAddressTime: p.GetNewestExternalAddressTime(),
			}.Build()
		}),
	}.Build()
}

func clocksAheadToRPC(d *healthv1.ClocksAheadDetails) *sharedhealthv1.ClocksAheadDetails {
	if d == nil {
		return nil
	}
	return sharedhealthv1.ClocksAheadDetails_builder{
		CheckedEventCount: ifSet(d.HasCheckedEventCount(), d.GetCheckedEventCount()),
		FutureEventCount:  ifSet(d.HasFutureEventCount(), d.GetFutureEventCount()),
		WorstDayStartTime: d.GetWorstDayStartTime(),
		WorstDayShare:     ifSet(d.HasWorstDayShare(), d.GetWorstDayShare()),
	}.Build()
}

func beforeProjectToRPC(d *healthv1.BeforeProjectDetails) *sharedhealthv1.BeforeProjectDetails {
	if d == nil {
		return nil
	}
	return sharedhealthv1.BeforeProjectDetails_builder{ProjectCreateTime: d.GetProjectCreateTime()}.Build()
}

func stoppedEventsToRPC(d *healthv1.StoppedEventDetails) *sharedhealthv1.StoppedEventDetails {
	if d == nil {
		return nil
	}
	return sharedhealthv1.StoppedEventDetails_builder{
		Events: each(d.GetEvents(), func(e *healthv1.StoppedEvent) *sharedhealthv1.StoppedEvent {
			return sharedhealthv1.StoppedEvent_builder{
				EventKind:     ifSet(e.HasEventKind(), e.GetEventKind()),
				VisitorCount:  ifSet(e.HasVisitorCount(), e.GetVisitorCount()),
				LastEventTime: e.GetLastEventTime(),
				AutoCaptured:  ifSet(e.HasAutoCaptured(), e.GetAutoCaptured()),
				LastRelease:   e.GetLastRelease(),
			}.Build()
		}),
		StoppedEventKindCount: ifSet(d.HasStoppedEventKindCount(), d.GetStoppedEventKindCount()),
		JudgedEventKindCount:  ifSet(d.HasJudgedEventKindCount(), d.GetJudgedEventKindCount()),
	}.Build()
}

func nonstandardNamesToRPC(d *healthv1.NonstandardNameDetails) *sharedhealthv1.NonstandardNameDetails {
	if d == nil {
		return nil
	}
	return sharedhealthv1.NonstandardNameDetails_builder{
		Events: each(d.GetEvents(), func(e *healthv1.NonstandardEventName) *sharedhealthv1.NonstandardEventName {
			return sharedhealthv1.NonstandardEventName_builder{
				EventKind:           ifSet(e.HasEventKind(), e.GetEventKind()),
				WellKnownEventKind:  ifSet(e.HasWellKnownEventKind(), e.GetWellKnownEventKind()),
				EventCount:          ifSet(e.HasEventCount(), e.GetEventCount()),
				VisitorCount:        ifSet(e.HasVisitorCount(), e.GetVisitorCount()),
				WellKnownEventCount: ifSet(e.HasWellKnownEventCount(), e.GetWellKnownEventCount()),
				Duplicate:           ifSet(e.HasDuplicate(), e.GetDuplicate()),
				LastEventTime:       e.GetLastEventTime(),
			}.Build()
		}),
		Properties: each(d.GetProperties(), func(p *healthv1.NonstandardPropertyName) *sharedhealthv1.NonstandardPropertyName {
			return sharedhealthv1.NonstandardPropertyName_builder{
				EventKind:     ifSet(p.HasEventKind(), p.GetEventKind()),
				Name:          ifSet(p.HasName(), p.GetName()),
				WellKnownName: ifSet(p.HasWellKnownName(), p.GetWellKnownName()),
				LastEventTime: p.GetLastEventTime(),
			}.Build()
		}),
	}.Build()
}
