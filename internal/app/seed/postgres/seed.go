package seed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/rs/xid"
	"golang.org/x/crypto/bcrypt"
)

const (
	// The demo user owns the demo org and its project. It has no password, and the
	// server keeps it read-only (coreauth.IsDemoAccount): its password was once
	// published, and a database seeded back then holds it until seedAccount runs.
	// It signs the demo's notes, so its name isn't Pug: pug signs its own with that.
	userEmail = coreauth.DemoUserEmail
	userName  = "Biscuit"

	// A second demo account with read-only (viewer) access to the same org so the
	// viewer role can be exercised in the dashboard. Snoop Pugg snoops: looks but
	// never touches. It has no password: DemoSignIn is its only way in. The email
	// is sourced from coreauth so the seeded account and AuthService.DemoSignIn's
	// login target are one constant and cannot drift apart.
	viewerEmail = coreauth.DemoViewerEmail
	viewerName  = "Snoop Pugg"

	// The demo org's admin, created only when PUG_DEMO_ADMIN_PASSWORD is set, so a
	// usable admin exists only where an operator chose its password. The address
	// can't receive mail (RFC 2606's .example).
	adminEmail = coreauth.DemoAdminEmail
	adminName  = "Pug Admin"
)

type Seeder struct {
	deps *deps
}

func NewSeeder(deps *deps) *Seeder {
	return &Seeder{deps: deps}
}

// seedAccount ensures the demo customer/org/project exists and returns the
// project. If the demo customer already exists its project is resolved and
// reused, so this is safe to call on every worker start.
func (s *Seeder) seedAccount(ctx context.Context) (_ dbread.Project, finished bool, _ error) {
	project, finished, err := s.demoProject(ctx)
	if err != nil {
		return dbread.Project{}, false, err
	}
	// Runs whether the demo user is new or found, so setting the password later
	// still gives an existing demo org its admin.
	if err := s.ensureAdmin(ctx, project.OrgID); err != nil {
		return dbread.Project{}, false, err
	}
	return project, finished, nil
}

// demoProject resolves the demo user's project, or creates the demo user, org
// and project on a fresh database.
func (s *Seeder) demoProject(ctx context.Context) (_ dbread.Project, finished bool, _ error) {
	read := dbread.New(s.deps.pg)

	slog.InfoContext(ctx, "checking for existing demo user")

	customer, err := read.GetCustomerByEmail(ctx, userEmail)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return dbread.Project{}, false, fmt.Errorf("failed to check existing user: %w", err)
	}
	if err == nil {
		// A seed from before the demo user lost its password left the published
		// hash behind. Sign-in refuses the account anyway; this removes the hash.
		if customer.PasswordHash != "" {
			if _, err := dbwrite.New(s.deps.pg).UpdateCustomerPasswordHash(ctx, dbwrite.UpdateCustomerPasswordHashParams{
				ID: customer.ID, PasswordHash: "",
			}); err != nil {
				return dbread.Project{}, false, fmt.Errorf("failed to clear the demo user's old password: %w", err)
			}
			slog.InfoContext(ctx, "cleared the demo user's old password")
		}
		if customer.DisplayName != userName {
			if _, err := s.deps.pg.Exec(ctx, "UPDATE customers SET display_name = $1 WHERE id = $2", userName, customer.ID); err != nil {
				return dbread.Project{}, false, fmt.Errorf("failed to rename the demo user: %w", err)
			}
		}
		slog.InfoContext(ctx, "demo user already exists, resolving project")
		return s.resolveProject(ctx, read, customer.ID)
	}

	slog.InfoContext(ctx, "creating demo user", slog.String("email", userEmail))
	project, privateKey, err := s.seedCustomerOrgProject(ctx)
	if err != nil {
		return dbread.Project{}, false, err
	}
	// Only the private key's digest is stored, so this log is the one and only
	// place it appears. If it is missed, mint another from the project settings
	// page rather than reaching for the database. The project's public key is not
	// logged: unlike this one it stays readable, via ListApiKeys.
	slog.DebugContext(ctx, "account seed complete",
		slog.String("project_id", project.ID),
		slog.String("private_api_key", privateKey),
	)
	return project, false, nil
}

// ensureAdmin gives the demo org an admin when PUG_DEMO_ADMIN_PASSWORD is set,
// since both demo accounts are read-only. It creates the account if missing. An
// existing account gets its admin role back only while its password matches the
// variable, since an account at that address need not be the one the seeder
// created. It never changes the account's password or logs it.
func (s *Seeder) ensureAdmin(ctx context.Context, orgID string) error {
	if s.deps.adminPassword == "" {
		slog.InfoContext(ctx, "PUG_DEMO_ADMIN_PASSWORD is not set, so the seeder creates or restores no demo admin")
		return nil
	}
	existing, err := dbread.New(s.deps.pg).GetCustomerByEmail(ctx, adminEmail)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.createAdmin(ctx, orgID)
	}
	if err != nil {
		return fmt.Errorf("failed to check existing admin: %w", err)
	}
	// The seeder always sets a password, and nothing clears one, so an account
	// without one came from a passwordless sign-in. No value of the variable can
	// match it.
	if existing.PasswordHash == "" {
		slog.WarnContext(ctx, "an account with no password holds the demo admin's address, so the seeder "+
			"didn't create it and won't make it the admin; check where it came from",
			slog.String("email", adminEmail), slog.String("customer_id", existing.ID))
		return nil
	}
	err = bcrypt.CompareHashAndPassword([]byte(existing.PasswordHash), []byte(s.deps.adminPassword))
	if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		slog.WarnContext(ctx, "the account at the demo admin's address doesn't have PUG_DEMO_ADMIN_PASSWORD as its "+
			"password, so the seeder leaves its role alone; if you changed it in the dashboard, unset the "+
			"variable or set it to match, which needs a password of 16 characters or more",
			slog.String("email", adminEmail))
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to check the demo admin's password: %w", err)
	}
	return s.restoreAdmin(ctx, orgID, existing.ID)
}

// createAdmin creates the admin account with PUG_DEMO_ADMIN_PASSWORD as its
// password, as the demo org's admin.
func (s *Seeder) createAdmin(ctx context.Context, orgID string) error {
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(s.deps.adminPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash the admin password: %w", err)
	}

	tx, err := s.deps.pg.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	w := dbwrite.New(tx)
	admin, err := w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID:           xid.New().String(),
		Email:        adminEmail,
		DisplayName:  adminName,
		PasswordHash: string(passwordHash),
		PictureUri:   "",
	})
	if err != nil {
		return fmt.Errorf("failed to create admin customer: %w", err)
	}
	if _, err := w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{
		OrgID:      orgID,
		CustomerID: admin.ID,
		Role:       coreorgs.RoleAdmin.String(),
	}); err != nil {
		return fmt.Errorf("failed to add admin to org: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit admin seed: %w", err)
	}
	slog.InfoContext(ctx, "created demo admin", slog.String("email", adminEmail))
	return nil
}

// restoreAdmin makes the existing admin account the demo org's admin again. The
// demo user counts as an admin, so the last-admin guard lets this one leave, be
// removed or be demoted, and each is undone here. ensureAdmin calls it only
// while the account's password matches PUG_DEMO_ADMIN_PASSWORD.
func (s *Seeder) restoreAdmin(ctx context.Context, orgID, customerID string) error {
	w := dbwrite.New(s.deps.pg)
	added, err := w.CreateOrgMemberIfAbsent(ctx, dbwrite.CreateOrgMemberIfAbsentParams{
		CustomerID: customerID, OrgID: orgID, Role: coreorgs.RoleAdmin.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to re-add the admin to the demo org: %w", err)
	}
	if added > 0 {
		slog.WarnContext(ctx, "the demo admin had left or been removed from the demo org, so the seeder added it back",
			slog.String("email", adminEmail))
		return nil
	}
	role, err := dbread.New(s.deps.pg).GetOrgMemberRole(ctx, dbread.GetOrgMemberRoleParams{OrgID: orgID, CustomerID: customerID})
	if err != nil {
		return fmt.Errorf("failed to read the admin's role: %w", err)
	}
	if role == coreorgs.RoleAdmin.String() {
		return nil
	}
	if _, err := w.UpdateOrgMemberRole(ctx, dbwrite.UpdateOrgMemberRoleParams{
		Role: coreorgs.RoleAdmin.String(), OrgID: orgID, CustomerID: customerID,
	}); err != nil {
		return fmt.Errorf("failed to restore the admin's role: %w", err)
	}
	slog.WarnContext(ctx, "the demo admin had been demoted, so the seeder made it the admin again",
		slog.String("email", adminEmail), slog.String("was", role))
	return nil
}

// resolveProject finds the demo project in the org the demo user shares with
// the demo viewer, as the seeder created them together. The demo user's first
// org alone could be one created while its password was public, and taking it
// would send the demo's traffic there.
func (s *Seeder) resolveProject(ctx context.Context, read *dbread.Queries, customerID string) (_ dbread.Project, finished bool, _ error) {
	orgs, err := read.GetOrgsByCustomerID(ctx, customerID)
	if err != nil {
		return dbread.Project{}, false, fmt.Errorf("failed to query orgs for customer %s: %w", customerID, err)
	}
	orgID, err := demoOrgID(ctx, read, orgs)
	if err != nil {
		return dbread.Project{}, false, err
	}
	live, err := read.GetProjectsByOrgID(ctx, orgID)
	if err != nil {
		return dbread.Project{}, false, fmt.Errorf("failed to query projects for org %s: %w", orgID, err)
	}
	if p, finished, found := pickDemo(live); found {
		return p, finished, nil
	}
	p, err := s.createDemoProject(ctx, orgID, live)
	return p, false, err
}

// demoOrgID picks the first of the demo user's orgs, oldest first, that also has
// the demo viewer. A database seeded before the viewer existed has none, and
// nothing else marks the demo org, so it is refused rather than guessed at.
func demoOrgID(ctx context.Context, read *dbread.Queries, orgs []dbread.Org) (string, error) {
	const remedy = "a default `pug seed` recreates the demo data"
	viewer, err := read.GetCustomerByEmail(ctx, viewerEmail)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("there is no %s account to find the demo org by; %s", viewerEmail, remedy)
	}
	if err != nil {
		return "", fmt.Errorf("failed to look up the demo viewer: %w", err)
	}
	for _, org := range orgs {
		_, err := read.GetOrgMemberRole(ctx, dbread.GetOrgMemberRoleParams{OrgID: org.ID, CustomerID: viewer.ID})
		if err == nil {
			return org.ID, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("failed to check org %s for the demo viewer: %w", org.ID, err)
		}
	}
	return "", fmt.Errorf("no org has both %s and %s; %s", userEmail, viewerEmail, remedy)
}

// seedCustomerOrgProject creates the demo customer/org/project and returns the
// project alongside the raw private API key it minted for it. The project comes
// with a public key of its own; the private key is created explicitly (as any
// user would) so local dev has one to call the SDK/MCP endpoints with, and the
// raw value is returned because nothing but its digest is stored.
func (s *Seeder) seedCustomerOrgProject(ctx context.Context) (dbread.Project, string, error) {
	tx, err := s.deps.pg.Begin(ctx)
	if err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	w := dbwrite.New(tx)

	// Stored as the org's admin so the org always has one on paper; the server
	// treats it as a viewer anyway.
	customer, err := w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID:           xid.New().String(),
		Email:        userEmail,
		DisplayName:  userName,
		PasswordHash: "",
		PictureUri:   "",
	})
	if err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to create customer: %w", err)
	}

	org, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{
		ID:          xid.New().String(),
		DisplayName: "default",
	})
	if err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to create default org: %w", err)
	}

	if _, err = w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{
		OrgID:      org.ID,
		CustomerID: customer.ID,
		Role:       coreorgs.RoleAdmin.String(),
	}); err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to add customer to org: %w", err)
	}

	// Snoop Pugg: a read-only companion on the same org so the viewer experience
	// is demoable out of the box, through DemoSignIn.
	viewer, err := w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID:           xid.New().String(),
		Email:        viewerEmail,
		DisplayName:  viewerName,
		PasswordHash: "",
		PictureUri:   "",
	})
	if err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to create viewer customer: %w", err)
	}

	if _, err = w.CreateOrgMember(ctx, dbwrite.CreateOrgMemberParams{
		OrgID:      org.ID,
		CustomerID: viewer.ID,
		Role:       coreorgs.RoleViewer.String(),
	}); err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to add viewer to org: %w", err)
	}

	p, err := projects.CreateProjectInTx(ctx, w, org.ID, buildingName, "")
	if err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to create project: %w", err)
	}

	privateKey, err := projects.CreateApiKeyInTx(ctx, w, p.ID, projects.KindPrivate, "seed")
	if err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to create private api key: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return dbread.Project{}, "", fmt.Errorf("failed to commit seed transaction: %w", err)
	}

	return dbread.Project(p), privateKey.RawKey, nil
}

// SeedAccount ensures the demo customer/org/project exists, using a caller-owned
// pool, and returns the project and whether its history is finished. Beside a
// demo from before the script it creates a new one. With PUG_DEMO_ADMIN_PASSWORD
// set, it also creates the demo org's admin, or restores that account's role while
// its password matches. Only whoever holds the demo's lock may call it, since two
// at once could each create a project.
func SeedAccount(ctx context.Context, pg *pgxpool.Pool) (_ dbread.Project, finished bool, _ error) {
	password, err := AdminPasswordFromEnv()
	if err != nil {
		return dbread.Project{}, false, err
	}
	return NewSeeder(&deps{pg: pg, adminPassword: password}).seedAccount(ctx)
}

// AdminPasswordFromEnv reads PUG_DEMO_ADMIN_PASSWORD and checks it: at least 16
// characters, since the account's email is public, and at most bcrypt's 72
// bytes. Surrounding whitespace is refused too, since a secret file's trailing
// newline would otherwise become part of a password nobody knows. `pug seed`
// calls it before resetting anything. The error never includes the password.
func AdminPasswordFromEnv() (string, error) {
	p := os.Getenv("PUG_DEMO_ADMIN_PASSWORD")
	if p == "" {
		return "", nil
	}
	if strings.TrimSpace(p) != p {
		return "", errors.New("PUG_DEMO_ADMIN_PASSWORD has leading or trailing whitespace, such as a newline from a secret file")
	}
	if n := utf8.RuneCountInString(p); n < 16 || len(p) > 72 {
		return "", fmt.Errorf("PUG_DEMO_ADMIN_PASSWORD must be at least 16 characters and at most 72 bytes; it has %d characters in %d bytes", n, len(p))
	}
	return p, nil
}
