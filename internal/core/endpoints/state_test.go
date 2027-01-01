package endpoints

import (
	"testing"
	"time"
)

func TestState(t *testing.T) {
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tc := range []struct {
		name string
		e    Endpoint
		want State
	}{
		{"nothing yet", Endpoint{}, Waiting},
		{"calls that never got through", Endpoint{Problem: ProblemUnreachable, ProblemTime: ago(time.Hour), ProblemCount: 12}, Waiting},
		{"never passed on the visitor", Endpoint{Problem: ProblemNoVisitor, ProblemTime: ago(time.Hour), ProblemCount: 12}, Waiting},
		{"a right answer, no event", Endpoint{AnswerTime: ago(time.Minute)}, Ready},
		{"two failed calls after a right answer", Endpoint{
			AnswerTime: ago(20 * time.Minute), Problem: ProblemUnreachable, ProblemTime: ago(10 * time.Minute), ProblemCount: 2,
		}, Ready},
		{"three failed calls after a right answer", Endpoint{
			AnswerTime: ago(20 * time.Minute), Problem: ProblemUnreachable, ProblemTime: ago(15 * time.Minute), ProblemCount: 3,
		}, Broken},
		{"three failed calls in a few minutes", Endpoint{
			AnswerTime: ago(20 * time.Minute), Problem: ProblemUnreachable, ProblemTime: ago(8*time.Minute - time.Second), ProblemCount: 3,
		}, Ready},
		{"three failed calls in eight minutes", Endpoint{
			AnswerTime: ago(20 * time.Minute), Problem: ProblemUnreachable, ProblemTime: ago(8 * time.Minute), ProblemCount: 3,
		}, Broken},
		{"an event in the last day", Endpoint{EventTime: ago(24*time.Hour - time.Second)}, Working},
		{"no event for a day", Endpoint{EventTime: ago(24 * time.Hour)}, Quiet},
		{"no event for a day, but right answers", Endpoint{EventTime: ago(48 * time.Hour), AnswerTime: ago(time.Minute)}, Quiet},
		{"events before pug's first call, which the site refuses", Endpoint{
			EventTime: ago(2 * time.Hour), Problem: ProblemRefused, ProblemTime: ago(time.Hour), ProblemCount: 12,
		}, Working},
		{"events, though the site refuses the calls", Endpoint{
			EventTime: ago(time.Minute), Problem: ProblemRefused, ProblemTime: ago(48 * time.Hour), ProblemCount: 500,
		}, Working},
		{"no event for a day, and the calls never got through", Endpoint{
			EventTime: ago(30 * time.Hour), Problem: ProblemRefused, ProblemTime: ago(48 * time.Hour), ProblemCount: 500,
		}, Quiet},
		{"events since the calls began to fail", Endpoint{
			EventTime: ago(time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemRefused, ProblemTime: ago(50 * time.Minute), ProblemCount: 10,
		}, Working},
		{"no event since the calls began to fail", Endpoint{
			EventTime: ago(55 * time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemOtherAnswer, ProblemTime: ago(50 * time.Minute), ProblemCount: 10,
		}, Broken},
		{"one failed call, no event since", Endpoint{
			EventTime: ago(55 * time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemOtherAnswer, ProblemTime: ago(time.Minute), ProblemCount: 1,
		}, Working},
		{"some events after the site moved", Endpoint{
			EventTime: ago(24*time.Hour - time.Second), AnswerTime: ago(26 * time.Hour), Problem: ProblemOtherAnswer, ProblemTime: ago(25 * time.Hour), ProblemCount: 300,
		}, Working},
		{"none for a day after those", Endpoint{
			EventTime: ago(24 * time.Hour), AnswerTime: ago(26 * time.Hour), Problem: ProblemOtherAnswer, ProblemTime: ago(25 * time.Hour), ProblemCount: 300,
		}, Broken},
		{"a last event almost a day after the calls began to fail", Endpoint{
			EventTime: ago(24*time.Hour + time.Second), AnswerTime: ago(49 * time.Hour), Problem: ProblemUnreachable, ProblemTime: ago(48 * time.Hour), ProblemCount: 300,
		}, Broken},
		{"a quiet weekend at a site that has refused the calls for longer", Endpoint{
			EventTime: ago(24 * time.Hour), AnswerTime: ago(49 * time.Hour), Problem: ProblemRefused, ProblemTime: ago(48 * time.Hour), ProblemCount: 300,
		}, Quiet},
		{"it stopped passing on the visitor", Endpoint{
			EventTime: ago(time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemNoVisitor, ProblemTime: ago(2 * time.Minute), ProblemCount: 1,
		}, Broken},
		{"it leads to another Pug now", Endpoint{
			AnswerTime: ago(time.Hour), Problem: ProblemOtherPug, ProblemTime: ago(2 * time.Minute), ProblemCount: 1,
		}, Broken},

		{"a name, nothing yet", Endpoint{Target: theTarget}, Waiting},
		{"a name without a record", Endpoint{Target: theTarget, Problem: ProblemNoRecord, ProblemTime: ago(time.Hour), ProblemCount: 12}, Waiting},
		{"a name with another target", Endpoint{Target: theTarget, Problem: ProblemOtherTarget, ProblemTime: ago(time.Hour), ProblemCount: 12}, Waiting},
		{"a name behind Cloudflare's proxy", Endpoint{Target: theTarget, Problem: ProblemProxied, ProblemTime: ago(time.Hour), ProblemCount: 12}, Waiting},
		{"a name that waits for its certificate", Endpoint{Target: theTarget, Problem: ProblemCertificate, ProblemTime: ago(time.Minute), ProblemCount: 1}, Securing},
		{"a name that can't get one", Endpoint{Target: theTarget, Problem: ProblemCAA, ProblemTime: ago(time.Hour), ProblemCount: 12}, Securing},
		{"a name that Cloudflare refuses", Endpoint{Target: theTarget, Problem: ProblemNameRefused, ProblemTime: ago(time.Hour), ProblemCount: 12}, Securing},
		{"a name that has its certificate and doesn't answer yet", Endpoint{
			Target: theTarget, Problem: ProblemUnreachable, ProblemTime: ago(time.Minute), ProblemCount: 1,
		}, Securing},
		{"a name that answers", Endpoint{Target: theTarget, AnswerTime: ago(time.Minute)}, Ready},
		{"a name whose certificate is in trouble, and events come", Endpoint{
			Target: theTarget, EventTime: ago(time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemCertificate, ProblemTime: ago(50 * time.Minute), ProblemCount: 10,
		}, Working},
		// Visitors' devices remember a record for a while, and their events say nothing about the next visitor.
		{"a name whose record is gone, and events still come", Endpoint{
			Target: theTarget, EventTime: ago(time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemNoRecord, ProblemTime: ago(50 * time.Minute), ProblemCount: 10,
		}, Broken},
		{"a name whose record was gone twice, and events come", Endpoint{
			Target: theTarget, EventTime: ago(time.Minute), AnswerTime: ago(time.Hour), Problem: ProblemNoRecord, ProblemTime: ago(50 * time.Minute), ProblemCount: 2,
		}, Working},
		{"a name whose record leads elsewhere, and events come for more than a day", Endpoint{
			Target: theTarget, EventTime: ago(time.Minute), AnswerTime: ago(26 * time.Hour), Problem: ProblemOtherTarget, ProblemTime: ago(25 * time.Hour), ProblemCount: 300,
		}, Working},
		// No call ever got through, and events did.
		{"a name that only had events, and its record is gone", Endpoint{
			Target: theTarget, EventTime: ago(time.Hour), Problem: ProblemNoRecord, ProblemTime: ago(50 * time.Minute), ProblemCount: 10,
		}, Broken},
		{"a name whose record leads to another org's target, and events come all the same", Endpoint{
			Target: theTarget, EventTime: ago(time.Minute), Problem: ProblemOtherTarget, ProblemTime: ago(50 * time.Minute), ProblemCount: 10,
		}, Working},
		{"none for a day after those", Endpoint{
			Target: theTarget, EventTime: ago(24 * time.Hour), Problem: ProblemOtherTarget, ProblemTime: ago(25 * time.Hour), ProblemCount: 300,
		}, Broken},
	} {
		if got := tc.e.State(now); got != tc.want {
			t.Errorf("%s: state = %d, want %d", tc.name, got, tc.want)
		}
	}
}
