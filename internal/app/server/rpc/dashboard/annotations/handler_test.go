package annotations

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1/annotationsv1connect"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// codeOf is the code an error reaches the client with: an apperr.Error's own,
// which the error interceptor turns into a Connect error, or a Connect error's.
func codeOf(err error) connect.Code {
	if appErr, ok := errors.AsType[*apperr.Error](err); ok {
		return appErr.Code()
	}
	return connect.CodeOf(err)
}

func TestAnnotationErrors(t *testing.T) {
	for _, c := range []struct {
		err    error
		code   connect.Code
		reason apperr.Reason
	}{
		{coreannotations.ErrNotFound, connect.CodeNotFound, apperr.ReasonAnnotationNotFound},
		{coreannotations.ErrNotEditable, connect.CodeFailedPrecondition, apperr.ReasonAnnotationNotEditable},
		{coreannotations.ErrUnsupportedEmoji, connect.CodeInvalidArgument, apperr.ReasonAnnotationEmojiUnsupported},
		{coreannotations.ErrInvalidRange, connect.CodeInvalidArgument, apperr.ReasonAnnotationRangeInvalid},
		{coreannotations.ErrChanged, connect.CodeAborted, apperr.ReasonAnnotationChanged},
		{coreannotations.ErrInvalidChartQuery, connect.CodeInvalidArgument, apperr.ReasonAnnotationChartQueryInvalid},
		{context.Canceled, connect.CodeCanceled, ""},
		{errors.New("boom"), connect.CodeInternal, ""},
	} {
		err := annotationError(c.err)
		if got := codeOf(err); got != c.code {
			t.Errorf("annotationError(%v) code = %v, want %v", c.err, got, c.code)
		}
		var appErr *apperr.Error
		if c.reason != "" && (!errors.As(err, &appErr) || appErr.Reason() != c.reason) {
			t.Errorf("annotationError(%v) = %v, want reason %s", c.err, err, c.reason)
		}
	}
}

// The client reads why a note can't be edited, and every note pug writes is one.
func TestNotEditableMessage(t *testing.T) {
	var appErr *apperr.Error
	err := annotationError(coreannotations.ErrNotEditable)
	if !errors.As(err, &appErr) || appErr.Message() != "a note pug wrote can be dismissed but not edited" {
		t.Errorf("annotationError(ErrNotEditable) = %v, want \"a note pug wrote can be dismissed but not edited\"", err)
	}
}

func TestRequiresProject(t *testing.T) {
	s := NewServer(nil, nil)
	_, listErr := s.List(t.Context(), connect.NewRequest(&annotationsv1.ListRequest{}))
	_, compareErr := s.Compare(t.Context(), connect.NewRequest(&annotationsv1.CompareRequest{}))
	for call, err := range map[string]error{"List": listErr, "Compare": compareErr} {
		if got := codeOf(err); got != connect.CodeUnauthenticated {
			t.Errorf("%s with no principal = %v, want Unauthenticated", call, err)
		}
	}
}

type fakeComparer struct {
	err                 error
	projectID, timezone string
}

func (f *fakeComparer) Compare(_ context.Context, projectID, timezone string, _ *annotationsv1.CompareRequest, _ time.Time) (*annotationsv1.CompareResponse, error) {
	f.projectID, f.timezone = projectID, timezone
	if f.err != nil {
		return nil, f.err
	}
	return annotationsv1.CompareResponse_builder{Comparison: &annotationsv1.Comparison{}}.Build(), nil
}

func inProject(t *testing.T) context.Context {
	t.Helper()
	return authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "proj", ReportingTimezone: "Asia/Kolkata"}})
}

func TestCompare_UsesTheProjectsZone(t *testing.T) {
	f := &fakeComparer{}
	resp, err := (&Server{findings: f}).Compare(inProject(t), connect.NewRequest(&annotationsv1.CompareRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if f.projectID != "proj" || f.timezone != "Asia/Kolkata" || !resp.Msg.HasComparison() {
		t.Errorf("compared in %s, %s, and answered %v", f.projectID, f.timezone, resp.Msg)
	}
}

// A chart over the size limit is refused before anything is counted.
func TestCompare_RefusesAChartOverTheSizeLimit(t *testing.T) {
	f := &fakeComparer{}
	_, err := (&Server{findings: f}).Compare(inProject(t), connect.NewRequest(annotationsv1.CompareRequest_builder{ChartQuery: insightstest.OverMaxSize()}.Build()))
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code() != connect.CodeInvalidArgument || ae.Reason() != apperr.ReasonInvalidInsightQuery {
		t.Errorf("err = %v, want InvalidArgument %s", err, apperr.ReasonInvalidInsightQuery)
	}
	if f.projectID != "" {
		t.Error("the chart reached the service")
	}
}

func TestCompare_Errors(t *testing.T) {
	for _, c := range []struct {
		err    error
		code   connect.Code
		reason apperr.Reason
	}{
		{coreannotations.ErrNotFound, connect.CodeNotFound, apperr.ReasonAnnotationNotFound},
		{&coreinsights.InvalidQueryError{Message: "no such property"}, connect.CodeInvalidArgument, apperr.ReasonInvalidInsightQuery},
		{&coreinsights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY, Message: insightstest.TooMuchMemory}, connect.CodeResourceExhausted, "QUERY_TOO_MUCH_MEMORY"},
		{errors.New("boom"), connect.CodeInternal, ""},
	} {
		_, err := (&Server{findings: &fakeComparer{err: fmt.Errorf("compare: %w", c.err)}}).Compare(inProject(t), connect.NewRequest(&annotationsv1.CompareRequest{}))
		if got := codeOf(err); got != c.code {
			t.Errorf("%v: code %v, want %v", c.err, got, c.code)
		}
		if ae, ok := errors.AsType[*apperr.Error](err); c.reason != "" && (!ok || ae.Reason() != c.reason) {
			t.Errorf("%v: %v, want reason %s", c.err, err, c.reason)
		}
	}
}

type harness struct {
	pg      *pgxpool.Pool
	project string
	client  annotationsv1connect.AnnotationsServiceClient
}

// newHarness serves the API over HTTP to a caller named Ada, as a member of
// one project would reach it.
func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	org, project, customer := xid.New().String(), xid.New().String(), xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{customer}},
	} {
		if _, err := pg.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	path, handler := annotationsv1connect.NewAnnotationsServiceHandler(
		NewServer(coreannotations.NewService(pg), nil),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) {
		return &rpc.Principal{
			Customer: &dbread.Customer{ID: customer, DisplayName: "Ada"},
			Project:  &dbread.Project{ID: project},
		}, nil
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &harness{pg: pg, project: project, client: annotationsv1connect.NewAnnotationsServiceClient(server.Client(), server.URL)}
}

func TestCreateUsesTheCaller(t *testing.T) {
	h := newHarness(t)
	res, err := h.client.Create(t.Context(), connect.NewRequest(annotationsv1.CreateRequest_builder{
		Text:      proto.String("Launch"),
		StartTime: timestamppb.New(time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)),
	}.Build()))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	a := res.Msg.GetAnnotation()
	if a.GetAuthorDisplayName() != "Ada" || a.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON {
		t.Errorf("Create = author %q, origin %v; want Ada, ORIGIN_PERSON", a.GetAuthorDisplayName(), a.GetOrigin())
	}
}

func TestRoundTrip(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	list := func(pageSize int32, token string) *annotationsv1.ListResponse {
		t.Helper()
		res, err := h.client.List(ctx, connect.NewRequest(annotationsv1.ListRequest_builder{
			StartTime: timestamppb.New(t0.Add(-time.Hour)),
			EndTime:   timestamppb.New(t0.Add(24 * time.Hour)),
			PageSize:  proto.Int32(pageSize),
			PageToken: proto.String(token),
		}.Build()))
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		return res.Msg
	}
	create := func(text string, at time.Time) string {
		t.Helper()
		res, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
			Text: proto.String(text), StartTime: timestamppb.New(at),
		}.Build()))
		if err != nil {
			t.Fatalf("Create %q: %v", text, err)
		}
		return res.Msg.GetAnnotation().GetId()
	}
	first := create("Launch", t0)
	second := create("Sale", t0.Add(time.Hour))

	page := list(1, "")
	if len(page.GetAnnotations()) != 1 || page.GetAnnotations()[0].GetId() != first || page.GetNextPageToken() == "" {
		t.Fatalf("first page = %v, token %q; want the first note and a token", page.GetAnnotations(), page.GetNextPageToken())
	}
	page = list(1, page.GetNextPageToken())
	if len(page.GetAnnotations()) != 1 || page.GetAnnotations()[0].GetId() != second || page.GetNextPageToken() != "" {
		t.Fatalf("second page = %v, token %q; want the second note and no token", page.GetAnnotations(), page.GetNextPageToken())
	}

	later := t0.Add(2 * time.Hour)
	res, err := h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id: proto.String(first), Text: proto.String("Launch day"), StartTime: timestamppb.New(later),
	}.Build()))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if a := res.Msg.GetAnnotation(); a.GetText() != "Launch day" || !a.GetStartTime().AsTime().Equal(later) {
		t.Errorf("Update = %q at %v, want Launch day at %v", a.GetText(), a.GetStartTime().AsTime(), later)
	}

	if _, err := h.client.Delete(ctx, connect.NewRequest(annotationsv1.DeleteRequest_builder{Id: proto.String(second)}.Build())); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if notes := list(0, "").GetAnnotations(); len(notes) != 1 || notes[0].GetId() != first {
		t.Errorf("after Delete, List = %v, want only the first note", notes)
	}

	burst, _, err := coreannotations.NewService(h.pg).CreateBurstNote(ctx, h.project, "k", "Likely automated",
		coreannotations.Span{Start: t0, End: t0.Add(time.Minute)}, t0, coreannotations.Live{}, annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build())
	if err != nil {
		t.Fatalf("CreateBurstNote: %v", err)
	}
	_, err = h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id: proto.String(burst), Text: proto.String("Edited"), StartTime: timestamppb.New(t0),
	}.Build()))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Update of a burst note = %v, want FailedPrecondition", err)
	}
	_, err = h.client.Delete(ctx, connect.NewRequest(annotationsv1.DeleteRequest_builder{Id: proto.String(xid.New().String())}.Build()))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Delete of an unknown id = %v, want NotFound", err)
	}
}

// reasonOf is the ErrorInfo reason a Connect error carries to the client.
func reasonOf(err error) string {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return ""
	}
	for _, d := range ce.Details() {
		if v, err := d.Value(); err == nil {
			if info, ok := v.(*errdetails.ErrorInfo); ok {
				return info.GetReason()
			}
		}
	}
	return ""
}

func TestCreateRefusesUnsupportedEmoji(t *testing.T) {
	h := newHarness(t)
	_, err := h.client.Create(t.Context(), connect.NewRequest(annotationsv1.CreateRequest_builder{
		Text:      proto.String("Launch"),
		StartTime: timestamppb.New(time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)),
		// A dog joined to a rocket, which Twemoji doesn't draw.
		Emoji: proto.String(string([]rune{0x1F436, 0x200D, 0x1F680})),
	}.Build()))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || reasonOf(err) != string(apperr.ReasonAnnotationEmojiUnsupported) {
		t.Errorf("Create with an unsupported emoji = %v, reason %q; want InvalidArgument, %s", err, reasonOf(err), apperr.ReasonAnnotationEmojiUnsupported)
	}
}

// TestUpdateFields pins which fields an Update replaces: with no update_mask,
// the ones the request sets, so a client that predates a field never clears
// it; with a mask, exactly the ones it names (AIP-134).
func TestUpdateFields(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	rocket, fire := string(rune(0x1F680)), string(rune(0x1F525))
	link := "https://example.com/releases/1"
	mask := func(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
	// filed creates "Launch" at t0, with a rocket, in Release, linked.
	filed := func(t *testing.T) *annotationsv1.Annotation {
		t.Helper()
		res, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
			Text: proto.String("Launch"), StartTime: timestamppb.New(t0),
			Emoji: proto.String(rocket), Category: commonannotationsv1.Category_CATEGORY_RELEASE.Enum(), Uri: proto.String(link),
		}.Build()))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return res.Msg.GetAnnotation()
	}
	update := func(t *testing.T, b annotationsv1.UpdateRequest_builder) *annotationsv1.Annotation {
		t.Helper()
		res, err := h.client.Update(ctx, connect.NewRequest(b.Build()))
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		return res.Msg.GetAnnotation()
	}
	// at is how a note's start time is compared: as text, so a mismatch reads.
	at := func(t time.Time) string { return t.Format(time.RFC3339Nano) }
	type note struct {
		text     string
		start    string
		emoji    string
		category commonannotationsv1.Category
		uri      string
	}
	check := func(t *testing.T, a *annotationsv1.Annotation, want note) {
		t.Helper()
		got := note{a.GetText(), at(a.GetStartTime().AsTime()), a.GetEmoji(), a.GetCategory(), a.GetUri()}
		if got != want {
			t.Errorf("note = %+v, want %+v", got, want)
		}
	}
	release := commonannotationsv1.Category_CATEGORY_RELEASE

	t.Run("no mask, only text and start time", func(t *testing.T) {
		a := filed(t)
		later := t0.Add(time.Hour)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), Text: proto.String("Launch day"), StartTime: timestamppb.New(later),
		}), note{"Launch day", at(later), rocket, release, link})
	})
	t.Run("no mask, an empty link set", func(t *testing.T) {
		a := filed(t)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), Text: proto.String("Launch"), StartTime: timestamppb.New(t0), Uri: proto.String(""),
		}), note{"Launch", at(t0), rocket, release, ""})
	})
	t.Run("a mask of uri, uri unset", func(t *testing.T) {
		a := filed(t)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), UpdateMask: mask("uri"),
		}), note{"Launch", at(t0), rocket, release, ""})
	})
	t.Run("a mask of emoji, with stale text", func(t *testing.T) {
		a := filed(t)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), Text: proto.String("Stale"), StartTime: timestamppb.New(t0.Add(time.Hour)),
			Emoji: proto.String(fire), UpdateMask: mask("emoji"),
		}), note{"Launch", at(t0), fire, release, link})
	})
	t.Run("a mask of *", func(t *testing.T) {
		a := filed(t)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), Text: proto.String("Relaunch"), StartTime: timestamppb.New(t0), UpdateMask: mask("*"),
		}), note{"Relaunch", at(t0), "", commonannotationsv1.Category_CATEGORY_UNSPECIFIED, ""})
	})
	t.Run("an empty mask", func(t *testing.T) {
		a := filed(t)
		got := update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), Text: proto.String("Ignored"), UpdateMask: mask(),
		})
		if !proto.Equal(got, a) {
			t.Errorf("Update with an empty mask = %v, want the note unchanged, update time included: %v", got, a)
		}
	})
	t.Run("a mask of origin", func(t *testing.T) {
		a := filed(t)
		_, err := h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
			Id: proto.String(a.GetId()), Text: proto.String("Launch"), StartTime: timestamppb.New(t0), UpdateMask: mask("origin"),
		}.Build()))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Update masking origin = %v, want InvalidArgument", err)
		}
	})
}

// TestUpdateRanges pins a range through the wire: an Update from a client that
// predates ranges keeps one, a mask naming end_time alone changes only the end,
// and a change the stored note makes invalid answers InvalidArgument.
func TestUpdateRanges(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	mask := func(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
	// campaign creates "Campaign week", from t0 for a week.
	campaign := func(t *testing.T) string {
		t.Helper()
		res, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
			Text: proto.String("Campaign week"), StartTime: timestamppb.New(t0), EndTime: timestamppb.New(t0.Add(week)),
		}.Build()))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return res.Msg.GetAnnotation().GetId()
	}
	update := func(t *testing.T, b annotationsv1.UpdateRequest_builder) *annotationsv1.Annotation {
		t.Helper()
		res, err := h.client.Update(ctx, connect.NewRequest(b.Build()))
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		return res.Msg.GetAnnotation()
	}
	// extent is a note's start, end ("" for none) and ongoing flag, compared as text so a mismatch reads.
	type extent struct {
		start, end string
		ongoing    bool
	}
	at := func(t time.Time) string { return t.Format(time.RFC3339Nano) }
	check := func(t *testing.T, a *annotationsv1.Annotation, want extent) {
		t.Helper()
		got := extent{start: at(a.GetStartTime().AsTime()), ongoing: a.GetOngoing()}
		if a.HasEndTime() {
			got.end = at(a.GetEndTime().AsTime())
		}
		if got != want {
			t.Errorf("note's extent = %+v, want %+v", got, want)
		}
	}

	t.Run("no mask, only id, text and start time", func(t *testing.T) {
		id := campaign(t)
		later := t0.Add(time.Hour)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(id), Text: proto.String("Campaign"), StartTime: timestamppb.New(later),
		}), extent{at(later), at(t0.Add(week)), false})
	})
	t.Run("a mask of end_time, end_time unset", func(t *testing.T) {
		id := campaign(t)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(id), UpdateMask: mask("end_time"),
		}), extent{at(t0), "", false})
	})
	t.Run("a mask of end_time, with no start time", func(t *testing.T) {
		id := campaign(t)
		check(t, update(t, annotationsv1.UpdateRequest_builder{
			Id: proto.String(id), EndTime: timestamppb.New(t0.Add(2 * week)), UpdateMask: mask("end_time"),
		}), extent{at(t0), at(t0.Add(2 * week)), false})
	})
	t.Run("ongoing on a note that keeps its end", func(t *testing.T) {
		id := campaign(t)
		_, err := h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
			Id: proto.String(id), Ongoing: proto.Bool(true), UpdateMask: mask("ongoing"),
		}.Build()))
		if connect.CodeOf(err) != connect.CodeInvalidArgument || reasonOf(err) != string(apperr.ReasonAnnotationRangeInvalid) {
			t.Errorf("Update to ongoing, keeping the end = %v, reason %q; want InvalidArgument, %s",
				err, reasonOf(err), apperr.ReasonAnnotationRangeInvalid)
		}
	})

	// Past 400 days, the database decides: ending an ongoing note may run longer, and so may an update that leaves
	// both ends as stored. Only a range someone types is held to them.
	long := t0.Add(-401 * 24 * time.Hour)
	ongoingSince := func(t *testing.T) string {
		t.Helper()
		res, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
			Text: proto.String("Pricing test"), StartTime: timestamppb.New(long), Ongoing: proto.Bool(true),
		}.Build()))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return res.Msg.GetAnnotation().GetId()
	}
	for _, c := range []struct {
		name string
		mask *fieldmaskpb.FieldMask
	}{{"no mask", nil}, {"a mask of *", mask("*")}} {
		t.Run(c.name+", ending a note ongoing for over 400 days", func(t *testing.T) {
			id := ongoingSince(t)
			check(t, update(t, annotationsv1.UpdateRequest_builder{
				Id: proto.String(id), Text: proto.String("Pricing test"), StartTime: timestamppb.New(long),
				EndTime: timestamppb.New(t0), Ongoing: proto.Bool(false), UpdateMask: c.mask,
			}), extent{at(long), at(t0), false})

			// Then new text, with the ends as they were.
			check(t, update(t, annotationsv1.UpdateRequest_builder{
				Id: proto.String(id), Text: proto.String("Pricing test, done"), StartTime: timestamppb.New(long),
				EndTime: timestamppb.New(t0), UpdateMask: c.mask,
			}), extent{at(long), at(t0), false})
		})
	}
	t.Run("no mask, a range typed over 400 days long", func(t *testing.T) {
		id := campaign(t)
		_, err := h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
			Id: proto.String(id), Text: proto.String("Campaign week"), StartTime: timestamppb.New(long),
			EndTime: timestamppb.New(t0),
		}.Build()))
		if connect.CodeOf(err) != connect.CodeInvalidArgument || reasonOf(err) != string(apperr.ReasonAnnotationRangeInvalid) {
			t.Errorf("Update to a range of 401 days = %v, reason %q; want InvalidArgument, %s",
				err, reasonOf(err), apperr.ReasonAnnotationRangeInvalid)
		}
	})
}

func TestUpdateChartQuery(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	views := func(path string) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build()},
			FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
				Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
					Property: proto.String("$pathname"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String(path),
				}.Build()},
			}.Build()},
		}.Build()
	}
	for _, c := range []struct {
		name string
		req  annotationsv1.UpdateRequest_builder // without its id
		want *insightsv1.InsightQuerySpec        // nil for none
	}{
		{"no mask, only text and start time", annotationsv1.UpdateRequest_builder{
			Text: proto.String("Pricing"), StartTime: timestamppb.New(t0),
		}, views("/pricing")},
		{"no mask, a chart query", annotationsv1.UpdateRequest_builder{
			Text: proto.String("Pricing"), StartTime: timestamppb.New(t0), ChartQuery: views("/docs"),
		}, views("/docs")},
		{"a mask of chart_query, chart_query unset", annotationsv1.UpdateRequest_builder{
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"chart_query"}},
		}, nil},
		{"a mask of *", annotationsv1.UpdateRequest_builder{
			Text: proto.String("Pricing"), StartTime: timestamppb.New(t0), UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"*"}},
		}, nil},
	} {
		created, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
			Text: proto.String("Pricing page"), StartTime: timestamppb.New(t0), ChartQuery: views("/pricing"),
		}.Build()))
		if err != nil {
			t.Fatalf("%s: Create: %v", c.name, err)
		}
		if got := created.Msg.GetAnnotation().GetChartQuery(); !proto.Equal(got, views("/pricing")) {
			t.Errorf("%s: Create's chart_query = %v, want the one sent", c.name, got)
		}
		req := c.req
		req.Id = proto.String(created.Msg.GetAnnotation().GetId())
		res, err := h.client.Update(ctx, connect.NewRequest(req.Build()))
		if err != nil {
			t.Fatalf("%s: Update: %v", c.name, err)
		}
		if a := res.Msg.GetAnnotation(); a.HasChartQuery() != (c.want != nil) || !proto.Equal(a.GetChartQuery(), c.want) {
			t.Errorf("%s: chart_query = %v, want %v", c.name, a.GetChartQuery(), c.want)
		}
	}
}

// A chart query over the size limit is refused, on Create and on an Update that
// replaces one, and nothing of it is saved.
func TestChartQueryOverTheSizeLimit(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	refused := func(call string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeInvalidArgument || reasonOf(err) != string(apperr.ReasonAnnotationChartQueryInvalid) {
			t.Errorf("%s = %v, reason %q; want InvalidArgument, %s", call, err, reasonOf(err), apperr.ReasonAnnotationChartQueryInvalid)
		}
	}

	_, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
		Text: proto.String("Launch"), StartTime: timestamppb.New(t0), ChartQuery: insightstest.OverMaxSize(),
	}.Build()))
	refused("Create", err)

	created, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
		Text: proto.String("Launch"), StartTime: timestamppb.New(t0),
	}.Build()))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, err = h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id:         proto.String(created.Msg.GetAnnotation().GetId()),
		Text:       proto.String("Launch"),
		StartTime:  timestamppb.New(t0),
		ChartQuery: insightstest.OverMaxSize(),
	}.Build()))
	refused("Update", err)

	res, err := h.client.List(ctx, connect.NewRequest(annotationsv1.ListRequest_builder{
		StartTime: timestamppb.New(t0.Add(-time.Hour)),
		EndTime:   timestamppb.New(t0.Add(time.Hour)),
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if notes := res.Msg.GetAnnotations(); len(notes) != 1 || notes[0].HasChartQuery() {
		t.Errorf("List = %v, want one note, without a chart query", notes)
	}
}

func TestStaleEtag(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	created, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
		Text: proto.String("Launch"), StartTime: timestamppb.New(time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)),
	}.Build()))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	read := created.Msg.GetAnnotation()
	if _, err := h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id: proto.String(read.GetId()), Etag: proto.String(read.GetEtag()), Text: proto.String("A"),
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"text"}},
	}.Build())); err != nil {
		t.Fatalf("Update with the etag read: %v", err)
	}
	stale := func(name string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeAborted || reasonOf(err) != string(apperr.ReasonAnnotationChanged) {
			t.Errorf("%s with a stale etag = %v, reason %q; want Aborted, %s", name, err, reasonOf(err), apperr.ReasonAnnotationChanged)
		}
	}
	_, err = h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id: proto.String(read.GetId()), Etag: proto.String(read.GetEtag()), Text: proto.String("B"),
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"text"}},
	}.Build()))
	stale("Update", err)
	_, err = h.client.Delete(ctx, connect.NewRequest(annotationsv1.DeleteRequest_builder{
		Id: proto.String(read.GetId()), Etag: proto.String(read.GetEtag()),
	}.Build()))
	stale("Delete", err)
}
