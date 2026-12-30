package customers

import (
	"regexp"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestOptOutAndIn(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	ctx := t.Context()
	id := xid.New().String()
	if _, err := dbwrite.New(pg.PgW).CreateCustomer(ctx, dbwrite.CreateCustomerParams{ID: id, Email: "Ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	cli, err := New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Close)
	// Each step runs a command, and checks what it says and which actor is stored afterwards.
	step := func(email, actor, wantOut, wantErr, wantActor string) string {
		t.Helper()
		var out strings.Builder
		if actor == "opt-in" {
			err = cli.OptIn(ctx, &out, email)
		} else {
			err = cli.OptOut(ctx, &out, email, actor)
		}
		switch {
		case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
			t.Errorf("%s, %q: the error is %v, want %q", email, actor, err, wantErr)
		case wantErr == "" && (err != nil || !regexp.MustCompile(wantOut).MatchString(out.String())):
			t.Errorf("%s, %q: it says %q, %v; want %q", email, actor, out.String(), err, wantOut)
		}
		var stored string
		if err := pg.PgW.QueryRow(ctx, "select coalesce(analytics_opt_out_actor, '') from customers where id = $1", id).Scan(&stored); err != nil || stored != wantActor {
			t.Errorf("%s, %q: the stored actor is %q, %v; want %q", email, actor, stored, err, wantActor)
		}
		return out.String()
	}

	step("ada@example.com", " ", "", "--actor must not be blank", "")
	step("bo@example.com", "ops/1", "", "no account has this email", "")
	step("ada@example.com", "opt-in", `^Ada@example\.com hadn't opted out`, "", "")
	said := step("ada@example.com", "ops/1", `^Ada@example\.com opted out\..* nor does a dashboard that knows analytics_opted_out`, "", "ops/1")
	step("ada@example.com", "ops/2", `^Ada@example\.com opted out already, on 20\d\d-\d\d-\d\d \d\d:\d\d UTC \(ops/1\)\.`, "", "ops/1")
	step("ada@example.com", "opt-in", `^Ada@example\.com is in again\. Only what happens from now on is sent\.`, "", "")

	// The call it prints has to work as it stands, but for the key.
	call := regexp.MustCompile(`"\$PUG_API_BASE_URL/shared\.profiles\.v1\.ProfilesService/DeleteDataSubject"(?s:.*) -d '(.*)'\n`).FindStringSubmatch(said)
	if call == nil {
		t.Fatalf("no call that erases what was sent before in %q", said)
	}
	var req profilesv1.DeleteDataSubjectRequest
	if err := protojson.Unmarshal([]byte(call[1]), &req); err != nil || protovalidate.Validate(&req) != nil || req.GetExternalId() != id {
		t.Errorf("the call sends %s, %v; want the customer's id %s", call[1], err, id)
	}
}
