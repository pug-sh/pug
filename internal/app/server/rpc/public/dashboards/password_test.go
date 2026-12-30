package dashboards

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
)

// lockedBoard is a shared dashboard whose link has the password "a password".
type lockedBoard struct {
	srv                       *Server
	svc                       *coredashboards.Service
	projectID, id, shareToken string
}

func newLockedBoard(t *testing.T) lockedBoard {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	b := lockedBoard{}
	b.srv, b.svc, b.projectID = newPublicIntegrationServer(t)
	b.id, b.shareToken = seedSharedMarkdownDashboard(t, t.Context(), b.svc, b.projectID)
	b.setPassword(t, "a password")
	return b
}

func (b lockedBoard) setPassword(t *testing.T, password string) {
	t.Helper()
	if _, err := b.svc.UpdateDashboard(t.Context(), b.projectID, b.id, coredashboards.UpdateDashboardInput{DisplayName: "Shared", SharePassword: &password}); err != nil {
		t.Fatal(err)
	}
}

func (b lockedBoard) query(ctx context.Context, viewerToken string) (*publicdashboardsv1.SharedDashboardsServiceQueryResponse, error) {
	resp, err := b.srv.Query(ctx, connect.NewRequest(publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{
		ShareId: &b.shareToken, ViewerToken: &viewerToken,
	}.Build()))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (b lockedBoard) unlock(ctx context.Context, password, address string) (*publicdashboardsv1.SharedDashboardsServiceUnlockResponse, error) {
	req := connect.NewRequest(publicdashboardsv1.SharedDashboardsServiceUnlockRequest_builder{ShareId: &b.shareToken, Password: &password}.Build())
	req.Header().Set("CF-Connecting-IP", address)
	resp, err := b.srv.Unlock(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// refused fails unless a stranger was kept out and learned nothing of the link, or whose it is.
func (b lockedBoard) refused(t *testing.T, what string, err error, code connect.Code, reason apperr.Reason) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: let in, want %s", what, reason)
		return
	}
	assertCode(t, err, code)
	assertReason(t, err, reason)
	if said, ok := errors.AsType[*apperr.Error](err); ok && len(said.Details()) != 0 {
		t.Errorf("%s: the refusal comes with %v", what, said.Details())
	}
	for _, secret := range []string{b.shareToken, b.projectID, b.id, "Shared", "Hello"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the refusal says %q: %v", what, secret, err)
		}
	}
}

func TestPassword_OpensALink(t *testing.T) {
	b := newLockedBoard(t)
	_, err := b.query(t.Context(), "")
	b.refused(t, "without a password", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
	_, err = b.query(t.Context(), "made up")
	b.refused(t, "with a made-up token", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
	_, err = b.unlock(t.Context(), "another password", "203.0.113.7")
	b.refused(t, "with a wrong password", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordWrong)

	unlocked, err := b.unlock(t.Context(), "a password", "203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(unlocked.GetExpireTime().AsTime()); left < 6*24*time.Hour || left > 7*24*time.Hour {
		t.Errorf("the token ends in %s, want a week", left)
	}
	opened, err := b.query(t.Context(), unlocked.GetViewerToken())
	if err != nil {
		t.Fatal(err)
	}
	if got := opened.GetDashboard().GetTiles()[0].GetTile().GetMarkdown().GetBody(); got != "# Hello" {
		t.Errorf("the note says %q", got)
	}

	b.setPassword(t, "a new password")
	_, err = b.query(t.Context(), unlocked.GetViewerToken())
	b.refused(t, "with a token from before the new password", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
	b.setPassword(t, "a password")
	_, err = b.query(t.Context(), unlocked.GetViewerToken())
	b.refused(t, "once the first password is back", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
	b.setPassword(t, "")
	if open, err := b.query(t.Context(), ""); err != nil || !proto.Equal(open.GetDashboard().GetTiles()[0], opened.GetDashboard().GetTiles()[0]) {
		t.Errorf("without a password: %v, %v, want what the password opened", open, err)
	}
}

func TestUnlock_TakesFiveWrongPasswords(t *testing.T) {
	b := newLockedBoard(t)
	for range 5 {
		_, err := b.unlock(t.Context(), "another password", "203.0.113.7")
		assertReason(t, err, apperr.ReasonSharePasswordWrong)
	}
	_, err := b.unlock(t.Context(), "a password", "203.0.113.7")
	assertCode(t, err, connect.CodeResourceExhausted)
	assertReason(t, err, apperr.ReasonShareUnlockLimit)
	if _, err := b.unlock(t.Context(), "a password", "203.0.113.8"); err != nil {
		t.Errorf("another address: %v", err)
	}
}

// A link that is off, or was never there, gets the same answer whatever is asked of it.
func TestUnlock_NoSuchLink(t *testing.T) {
	b := newLockedBoard(t)
	if _, err := b.svc.UpdateDashboard(t.Context(), b.projectID, b.id, coredashboards.UpdateDashboardInput{DisplayName: "Shared", IsPublic: proto.Bool(false)}); err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"off": b.shareToken, "never there": strings.Repeat("0", 64)} {
		b.shareToken = token
		_, unlockErr := b.unlock(t.Context(), "a password", "203.0.113.7")
		_, queryErr := b.query(t.Context(), "")
		for _, err := range []error{unlockErr, queryErr} {
			assertCode(t, err, connect.CodeNotFound)
			assertReason(t, err, apperr.ReasonDashboardNotFound)
		}
		if unlockErr != nil && queryErr != nil && unlockErr.Error() != queryErr.Error() {
			t.Errorf("%s: Unlock says %q and Query %q", name, unlockErr, queryErr)
		}
	}
}
