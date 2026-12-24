package annotations

import (
	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
)

// annotationToRPC returns a note as the apps connected to its project read it. The text of a note pug wrote is a fixed
// title, since the stored one quotes what visitors sent, and what pug saw is in the fields of its kind.
func annotationToRPC(n *annotationsv1.Annotation) *sharedannotationsv1.Annotation {
	b := sharedannotationsv1.Annotation_builder{
		Id:                proto.String(n.GetId()),
		Text:              proto.String(n.GetText()),
		StartTime:         n.GetStartTime(),
		EndTime:           n.GetEndTime(),
		Ongoing:           ifSet(n.GetOngoing(), true),
		Category:          ifSet(n.GetCategory() != commonannotationsv1.Category_CATEGORY_UNSPECIFIED, n.GetCategory()),
		Emoji:             nonEmpty(n.GetEmoji()),
		Uri:               nonEmpty(n.GetUri()),
		AuthorDisplayName: nonEmpty(n.GetAuthorDisplayName()),
		ClientHost:        nonEmpty(n.GetClientHost()),
		Etag:              proto.String(n.GetEtag()),
	}
	if n.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON {
		b.Text = proto.String(coreannotations.PugTitle(n.GetOrigin()))
		b.Automatic = proto.Bool(true)
	}
	switch n.GetOrigin() {
	case annotationsv1.Origin_ORIGIN_BURST:
		b.Burst = burstToRPC(n.GetBurst())
	case annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE:
		b.TrafficSource = trafficSourceToRPC(n.GetTrafficSource())
	case annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:
		b.TrafficGap = trafficGapToRPC(n.GetTrafficGap())
	case annotationsv1.Origin_ORIGIN_MILESTONE:
		b.BestDay = bestDayToRPC(n.GetMilestone().GetBestDay())
		b.FirstAiVisit = firstAIVisitToRPC(n.GetMilestone().GetFirstAiVisit())
	case annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:
		b.PageLaunch = pageLaunchToRPC(n.GetPageLaunch())
	case annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT:
		b.CookielessShift = cookielessShiftToRPC(n.GetCookielessShift())
	case annotationsv1.Origin_ORIGIN_PERSON:
	}
	return b.Build()
}

// ifSet returns v when set, and nil otherwise, so that a number pug never counted doesn't read as 0.
func ifSet[T any](set bool, v T) *T {
	if !set {
		return nil
	}
	return &v
}

func nonEmpty(s string) *string { return ifSet(s != "", s) }

func burstToRPC(d *annotationsv1.BurstDetails) *sharedannotationsv1.Burst {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.Burst_builder{
		NewVisitorCount: ifSet(d.HasNewVisitorCount(), d.GetNewVisitorCount()),
		PageViewCount:   ifSet(d.HasPageViewCount(), d.GetPageViewCount()),
		Hostname:        nonEmpty(d.GetHostname()),
		Browser:         nonEmpty(d.GetBrowser()),
		Os:              nonEmpty(d.GetOs()),
		ScreenSize:      nonEmpty(d.GetScreenSize()),
	}.Build()
}

func trafficSourceToRPC(d *annotationsv1.TrafficSourceDetails) *sharedannotationsv1.TrafficSource {
	if d == nil {
		return nil
	}
	b := sharedannotationsv1.TrafficSource_builder{
		ReferrerDomain:     nonEmpty(d.GetReferrerDomain()),
		VisitorCount:       ifSet(d.HasVisitorCount(), d.GetVisitorCount()),
		UsualDailyVisitors: ifSet(d.HasUsualDailyVisitors(), d.GetUsualDailyVisitors()),
		LandingPath:        nonEmpty(d.GetLandingPage().GetPath()),
		UtmCampaign:        nonEmpty(d.GetCampaign().GetUtmCampaign()),
	}
	if o := d.GetOutcome(); o != nil {
		b.Outcome = sharedannotationsv1.TrafficSourceOutcome_builder{
			VisitorCount:              ifSet(o.HasVisitorCount(), o.GetVisitorCount()),
			NextStepVisitorCount:      ifSet(o.HasNextStepVisitorCount(), o.GetNextStepVisitorCount()),
			UsualVisitorCount:         ifSet(o.HasUsualVisitorCount(), o.GetUsualVisitorCount()),
			UsualNextStepVisitorCount: ifSet(o.HasUsualNextStepVisitorCount(), o.GetUsualNextStepVisitorCount()),
			PendingVisitorCount:       ifSet(o.HasPendingVisitorCount(), o.GetPendingVisitorCount()),
		}.Build()
	}
	return b.Build()
}

func trafficGapToRPC(d *annotationsv1.TrafficGapDetails) *sharedannotationsv1.TrafficGap {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.TrafficGap_builder{
		UsualDailyVisitorCount:   ifSet(d.HasUsualDailyVisitorCount(), d.GetUsualDailyVisitorCount()),
		FirstWindowVisitorCount:  ifSet(d.HasFirstWindowVisitorCount(), d.GetFirstWindowVisitorCount()),
		SecondWindowVisitorCount: ifSet(d.HasSecondWindowVisitorCount(), d.GetSecondWindowVisitorCount()),
	}.Build()
}

func bestDayToRPC(d *annotationsv1.BestDay) *sharedannotationsv1.BestDay {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.BestDay_builder{
		PeakDayVisitorCount:         ifSet(d.HasPeakDayVisitorCount(), d.GetPeakDayVisitorCount()),
		PeakDayStartTime:            d.GetPeakDayStartTime(),
		PreviousBestDayVisitorCount: ifSet(d.HasPreviousBestDayVisitorCount(), d.GetPreviousBestDayVisitorCount()),
		PreviousBestDayStartTime:    d.GetPreviousBestDayStartTime(),
		HistoryCut:                  ifSet(d.GetHistoryCut(), true),
	}.Build()
}

func firstAIVisitToRPC(d *annotationsv1.FirstAiVisit) *sharedannotationsv1.FirstAiVisit {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.FirstAiVisit_builder{VisitorCount: ifSet(d.HasVisitorCount(), d.GetVisitorCount())}.Build()
}

func pageLaunchToRPC(d *annotationsv1.PageLaunchDetails) *sharedannotationsv1.PageLaunch {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.PageLaunch_builder{
		Path:                nonEmpty(d.GetPath()),
		VisitorCount:        ifSet(d.HasVisitorCount(), d.GetVisitorCount()),
		PeakDayVisitorCount: ifSet(d.HasPeakDayVisitorCount(), d.GetPeakDayVisitorCount()),
		PeakDayStartTime:    d.GetPeakDayStartTime(),
	}.Build()
}

func cookielessShiftToRPC(d *annotationsv1.CookielessShiftDetails) *sharedannotationsv1.CookielessShift {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.CookielessShift_builder{
		VisitorCount:                   ifSet(d.HasVisitorCount(), d.GetVisitorCount()),
		CookielessVisitorCount:         ifSet(d.HasCookielessVisitorCount(), d.GetCookielessVisitorCount()),
		PreviousVisitorCount:           ifSet(d.HasPreviousVisitorCount(), d.GetPreviousVisitorCount()),
		PreviousCookielessVisitorCount: ifSet(d.HasPreviousCookielessVisitorCount(), d.GetPreviousCookielessVisitorCount()),
	}.Build()
}
