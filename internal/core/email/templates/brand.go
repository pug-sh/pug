// Package templates holds the typed templ components and frozen design tokens
// for transactional emails. Tokens are converted once from the app's OKLCH
// design system to hex, because no email client understands oklch().
package templates

// Brand carries the per-environment branding injected into the layout.
// It lives here (not in core/email) so templ components can reference it
// without importing core/email, which would create an import cycle.
type Brand struct {
	ProductName  string
	LogoURL      string // hosted PNG; empty => wordmark-only header
	DashboardURL string
}

// ProductName is the wordmark shown in the header and footer.
const ProductName = "Pug"

// The palette is the app's light theme (src/theme/generated/builtin-themes.css),
// each color named by its CSS variable there. Convert them again whenever the
// app's move. The unsubscribe page uses them too.
const (
	ColorPrimary           = "#5a60c9" // --primary: buttons, links
	ColorPrimaryForeground = "#ffffff" // --primary-foreground: button text
	ColorHeading           = "#0d0e10" // --sidebar-foreground: headings, wordmark
	ColorForeground        = "#4d4d4d" // --foreground: body text
	ColorMutedForeground   = "#6c6e7f" // --muted-foreground: secondary text, footer
	ColorBackground        = "#f6f6f7" // --background: canvas
	ColorCard              = "#ffffff" // --card: content card
	ColorBorder            = "#e5e5ea" // --border: dividers, card border
	ColorMutedBackground   = "#f2f2f7" // --muted: the pasted link's ground
	ColorChart             = "#666ed8" // --chart-line-primary: a day's column, or a source's visitors in one
	ColorOthers            = "#8d8fa1" // --faint: everyone else's, as the app draws the rest of a chart
	ColorFall              = "#dc2626" // --destructive: a column of the gap
	ColorFallBackground    = "#fdf0f0" // a tint of it, behind the gap's columns
)

// Font stacks, led by the app's own faces (--font-sans and --font-mono in its
// src/index.css). Few mail apps have those, so most show the system's.
const (
	FontSans = `Inter, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif`
	FontMono = `"Geist Mono", ui-monospace, SFMono-Regular, Menlo, monospace`
)
