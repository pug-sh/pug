package annotations

import (
	"google.golang.org/protobuf/proto"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
)

// ToShared returns a note as the apps connected to its project read it. The text of a note pug wrote is a fixed title,
// since the stored one quotes what visitors sent, and what pug saw is in the fields of its kind.
func ToShared(n *annotationsv1.Annotation) *sharedannotationsv1.Annotation {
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
		b.Text = proto.String(PugTitle(n.GetOrigin()))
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
	case annotationsv1.Origin_ORIGIN_RELEASE:
		b.WebsiteRelease = websiteReleaseToRPC(n.GetRelease().GetWebsite())
		b.AppRelease = appReleaseToRPC(n.GetRelease().GetApp())
	case annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:
		b.ContentLaunch = contentLaunchToRPC(n.GetContentLaunch())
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
		NewVisitorCount:                   ifSet(d.HasNewVisitorCount(), d.GetNewVisitorCount()),
		PageViewCount:                     ifSet(d.HasPageViewCount(), d.GetPageViewCount()),
		ReferredVisitorCount:              ifSet(d.HasReferredVisitorCount(), d.GetReferredVisitorCount()),
		SetupBusiestHalfHourVisitorCount:  ifSet(d.HasSetupPeakVisitorCount(), d.GetSetupPeakVisitorCount()),
		ProjectMedianHalfHourVisitorCount: ifSet(d.HasProjectMedianVisitorCount(), d.GetProjectMedianVisitorCount()),
		Hostname:                          nonEmpty(d.GetHostname()),
		Browser:                           nonEmpty(d.GetBrowser()),
		BrowserVersion:                    nonEmpty(d.GetBrowserVersion()),
		Os:                                nonEmpty(d.GetOs()),
		OsVersion:                         nonEmpty(d.GetOsVersion()),
		ScreenSize:                        nonEmpty(d.GetScreenSize()),
		TimeZone:                          nonEmpty(d.GetTimeZone()),
	}.Build()
}

func trafficSourceToRPC(d *annotationsv1.TrafficSourceDetails) *sharedannotationsv1.TrafficSource {
	if d == nil {
		return nil
	}
	page, campaign := d.GetLandingPage(), d.GetCampaign()
	b := sharedannotationsv1.TrafficSource_builder{
		ReferrerDomain:                 nonEmpty(d.GetReferrerDomain()),
		VisitorCount:                   ifSet(d.HasVisitorCount(), d.GetVisitorCount()),
		PeakDayVisitorCount:            ifSet(d.HasPeakDayVisitorCount(), d.GetPeakDayVisitorCount()),
		DayCount:                       ifSet(d.HasDayCount(), d.GetDayCount()),
		UsualDailyVisitors:             ifSet(d.HasUsualDailyVisitors(), d.GetUsualDailyVisitors()),
		LandingPath:                    nonEmpty(page.GetPath()),
		LandingPathPeakDayVisitorCount: ifSet(page.HasPeakDayVisitorCount(), page.GetPeakDayVisitorCount()),
		UtmCampaign:                    nonEmpty(campaign.GetUtmCampaign()),
		UtmSource:                      nonEmpty(campaign.GetUtmSource()),
		UtmMedium:                      nonEmpty(campaign.GetUtmMedium()),
		UtmCampaignPeakDayVisitorCount: ifSet(campaign.HasPeakDayVisitorCount(), campaign.GetPeakDayVisitorCount()),
	}
	if o := d.GetOutcome(); o != nil {
		b.Outcome = sharedannotationsv1.TrafficSourceOutcome_builder{
			VisitorCount:                ifSet(o.HasVisitorCount(), o.GetVisitorCount()),
			NextStepVisitorCount:        ifSet(o.HasNextStepVisitorCount(), o.GetNextStepVisitorCount()),
			PendingVisitorCount:         ifSet(o.HasPendingVisitorCount(), o.GetPendingVisitorCount()),
			UsualNextStepVisitorsInSpan: ifSet(o.HasUsualNextStepVisitorsInSpan(), o.GetUsualNextStepVisitorsInSpan()),
			Goals:                       goalsToRPC(o.GetGoals()),
		}.Build()
	}
	return b.Build()
}

func goalsToRPC(goals []*annotationsv1.GoalOutcome) []*sharedannotationsv1.GoalOutcome {
	out := make([]*sharedannotationsv1.GoalOutcome, len(goals))
	for i, g := range goals {
		out[i] = sharedannotationsv1.GoalOutcome_builder{
			GoalId:              nonEmpty(g.GetGoalId()),
			GoalEtag:            nonEmpty(g.GetGoalEtag()),
			DisplayName:         nonEmpty(g.GetDisplayName()),
			VisitorCount:        ifSet(g.HasVisitorCount(), g.GetVisitorCount()),
			PendingVisitorCount: ifSet(g.HasPendingVisitorCount(), g.GetPendingVisitorCount()),
			UsualVisitorsInSpan: ifSet(g.HasUsualVisitorsInSpan(), g.GetUsualVisitorsInSpan()),
		}.Build()
	}
	return out
}

func trafficGapToRPC(d *annotationsv1.TrafficGapDetails) *sharedannotationsv1.TrafficGap {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.TrafficGap_builder{
		UsualDailyVisitorCount: ifSet(d.HasUsualDailyVisitorCount(), d.GetUsualDailyVisitorCount()),
		FirstDayVisitorCount:   ifSet(d.HasFirstWindowVisitorCount(), d.GetFirstWindowVisitorCount()),
		SecondDayVisitorCount:  ifSet(d.HasSecondWindowVisitorCount(), d.GetSecondWindowVisitorCount()),
		VisitorCount:           ifSet(d.HasVisitorCount(), d.GetVisitorCount()),
		DailyVisitorCounts:     d.GetDailyVisitorCounts(),
		LastVisitorTime:        d.GetLastVisitorTime(),
		AverageDailyVisitors:   ifSet(d.HasAverageDailyVisitors(), d.GetAverageDailyVisitors()),
		LastRelease:            d.GetLastRelease(),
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
		MarkVisitorCount:            ifSet(d.GetMarkVisitorCount() > 0, d.GetMarkVisitorCount()),
		DayCount:                    ifSet(d.HasDayCount(), d.GetDayCount()),
		HistoryCut:                  ifSet(d.GetHistoryCut(), true),
		BurstsLeftOut:               ifSet(d.GetBurstsLeftOut(), true),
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
		FirstViewTime:       d.GetFirstViewTime(),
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
		PreviousDayCount:               ifSet(d.HasPreviousDayCount(), d.GetPreviousDayCount()),
		LastRelease:                    d.GetLastRelease(),
	}.Build()
}

func websiteReleaseToRPC(d *annotationsv1.WebsiteRelease) *sharedannotationsv1.WebsiteRelease {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.WebsiteRelease_builder{
		Hostname:     nonEmpty(d.GetHostname()),
		VersionCount: ifSet(d.HasVersionCount(), d.GetVersionCount()),
	}.Build()
}

func appReleaseToRPC(d *annotationsv1.AppRelease) *sharedannotationsv1.AppRelease {
	if d == nil {
		return nil
	}
	platforms := make([]*sharedannotationsv1.AppReleasePlatform, len(d.GetPlatforms()))
	for i, p := range d.GetPlatforms() {
		platforms[i] = sharedannotationsv1.AppReleasePlatform_builder{
			Platform:             nonEmpty(p.GetPlatform()),
			ReleaseTime:          p.GetReleaseTime(),
			VisitorCount:         ifSet(p.HasVisitorCount(), p.GetVisitorCount()),
			PlatformVisitorCount: ifSet(p.HasPlatformVisitorCount(), p.GetPlatformVisitorCount()),
		}.Build()
	}
	return sharedannotationsv1.AppRelease_builder{Version: nonEmpty(d.GetVersion()), Platforms: platforms}.Build()
}

func contentLaunchToRPC(d *annotationsv1.ContentLaunchDetails) *sharedannotationsv1.ContentLaunch {
	if d == nil {
		return nil
	}
	return sharedannotationsv1.ContentLaunch_builder{
		IdProperty:              nonEmpty(d.GetIdProperty()),
		ContentId:               nonEmpty(d.GetContentId()),
		DisplayName:             nonEmpty(d.GetDisplayName()),
		FirstEventTime:          d.GetFirstEventTime(),
		PeakDayVisitorCount:     ifSet(d.HasPeakDayVisitorCount(), d.GetPeakDayVisitorCount()),
		PeakDayStartTime:        d.GetPeakDayStartTime(),
		PeakDayAppVisitorCount:  ifSet(d.HasPeakDayAppVisitorCount(), d.GetPeakDayAppVisitorCount()),
		UsualDailyVisitorCount:  ifSet(d.HasUsualDailyVisitorCount(), d.GetUsualDailyVisitorCount()),
		PeakDayOtherLaunchCount: ifSet(d.HasPeakDayOtherLaunchCount(), d.GetPeakDayOtherLaunchCount()),
		Goals:                   goalsToRPC(d.GetGoals()),
	}.Build()
}
