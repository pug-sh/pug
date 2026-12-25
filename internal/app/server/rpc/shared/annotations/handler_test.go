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
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1/sharedannotationsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// harness is a project of Ada's, and another in the same org.
type harness struct {
	pg       *pgxpool.Pool
	core     *coreannotations.Service
	project  string
	other    string
	customer string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	h := &harness{
		pg:       pg,
		core:     coreannotations.NewService(pg),
		project:  xid.New().String(),
		other:    xid.New().String(),
		customer: xid.New().String(),
	}
	org := xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{h.project, org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'other')", []any{h.other, org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{h.customer}},
	} {
		if _, err := pg.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	return h
}

// client serves the API over HTTP to Ada on her project: through the app at clientHost, or from the dashboard when it
// is empty.
func (h *harness) client(t *testing.T, clientHost string) sharedannotationsv1connect.AnnotationsServiceClient {
	t.Helper()
	principal := &rpc.Principal{
		AuthType: rpc.AuthTypeJWT,
		Customer: &dbread.Customer{ID: h.customer, DisplayName: "Ada"},
		Project:  &dbread.Project{ID: h.project},
	}
	if clientHost != "" {
		principal.AuthType, principal.GrantID, principal.ClientHost = rpc.AuthTypeMCPToken, "grant-1", clientHost
	}
	path, handler := sharedannotationsv1connect.NewAnnotationsServiceHandler(
		NewServer(h.core),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) { return principal, nil })
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return sharedannotationsv1connect.NewAnnotationsServiceClient(server.Client(), server.URL)
}

var t0 = time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)

// texts lists [t0, t0+span) and returns the notes' texts and the next page's token.
func texts(t *testing.T, client sharedannotationsv1connect.AnnotationsServiceClient, span time.Duration, pageSize int32, token string) ([]string, string) {
	t.Helper()
	b := sharedannotationsv1.ListRequest_builder{
		StartTime: timestamppb.New(t0),
		EndTime:   timestamppb.New(t0.Add(span)),
		PageToken: proto.String(token),
	}
	if pageSize != 0 {
		b.PageSize = proto.Int32(pageSize)
	}
	resp, err := client.List(t.Context(), connect.NewRequest(b.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var out []string
	for _, n := range resp.Msg.GetAnnotations() {
		out = append(out, n.GetText())
	}
	return out, resp.Msg.GetNextPageToken()
}

func TestListPages(t *testing.T) {
	h := newHarness(t)
	client := h.client(t, "")
	for i := range 51 {
		note := coreannotations.PersonNote{Text: fmt.Sprintf("Note %d", i), Start: t0.Add(time.Duration(i) * time.Minute)}
		if _, err := h.core.Create(t.Context(), h.project, h.customer, note); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}

	first, token := texts(t, client, 2*time.Minute, 1, "")
	if len(first) != 1 || first[0] != "Note 0" || token == "" {
		t.Fatalf("first page of one = %q and token %q, want Note 0 and a token", first, token)
	}
	second, token := texts(t, client, 2*time.Minute, 1, token)
	if len(second) != 1 || second[0] != "Note 1" || token != "" {
		t.Errorf("last page of one = %q and token %q, want Note 1 and no token", second, token)
	}

	page, token := texts(t, client, time.Hour, 0, "")
	if len(page) != 50 || token == "" {
		t.Errorf("a page with no page_size holds %d of 51 notes and token %q, want 50 and a token", len(page), token)
	}
}

const (
	assistant   = "assistant.example.com"
	rocket      = string(rune(0x1F680))
	releaseLink = "https://example.com/releases/1"
)

// list returns the project's notes from an hour before t0 to a day after it.
func list(t *testing.T, client sharedannotationsv1connect.AnnotationsServiceClient) []*sharedannotationsv1.Annotation {
	t.Helper()
	resp, err := client.List(t.Context(), connect.NewRequest(sharedannotationsv1.ListRequest_builder{
		StartTime: timestamppb.New(t0.Add(-time.Hour)), EndTime: timestamppb.New(t0.Add(24 * time.Hour)),
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return resp.Msg.GetAnnotations()
}

// wantListed checks the project's one note.
func wantListed(t *testing.T, client sharedannotationsv1connect.AnnotationsServiceClient, want *sharedannotationsv1.Annotation) {
	t.Helper()
	if got := list(t, client); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("List = %v, want %v", got, want)
	}
}

func create(t *testing.T, client sharedannotationsv1connect.AnnotationsServiceClient, note sharedannotationsv1.CreateRequest_builder) *sharedannotationsv1.Annotation {
	t.Helper()
	resp, err := client.Create(t.Context(), connect.NewRequest(note.Build()))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return resp.Msg.GetAnnotation()
}

// update changes the note with id at etag as change says.
func update(t *testing.T, client sharedannotationsv1connect.AnnotationsServiceClient, note *sharedannotationsv1.Annotation, change sharedannotationsv1.UpdateRequest_builder) *sharedannotationsv1.Annotation {
	t.Helper()
	change.Id, change.Etag = proto.String(note.GetId()), proto.String(note.GetEtag())
	resp, err := client.Update(t.Context(), connect.NewRequest(change.Build()))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	return resp.Msg.GetAnnotation()
}

// launch is a note with every field a range can have.
func launch() sharedannotationsv1.CreateRequest_builder {
	return sharedannotationsv1.CreateRequest_builder{
		Text: proto.String("Launch week"), StartTime: timestamppb.New(t0), EndTime: timestamppb.New(t0.Add(2 * time.Hour)),
		Category: commonannotationsv1.Category_CATEGORY_RELEASE.Enum(), Emoji: proto.String(rocket), Uri: proto.String(releaseLink),
	}
}

// pugNote writes a note as pug's burst pass does, and returns its id.
func (h *harness) pugNote(t *testing.T) string {
	t.Helper()
	span := coreannotations.Span{Start: t0, End: t0.Add(5 * time.Minute)}
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build()
	id, _, err := h.core.CreateBurstNote(t.Context(), h.project, "setup", "visitor-sent", span, span.Start, coreannotations.Live{}, d)
	if err != nil {
		t.Fatalf("CreateBurstNote: %v", err)
	}
	return id
}

// A note an app adds is its person's, and says which app added it.
func TestCreateThenList(t *testing.T) {
	for _, c := range []struct{ name, clientHost string }{
		{"over a connection", assistant},
		{"from a dashboard session", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := newHarness(t).client(t, c.clientHost)
			got := create(t, client, launch())
			if got.GetId() == "" || got.GetEtag() == "" {
				t.Errorf("Create returned id %q and etag %q, want both", got.GetId(), got.GetEtag())
			}
			want := sharedannotationsv1.Annotation_builder{
				Id: proto.String(got.GetId()), Text: proto.String("Launch week"),
				StartTime: timestamppb.New(t0), EndTime: timestamppb.New(t0.Add(2 * time.Hour)),
				Category: commonannotationsv1.Category_CATEGORY_RELEASE.Enum(), Emoji: proto.String(rocket), Uri: proto.String(releaseLink),
				AuthorDisplayName: proto.String("Ada"), Etag: proto.String(got.GetEtag()),
			}.Build()
			if c.clientHost != "" {
				want.SetClientHost(c.clientHost)
			}
			if !proto.Equal(got, want) {
				t.Errorf("Create = %v, want %v", got, want)
			}
			wantListed(t, client, want)
		})
	}
}

func TestUpdateReplacesOnlyWhatIsSent(t *testing.T) {
	client := newHarness(t).client(t, assistant)
	want := create(t, client, launch())

	got := update(t, client, want, sharedannotationsv1.UpdateRequest_builder{Text: proto.String("Launch week, extended")})
	want.SetText("Launch week, extended")
	want.SetEtag(got.GetEtag())
	if !proto.Equal(got, want) {
		t.Errorf("after sending text alone, note = %v, want %v", got, want)
	}

	got = update(t, client, got, sharedannotationsv1.UpdateRequest_builder{Emoji: proto.String("")})
	want.ClearEmoji()
	want.SetEtag(got.GetEtag())
	if !proto.Equal(got, want) {
		t.Errorf("after sending an empty emoji alone, note = %v, want %v", got, want)
	}
	wantListed(t, client, want)
}

// Whether something is over is one question, so an assistant answers it with one field.
func TestUpdateEndsAnOngoingNote(t *testing.T) {
	client := newHarness(t).client(t, assistant)
	outage := create(t, client, sharedannotationsv1.CreateRequest_builder{
		Text: proto.String("Outage"), StartTime: timestamppb.New(t0), Ongoing: proto.Bool(true),
	})
	end := timestamppb.New(t0.Add(90 * time.Minute))

	over := update(t, client, outage, sharedannotationsv1.UpdateRequest_builder{EndTime: end})
	if over.GetOngoing() || !proto.Equal(over.GetEndTime(), end) {
		t.Errorf("after sending end_time alone, ongoing = %t and end_time = %v, want it over at %v", over.GetOngoing(), over.GetEndTime(), end)
	}
	again := update(t, client, over, sharedannotationsv1.UpdateRequest_builder{Ongoing: proto.Bool(true)})
	if !again.GetOngoing() || again.HasEndTime() {
		t.Errorf("after sending ongoing alone, ongoing = %t and end_time = %v, want it ongoing with no end", again.GetOngoing(), again.GetEndTime())
	}
}

func TestDelete(t *testing.T) {
	h := newHarness(t)
	client := h.client(t, assistant)
	create(t, client, launch())
	h.pugNote(t)
	notes := list(t, client)
	if len(notes) != 2 {
		t.Fatalf("List = %v, want a person's note and one Pug wrote", notes)
	}
	for _, n := range notes {
		if _, err := client.Delete(t.Context(), connect.NewRequest(sharedannotationsv1.DeleteRequest_builder{
			Id: proto.String(n.GetId()), Etag: proto.String(n.GetEtag()),
		}.Build())); err != nil {
			t.Errorf("Delete %q: %v", n.GetText(), err)
		}
	}
	if left := list(t, client); len(left) != 0 {
		t.Errorf("List after deleting both = %v, want none", left)
	}
}

// refusal is the reason and the message a refused call reaches the client with.
func refusal(t *testing.T, err error) (reason, message string) {
	t.Helper()
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("err = %v, want a refusal", err)
	}
	for _, d := range ce.Details() {
		if v, err := d.Value(); err == nil {
			if info, ok := v.(*errdetails.ErrorInfo); ok {
				reason = info.GetReason()
			}
		}
	}
	return reason, ce.Message()
}

// An assistant reads a refusal and decides what to do from it, so each says what would work. None changes a note.
func TestRefusals(t *testing.T) {
	const (
		changed  = "The note changed since you read it. Read it again with list_annotations, then decide."
		notFound = "This project has no such note."
	)
	h := newHarness(t)
	client := h.client(t, assistant)
	stale := create(t, client, launch())
	update(t, client, stale, sharedannotationsv1.UpdateRequest_builder{Text: proto.String("Launch week, extended")})
	elsewhere, err := h.core.Create(t.Context(), h.other, h.customer, coreannotations.PersonNote{Text: "Elsewhere", Start: t0})
	if err != nil {
		t.Fatalf("Create in the other project: %v", err)
	}
	h.pugNote(t)
	var pug, current *sharedannotationsv1.Annotation
	before := list(t, client)
	for _, n := range before {
		if n.GetAutomatic() {
			pug = n
		} else {
			current = n
		}
	}

	create := func(r sharedannotationsv1.CreateRequest_builder) func() error {
		return func() error { _, err := client.Create(t.Context(), connect.NewRequest(r.Build())); return err }
	}
	update := func(id, etag string, r sharedannotationsv1.UpdateRequest_builder) func() error {
		r.Id, r.Etag = proto.String(id), proto.String(etag)
		return func() error { _, err := client.Update(t.Context(), connect.NewRequest(r.Build())); return err }
	}
	remove := func(id, etag string) func() error {
		r := sharedannotationsv1.DeleteRequest_builder{Id: proto.String(id), Etag: proto.String(etag)}.Build()
		return func() error { _, err := client.Delete(t.Context(), connect.NewRequest(r)); return err }
	}
	text := sharedannotationsv1.UpdateRequest_builder{Text: proto.String("Mine now")}
	for _, c := range []struct {
		name    string
		call    func() error
		reason  apperr.Reason
		message string
	}{
		{
			"adding with an emoji Pug can't draw",
			create(sharedannotationsv1.CreateRequest_builder{Text: proto.String("Launch"), StartTime: timestamppb.New(t0), Emoji: proto.String(":rocket:")}),
			apperr.ReasonAnnotationEmojiUnsupported, "Pug can't draw that emoji. Send one emoji character, or leave emoji out.",
		},
		{
			"changing a note Pug wrote", update(pug.GetId(), pug.GetEtag(), text),
			apperr.ReasonAnnotationNotEditable, "Pug wrote this note, so it can't be changed. It can be deleted.",
		},
		{"changing a note that changed since", update(stale.GetId(), stale.GetEtag(), text), apperr.ReasonAnnotationChanged, changed},
		{"deleting a note that changed since", remove(stale.GetId(), stale.GetEtag()), apperr.ReasonAnnotationChanged, changed},
		{"changing another project's note", update(elsewhere.GetId(), elsewhere.GetEtag(), text), apperr.ReasonAnnotationNotFound, notFound},
		{"deleting another project's note", remove(elsewhere.GetId(), elsewhere.GetEtag()), apperr.ReasonAnnotationNotFound, notFound},
		{
			"ending a note before it started",
			update(current.GetId(), current.GetEtag(), sharedannotationsv1.UpdateRequest_builder{EndTime: timestamppb.New(t0.Add(-time.Hour))}),
			apperr.ReasonAnnotationRangeInvalid,
			"A note ends 1 minute to 400 days after it starts, and with this change it wouldn't. Send a start_time and an end_time that fit.",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			reason, message := refusal(t, c.call())
			if reason != string(c.reason) || message != c.message {
				t.Errorf("refused with %s %q, want %s %q", reason, message, c.reason, c.message)
			}
		})
	}
	after := list(t, client)
	if len(after) != len(before) {
		t.Fatalf("List after the refusals = %v, want %v", after, before)
	}
	for i := range before {
		if !proto.Equal(after[i], before[i]) {
			t.Errorf("after the refusals, note = %v, want %v", after[i], before[i])
		}
	}
}
