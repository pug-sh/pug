# Email Templating

Detailed reference for transactional email rendering (`internal/core/email`). Linked from the root [`CLAUDE.md`](../../CLAUDE.md) — read this when working on email templates, the brand tokens, or the preview CLI.

Transactional emails are rendered with `templ` components in `internal/core/email/templates/` and inlined for email clients with `go-premailer` at send time (`internal/core/email/render.go`). Each email is one `.templ` (HTML) plus a hand-written plaintext twin in `internal/core/email/text.go`. templ is HTML-only, and auto-derived plaintext reads poorly, so the twin is deliberate. The `Renderer` is built inside `NewService` from `Config`, so `coreemail.Service`'s `Send*` methods just call it.

Every email goes out through the operator's provider (`PUG_EMAIL_PROVIDER`). Orgs could once set their own; that was removed because sign-in and invite links sign the recipient in, and an org's admins can read what their own provider sends.

Design tokens are **frozen hex** in `templates/brand.go`, converted once from the frontend's OKLCH design system (`src/index.css`) because no email client parses `oklch()`. The stylesheet lives as a Go const in `templates/styles.go` and is injected into the layout `<head>` via `@templ.Raw(styleTag)` (templ treats a literal `<style>` as a raw-text element, so a templ expression placed *inside* one is not interpreted). `go-premailer` then inlines those classes onto elements — tests assert the button's `background-color:#3c68d9` is inlined, that no `oklch(` ever reaches the output, and that every `Color*` constant in `brand.go` matches a literal in `styles.go` (the constants document the palette; the inlined stylesheet literals are what render).

Run `make templ` after editing `.templ` files; generated `*_templ.go` is committed (like `internal/gen`). Preview locally with `pug email preview <magic_link|invite> [--text] [--out file]`. The header logo URL comes from `PUG_EMAIL_LOGO_URL` (empty ⇒ wordmark-only header); `sanitizeDisplay` is still applied to subjects and plaintext (templ handles HTML escaping for the HTML body).
