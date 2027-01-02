package ideas

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	sharedideasv1 "github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// notebook lists its ideas, or fails with err, and keeps the projects that it was asked about.
type notebook struct {
	ideas []*ideasv1.Idea
	err   error
	asked []string
}

func (n *notebook) ListWithoutTries(_ context.Context, projectID string) ([]*ideasv1.Idea, error) {
	n.asked = append(n.asked, projectID)
	return n.ideas, n.err
}

func list(ctx context.Context, n *notebook) ([]*sharedideasv1.Idea, error) {
	resp, err := (&Server{service: n}).List(ctx, connect.NewRequest(&sharedideasv1.ListRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetIdeas(), nil
}

func inShop(t *testing.T) context.Context {
	return authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "p_shop"}})
}

func TestListNeedsAProject(t *testing.T) {
	n := &notebook{}
	_, err := list(t.Context(), n)
	if appErr, ok := errors.AsType[*apperr.Error](err); !ok || appErr.Code() != connect.CodeUnauthenticated {
		t.Errorf("err = %v, want Unauthenticated", err)
	}
	if len(n.asked) != 0 {
		t.Errorf("read the ideas of %v, want none", n.asked)
	}
}

// An idea whose last test was too early for anybody to count stays one until a later test, however long ago that was.
func TestList(t *testing.T) {
	tested := func(id string, on *timestamppb.Timestamp) *ideasv1.Idea {
		return ideasv1.Idea_builder{Id: &id, Outcome: comesBack(), Test: ideasv1.IdeaTest_builder{
			TestTime: on, Verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(), CountingStartTime: timestamppb.New(time.Now().AddDate(0, 0, -60)),
		}.Build()}.Build()
	}
	n := &notebook{ideas: []*ideasv1.Idea{
		tested("early", timestamppb.New(time.Now().AddDate(0, 0, -50))), tested("late", timestamppb.New(time.Now().AddDate(0, 0, -40))),
		ideasv1.Idea_builder{Id: proto.String("untested")}.Build(),
	}}
	ideas, err := list(inShop(t), n)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !slices.Equal(n.asked, []string{"p_shop"}) {
		t.Errorf("read the ideas of %v, want those of the caller's project", n.asked)
	}
	var got []string
	for _, idea := range ideas {
		got = append(got, idea.GetId()+" "+idea.GetTest().GetVerdict().String())
	}
	if want := []string{
		"early VERDICT_NOT_TESTABLE_YET", "late VERDICT_NEEDS_MORE_PEOPLE", "untested VERDICT_UNSPECIFIED",
	}; !slices.Equal(got, want) {
		t.Errorf("ideas = %q, want %q", got, want)
	}
}

func TestListHidesWhyItFailed(t *testing.T) {
	_, err := list(inShop(t), &notebook{err: errors.New("dial tcp 10.1.2.3:5432: connection refused")})
	if connect.CodeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "try again in a moment") {
		t.Errorf("err = %v, want Internal, and what to do", err)
	}
	if err != nil && strings.Contains(err.Error(), "10.1.2.3") {
		t.Errorf("err = %v, want no word of the database", err)
	}
}
