package main

// Two made-up weeks for `pug email preview`, as week_summaries stores one.
const (
	sampleWeek = `{
		"timeRange": {"from": "2026-03-09T00:00:00Z", "to": "2026-03-16T00:00:00Z"},
		"visitors": {
			"visitorCount": "1240", "usualVisitorCount": 830, "usual": false,
			"dailyVisitorCounts": ["118", "415", "342", "148", "121", "98", "104"], "usualDailyVisitorCount": 125
		},
		"worked": [
			{
				"id": "news", "startTime": "2026-03-10T14:00:00Z", "endTime": "2026-03-12T00:00:00Z",
				"trafficSource": {"referrerDomain": "news.ycombinator.com", "visitorCount": "412", "outcome": {
					"visitorCount": "412", "goals": [{"displayName": "Sign up", "visitorCount": "34", "usualVisitorsInSpan": 7}]
				}}
			},
			{"pageLaunch": {"path": "/blog/faster-builds", "visitorCount": "371", "firstViewTime": "2026-03-10T13:30:00Z"}},
			{"bestDay": {
				"peakDayVisitorCount": "415", "peakDayStartTime": "2026-03-10T00:00:00Z",
				"previousBestDayVisitorCount": "301", "previousBestDayStartTime": "2026-01-14T00:00:00Z"
			}}
		],
		"workedSources": [{"annotationId": "news", "visitorCount": "412", "stoodOut": true}],
		"stoppedEvents": [{"eventKind": "checkout_started", "visitorCount": "320", "lastEventTime": "2026-03-12T17:42:00Z"}],
		"goals": [
			{"displayName": "Sign up", "visitorCount": "61", "usualVisitorCount": 24},
			{"displayName": "Book a call", "visitorCount": "4", "usualVisitorCount": 5}
		],
		"changes": [
			{"property": "$referrerDomain", "value": "instagram.com", "visitorCount": "35", "usualVisitorCount": 120},
			{"property": "$country", "value": "IN", "visitorCount": "310", "usualVisitorCount": 140}
		]
	}`

	sampleFewerWeek = `{
		"timeRange": {"from": "2026-04-13T00:00:00Z", "to": "2026-04-20T00:00:00Z"},
		"visitors": {
			"visitorCount": "540", "usualVisitorCount": 860, "usual": false,
			"dailyVisitorCounts": ["92", "88", "84", "80", "75", "62", "71"], "usualDailyVisitorCount": 130
		},
		"goals": [
			{"displayName": "Sign up", "visitorCount": "9", "usualVisitorCount": 26},
			{"displayName": "Book a call", "visitorCount": "4", "usualVisitorCount": 5}
		],
		"changes": [
			{
				"property": "$referrerDomain", "value": "google.com", "visitorCount": "120", "usualVisitorCount": 410,
				"steadyValues": ["instagram.com", "linkedin.com"]
			},
			{"property": "$pathname", "value": "/pricing", "visitorCount": "38", "usualVisitorCount": 126}
		]
	}`
)
