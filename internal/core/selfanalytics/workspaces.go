package selfanalytics

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// memberships reports each organization that somebody made after their sign-up, and each member who joined one.
func (s *Service) memberships(ctx context.Context) error {
	return eachReport(ctx, s, "memberships", func(afterKey string) ([]dbread.ListUnreportedMembershipsRow, error) {
		return s.reads.ListUnreportedMemberships(ctx, dbread.ListUnreportedMembershipsParams{ProjectID: s.projectID, AfterKey: afterKey, PageSize: pageSize})
	}, func(m dbread.ListUnreportedMembershipsRow) string { return m.Key }, func(m dbread.ListUnreportedMembershipsRow) []report {
		r := report{about: subject{customerID: m.CustomerID}, key: m.Key, at: m.CreateTime.Time}
		if m.MadeIt {
			r.event = commoneventsv1.WorkspaceCreatedProperties_builder{WorkspaceId: &m.OrgID}.Build()
		} else {
			r.event = commoneventsv1.WorkspaceJoinedProperties_builder{WorkspaceId: &m.OrgID, Role: roleName(m.Role)}.Build()
			r.extra = props{"joinedBy": joinedBy(m.JoinedViaDomain)}
		}
		return []report{r}
	})
}

// joinedBy says how somebody came into an organization that they didn't make.
func joinedBy(domain pgtype.Text) *commonv1.PropertyValue {
	if domain.Valid {
		return text("domain")
	}
	return text("invite")
}

// roleName is a role as the events have it, such as admin.
func roleName(role string) *string {
	return new(strings.ToLower(strings.TrimPrefix(role, "ORG_ROLE_")))
}

// roleChanges reports each member who has another role than the last look saw.
func (s *Service) roleChanges(ctx context.Context) error {
	return s.compare(ctx, "roles", func(last time.Time) error {
		return eachPage(ctx, "changed roles", func(afterKey string) ([]dbread.ListChangedRolesRow, error) {
			return s.reads.ListChangedRoles(ctx, dbread.ListChangedRolesParams{ProjectID: s.projectID, AfterKey: afterKey, PageSize: pageSize})
		}, func(m dbread.ListChangedRolesRow) string { return m.Key }, func(members []dbread.ListChangedRolesRow) error {
			return s.lookAtRoles(ctx, members, last)
		})
	})
}

// lookAtRoles stores the reports together with what it saw, or neither. Somebody new is only remembered, since memberships tells
// of their first role.
func (s *Service) lookAtRoles(ctx context.Context, members []dbread.ListChangedRolesRow, last time.Time) error {
	seen := dbwrite.SaveSelfAnalyticsRolesParams{ProjectID: s.projectID}
	var reports []report
	for _, m := range members {
		seen.OrgIds = append(seen.OrgIds, m.OrgID)
		seen.CustomerIds = append(seen.CustomerIds, m.CustomerID)
		seen.CreateTimes = append(seen.CreateTimes, m.CreateTime)
		seen.Roles = append(seen.Roles, m.Role)
		if !m.LastRole.Valid {
			continue
		}
		reports = append(reports, report{
			about: subject{customerID: m.CustomerID}, key: m.Key + "/" + m.SeenTime.Time.UTC().Format(time.RFC3339Nano), at: m.SeenTime.Time, earliest: last,
			event: commoneventsv1.WorkspaceRoleChangedProperties_builder{
				WorkspaceId: &m.OrgID, MemberId: &m.CustomerID, PreviousRole: roleName(m.LastRole.String), NewRole: roleName(m.Role),
			}.Build(),
		})
	}
	events, err := s.rows(ctx, reports)
	if err != nil {
		return err
	}
	if err := pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		w := s.writes.WithTx(tx)
		if err := w.CreateSelfAnalyticsEvents(ctx, events); err != nil {
			return err
		}
		return w.SaveSelfAnalyticsRoles(ctx, seen)
	}); err != nil {
		return failed(ctx, "store changed roles", err)
	}
	return nil
}

// invitations reports each invitation, and again when it is accepted. The second time without the inviter: whoever is left out
// or has their events deleted would still be in the one about somebody else.
func (s *Service) invitations(ctx context.Context) error {
	return eachReport(ctx, s, "invitations", func(afterID string) ([]dbread.ListUnreportedInvitationsRow, error) {
		return s.reads.ListUnreportedInvitations(ctx, dbread.ListUnreportedInvitationsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(i dbread.ListUnreportedInvitationsRow) string { return i.ID }, func(i dbread.ListUnreportedInvitationsRow) []report {
		sender, inviter := subject{orgID: i.OrgID}, (*string)(nil) // whose account can be gone
		if i.InviterID.Valid {
			sender, inviter = subject{customerID: i.InviterID.String}, &i.InviterID.String
		}
		reports := []report{{about: sender, key: i.ID, at: i.CreateTime.Time, event: commoneventsv1.InviteSentProperties_builder{
			InviteId: &i.ID, WorkspaceId: &i.OrgID, InviterId: inviter, Role: roleName(i.Role),
		}.Build()}}
		if i.InviteeID.Valid {
			reports = append(reports, report{about: subject{customerID: i.InviteeID.String}, key: i.ID, at: i.JoinedTime.Time, event: commoneventsv1.InviteAcceptedProperties_builder{
				InviteId: &i.ID, WorkspaceId: &i.OrgID, InviteeId: &i.InviteeID.String, Role: roleName(i.Role),
			}.Build()})
		}
		return reports
	})
}

// workspaceSettings reports each domain and each SSO connection that an organization added.
func (s *Service) workspaceSettings(ctx context.Context) error {
	return eachReport(ctx, s, "workspace settings", func(afterID string) ([]dbread.ListUnreportedWorkspaceSettingsRow, error) {
		return s.reads.ListUnreportedWorkspaceSettings(ctx, dbread.ListUnreportedWorkspaceSettingsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(w dbread.ListUnreportedWorkspaceSettingsRow) string { return w.ID }, func(w dbread.ListUnreportedWorkspaceSettingsRow) []report {
		return []report{{
			about: subject{orgID: w.OrgID}, key: w.ID, at: w.CreateTime.Time,
			event: commoneventsv1.WorkspaceSettingsUpdatedProperties_builder{WorkspaceId: &w.OrgID, Setting: &w.Setting}.Build(),
		}}
	})
}
