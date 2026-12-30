package selfanalytics

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/core/auth/oauth"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/sdkname"
)

const (
	// pageSize is how many rows a list returns at a time.
	pageSize = 1000
	// projectsAtOnce is how many projects' whole histories one query reads. If it is too slow once, it is on every pass.
	projectsAtOnce = 100
	// lookupTime is plenty for reading one event. So a project whose lookup always fails costs a pass only seconds.
	lookupTime = 5 * time.Second
)

// eachPage calls use with all the rows of a list, page by page. list returns the next rows after an id, in the ids' order. A page
// that fails doesn't stop the next ones, since it is there again on every pass.
func eachPage[R any](ctx context.Context, what string, list func(afterID string) ([]R, error), id func(R) string, use func([]R) error) error {
	var errs []error
	for after := ""; ; {
		rows, err := list(after)
		if err != nil {
			errs = append(errs, failed(ctx, "list "+what, err))
		}
		if len(rows) == 0 {
			return errors.Join(errs...)
		}
		errs = append(errs, use(rows))
		after = id(rows[len(rows)-1])
	}
}

// eachReport stores what tell says of each row of such a list.
func eachReport[R any](ctx context.Context, s *Service, what string, list func(after string) ([]R, error), id func(R) string, tell func(R) []report) error {
	return eachPage(ctx, what, list, id, func(rows []R) error {
		var reports []report
		for _, row := range rows {
			reports = append(reports, tell(row)...)
		}
		return s.store(ctx, reports)
	})
}

// signups reports each account.
func (s *Service) signups(ctx context.Context) error {
	return eachPage(ctx, "sign-ups", func(afterID string) ([]dbread.ListUnreportedSignupsRow, error) {
		return s.reads.ListUnreportedSignups(ctx, dbread.ListUnreportedSignupsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(c dbread.ListUnreportedSignupsRow) string { return c.ID }, func(customers []dbread.ListUnreportedSignupsRow) error {
		reports := make([]report, len(customers))
		for i, c := range customers {
			reports[i] = signup(c)
		}
		return s.store(ctx, reports)
	})
}

func signup(c dbread.ListUnreportedSignupsRow) report {
	method := c.Provider // as whoever runs this server named it, such as google
	switch {
	case method == "":
		method = "email"
	case strings.HasPrefix(method, string(oauth.ConnectionProviderName(""))):
		method = "sso" // an organization's own
	}
	extra := props{}
	if c.OrgID.Valid {
		extra["workspaceId"] = text(c.OrgID.String)
		switch {
		case c.OwnOrg: // they came on their own
		case c.JoinedViaDomain.Valid:
			extra["joinedBy"] = text("domain")
		default:
			extra["joinedBy"] = text("invite")
		}
	}
	return report{
		about: subject{customerID: c.ID}, key: c.ID, at: c.CreateTime.Time,
		event: commoneventsv1.SignupProperties_builder{Method: &method}.Build(), extra: extra,
	}
}

// firstEvents reports each project whose first event has arrived.
func (s *Service) firstEvents(ctx context.Context) error {
	return eachPage(ctx, "projects without a first event", func(afterID string) ([]dbread.ListUnreportedProjectsRow, error) {
		return s.reads.ListUnreportedProjects(ctx, dbread.ListUnreportedProjectsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: projectsAtOnce})
	}, func(p dbread.ListUnreportedProjectsRow) string { return p.ID }, func(projects []dbread.ListUnreportedProjectsRow) error {
		orgs, err := s.projectsToAsk(ctx, projects)
		if err != nil || len(orgs) == 0 {
			return err
		}
		firsts, err := s.firstArrivals(ctx, orgs)
		if err != nil {
			return err
		}
		var errs []error
		for _, first := range firsts {
			if ctx.Err() != nil {
				break // the next pass goes on from here
			}
			errs = append(errs, s.firstEvent(ctx, first, orgs[first.projectID]))
		}
		return errors.Join(errs...)
	})
}

// firstEvent reports one project's first event. It is stored right away, so a pass that runs out of time keeps what it has.
func (s *Service) firstEvent(ctx context.Context, first arrival, orgID string) error {
	lib, err := s.libOf(ctx, first)
	if err != nil {
		return err
	}
	extra := projectProps(first.projectID, orgID)
	if name := sdkname.Lib(lib); sdkname.Known(name) { // a public key can send anything else
		extra["sdk"] = text(name)
	}
	return s.store(ctx, []report{{about: subject{orgID: orgID}, kind: "first_event_received", key: first.projectID, at: first.arrived, extra: extra}})
}

// projectsToAsk returns the organizations of the projects by the projects' ids, without those that nobody can be told of. These
// never get a mark, so ClickHouse would read all the demo's events on every pass.
func (s *Service) projectsToAsk(ctx context.Context, projects []dbread.ListUnreportedProjectsRow) (map[string]string, error) {
	subjects := make([]subject, len(projects))
	for i, p := range projects {
		subjects[i] = subject{orgID: p.OrgID}
	}
	told, err := persons(ctx, s.reads, subjects)
	if err != nil {
		return nil, err
	}
	orgs := map[string]string{}
	for i, p := range projects {
		if _, ok := told[subjects[i]]; ok {
			orgs[p.ID] = p.OrgID
		}
	}
	return orgs, nil
}

// arrival is the event of a project that arrived first. It can say of itself that it happened long before that, or later.
type arrival struct {
	projectID         string
	arrived, occurred time.Time
}

// firstArrivals reads only two narrow columns of the projects' events, so that even a big project's whole history is quick.
func (s *Service) firstArrivals(ctx context.Context, orgs map[string]string) ([]arrival, error) {
	sql, args, err := chq.NewQuery().
		Select("project_id", "min(insert_time)", "argMin(occur_time, insert_time)").
		From("events").
		Where(chq.In("project_id", slices.Sorted(maps.Keys(orgs)))).
		GroupBy("project_id").
		Build()
	if err != nil {
		return nil, failed(ctx, "build the query for first events", err)
	}
	var firsts []arrival
	err = s.ch.EachRow(ctx, "first events", "", sql, args, func(rows driver.Rows) error {
		var a arrival
		if err := rows.Scan(&a.projectID, &a.arrived, &a.occurred); err != nil {
			return err
		}
		firsts = append(firsts, a)
		return nil
	})
	return firsts, err
}

// libOf reads the $lib of an event, by times that lead ClickHouse right to it.
func (s *Service) libOf(ctx context.Context, a arrival) (lib string, err error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTime)
	defer cancel()
	sql, args, err := chq.NewQuery().
		Select(chq.AutoPropertyProjectionFor(autoprop.PropLib, "").StringSQL).
		From("events").
		Where(
			chq.Eq("project_id", a.projectID),
			chq.Gte("occur_time", a.occurred), chq.Lte("occur_time", a.occurred),
			chq.Gte("insert_time", a.arrived), chq.Lte("insert_time", a.arrived),
		).
		Limit(1).
		Build()
	if err != nil {
		return "", failed(ctx, "build the query for a first event's SDK", err)
	}
	err = s.ch.EachRow(ctx, "a first event's SDK", a.projectID, sql, args, func(rows driver.Rows) error { return rows.Scan(&lib) })
	return lib, err
}

// firstInsights reports each project that has its first chart.
func (s *Service) firstInsights(ctx context.Context) error {
	return eachPage(ctx, "first charts", func(afterID string) ([]dbread.ListUnreportedFirstInsightsRow, error) {
		return s.reads.ListUnreportedFirstInsights(ctx, dbread.ListUnreportedFirstInsightsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(p dbread.ListUnreportedFirstInsightsRow) string { return p.ID }, func(projects []dbread.ListUnreportedFirstInsightsRow) error {
		reports := make([]report, len(projects))
		for i, p := range projects {
			extra := projectProps(p.ID, p.OrgID)
			extra["chartCount"] = number(p.ChartCount)
			reports[i] = report{about: subject{orgID: p.OrgID}, kind: "first_insight_created", key: p.ID, at: p.CreateTime.Time, extra: extra}
		}
		return s.store(ctx, reports)
	})
}

func projectProps(projectID, orgID string) props {
	return props{"projectId": text(projectID), "workspaceId": text(orgID)}
}
