package endpoints

import (
	"testing"
	"time"
)

func TestNews(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	// stopped is a proxy whose calls fail since began, and whose last event came before that.
	stopped := func(problem Problem, began, event time.Duration, told string) Endpoint {
		return Endpoint{
			AnswerTime: ago(began + 5*time.Minute), EventTime: ago(event), Problem: problem, ProblemTime: ago(began), ProblemCount: 3, Told: told,
		}
	}
	toldBefore := func(e Endpoint, d time.Duration) Endpoint {
		e.StopToldTime = ago(d)
		return e
	}
	twice := func(e Endpoint) Endpoint {
		e.ProblemCount = 2
		return e
	}
	unused := func(e Endpoint) Endpoint {
		e.EventTime = time.Time{}
		return e
	}
	// some is a proxy of which only some people may have heard what they last did.
	some := func(e Endpoint) Endpoint {
		e.Telling = true
		return e
	}
	works := Endpoint{AnswerTime: ago(0), EventTime: ago(time.Hour), Told: "works"}
	failsOnce := works
	failsOnce.Problem, failsOnce.ProblemTime, failsOnce.ProblemCount = ProblemUnreachable, ago(0), 1
	for _, tc := range []struct {
		name string
		e    Endpoint
		want News
	}{
		{"nothing yet", Endpoint{}, ""},
		{"calls that never got through", Endpoint{Problem: ProblemUnreachable, ProblemTime: ago(time.Hour), ProblemCount: 12}, ""},
		{"the first right answer", Endpoint{AnswerTime: ago(0)}, NewsReady},
		{"the first event, at a site that refuses the calls", Endpoint{EventTime: ago(0), Problem: ProblemRefused, ProblemTime: ago(day), ProblemCount: 50}, NewsReady},
		{"it works, and they know", Endpoint{AnswerTime: ago(0), EventTime: ago(0), Told: "works"}, ""},
		{"no event for a day, and they know that it works", Endpoint{AnswerTime: ago(0), EventTime: ago(2 * day), Told: "works"}, ""},

		{"two failed calls", twice(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "works")), ""},
		// Of these, only pug can mend anything.
		{"a name has lost its certificate", stopped(ProblemCertificate, 20*time.Minute, time.Hour, "works"), ""},
		{"nobody answers by a name, and its record is right", stopped(ProblemInternal, 20*time.Minute, time.Hour, "works"), ""},
		{"a name's record is gone", stopped(ProblemNoRecord, 20*time.Minute, time.Hour, "works"), NewsStopped},
		{"it stopped", stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "works"), NewsStopped},
		{"another answer in its place", stopped(ProblemOtherAnswer, 20*time.Minute, time.Hour, "works"), NewsStopped},
		{"it stopped passing on the visitor, and events go on", stopped(ProblemNoVisitor, 20*time.Minute, time.Minute, "works"), NewsStopped},
		{"it stopped, and they know", toldBefore(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "stopped"), time.Minute), ""},
		{"it stopped on a Sunday, at a site for work", stopped(ProblemUnreachable, 20*time.Minute, 3*day, "works"), NewsStopped},
		{"the last event came just under a week before", stopped(ProblemUnreachable, 20*time.Minute, 7*day+19*time.Minute, "works"), NewsStopped},
		{"nobody had used it for a week", stopped(ProblemUnreachable, 20*time.Minute, 7*day+20*time.Minute, "works"), ""},
		{"nobody has ever used it", unused(stopped(ProblemUnreachable, 20*time.Minute, 0, "works")), ""},
		{"it stopped before anybody heard that it works", stopped(ProblemUnreachable, 20*time.Minute, time.Hour, ""), ""},
		{"the last visitors after a move are gone", stopped(ProblemOtherAnswer, day+time.Hour, day, "works"), NewsStopped},
		{"events went on for weeks after the calls began to fail, until just under a week ago", stopped(ProblemNoVisitor, 40*day, 7*day-time.Second, "works"), NewsStopped},
		{"events went on for weeks after the calls began to fail, until a week ago", stopped(ProblemNoVisitor, 40*day, 7*day, "works"), ""},

		{"the site refuses the calls, no event for some hours", stopped(ProblemRefused, day-time.Second, day, "works"), ""},
		{"the site refuses the calls, no event for a day", stopped(ProblemRefused, day, day+time.Minute, "works"), NewsStopped},

		{"it stopped again within a day", toldBefore(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "works"), day-time.Second), ""},
		{"it stopped again a day later", toldBefore(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "works"), day), NewsStopped},

		{"it answers again", toldBefore(Endpoint{AnswerTime: ago(0), EventTime: ago(time.Hour), Told: "stopped"}, time.Hour), NewsWorksAgain},
		{"it answers again, and nobody uses it", toldBefore(Endpoint{AnswerTime: ago(0), EventTime: ago(2 * day), Told: "stopped"}, time.Hour), NewsWorksAgain},
		{"events come again, though the calls fail", toldBefore(stopped(ProblemRefused, 2*day, 0, "stopped"), day), NewsWorksAgain},
		{"a visitor gets through hours after it stopped", toldBefore(stopped(ProblemUnreachable, day-time.Second, 0, "stopped"), 23*time.Hour), ""},
		{"a visitor gets through a day after it stopped", toldBefore(stopped(ProblemUnreachable, day, 0, "stopped"), 23*time.Hour), NewsWorksAgain},

		{"the email that it is ready may not have gone out", some(Endpoint{AnswerTime: ago(0), Told: "works"}), NewsReady},
		{"only some know that it stopped", some(toldBefore(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "stopped"), time.Minute)), NewsStopped},
		{"only some know that it stopped, and by now only pug can mend it", some(toldBefore(stopped(ProblemInternal, 20*time.Minute, time.Hour, "stopped"), time.Minute)), ""},
		{"only some know that it stopped, and now it waits for a certificate", some(toldBefore(stopped(ProblemCertificate, 20*time.Minute, time.Hour, "stopped"), time.Minute)), ""},
		{"only some know that it stopped, and it answers again", some(toldBefore(Endpoint{AnswerTime: ago(0), EventTime: ago(time.Hour), Told: "stopped"}, time.Hour)), NewsWorksAgain},
		{"only some know that it works again", some(toldBefore(works, time.Hour)), NewsWorksAgain},
		{"only some know that it works again, and the next call failed", some(toldBefore(failsOnce, time.Hour)), ""},
		{"only some know that it works again, and it stopped within a day", some(toldBefore(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "works"), day-time.Second)), ""},
		{"only some know that it works again, and it stopped a day later", some(toldBefore(stopped(ProblemUnreachable, 20*time.Minute, time.Hour, "works"), day)), NewsStopped},
	} {
		if got := tc.e.News(now); got != tc.want {
			t.Errorf("%s: news = %q, want %q", tc.name, got, tc.want)
		}
	}
}
