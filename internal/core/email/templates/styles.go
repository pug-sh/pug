package templates

// emailCSS is the single <style> block injected into the layout <head> and
// inlined by go-premailer at render time. Keep selectors simple (class/element)
// so premailer can inline them; the @media rule is intentionally left in the
// <style> block (premailer cannot inline media queries).
const emailCSS = `
body { margin:0; padding:0; background-color:` + ColorBackground + `; }
.canvas { background-color:` + ColorBackground + `; width:100%; }
.container { max-width:480px; margin:0 auto; padding:24px 16px; }
.header { padding:8px 4px 16px; }
.logo { width:36px; height:36px; border-radius:12px; vertical-align:middle; }
.wordmark { font-family:` + FontSans + `; font-size:18px; font-weight:500; letter-spacing:-0.025em; color:` + ColorHeading + `; padding-left:12px; vertical-align:middle; }
.card { background-color:` + ColorCard + `; border:1px solid ` + ColorBorder + `; border-radius:10px; padding:28px 24px; }
.h1 { font-family:` + FontSans + `; font-size:22px; font-weight:500; letter-spacing:-0.013em; color:` + ColorHeading + `; margin:0 0 12px; word-break:break-word; }
.p { font-family:` + FontSans + `; font-size:16px; line-height:1.55; color:` + ColorForeground + `; margin:0 0 16px; word-break:break-word; }
.list { margin:0 0 16px 20px; padding:0; }
.item { font-family:` + FontSans + `; font-size:16px; line-height:1.55; color:` + ColorForeground + `; margin:0 0 4px; }
.muted { font-family:` + FontSans + `; font-size:13px; line-height:1.5; color:` + ColorMutedForeground + `; }
.plain { color:inherit; text-decoration:none; }
.btn-cell { border-radius:12px; }
.btn { display:block; font-family:` + FontSans + `; font-size:14px; line-height:20px; font-weight:500; color:` + ColorPrimaryForeground + `; background-color:` + ColorPrimary + `; text-decoration:none; text-align:center; padding:8px 22px; border-radius:12px; }
.chip { font-family:` + FontMono + `; font-size:13px; color:` + ColorForeground + `; background-color:` + ColorMutedBackground + `; border-radius:8px; padding:10px 12px; word-break:break-all; }
.record { line-height:1.5; margin:0 0 16px; word-break:break-word; }
.divider { border:0; border-top:1px solid ` + ColorBorder + `; margin:24px 0; }
.chart { margin:0 0 20px; }
.chart-title { font-family:` + FontSans + `; font-size:13px; line-height:18px; color:` + ColorMutedForeground + `; padding-bottom:8px; }
.chart-label { font-family:` + FontSans + `; font-size:12px; line-height:15px; color:` + ColorMutedForeground + `; white-space:nowrap; }
.chart-dates { padding-top:4px; }
.chart-end { padding-left:8px; }
.chart-key { font-family:` + FontSans + `; font-size:13px; line-height:18px; color:` + ColorForeground + `; padding-bottom:10px; word-break:break-word; }
.key { display:inline-block; width:8px; height:8px; font-size:8px; line-height:8px; border-radius:2px; margin-right:4px; }
.key-source { background-color:` + ColorChart + `; }
.key-others { background-color:` + ColorOthers + `; margin-left:12px; }
.usual { padding-left:8px; }
.day { font-size:0; line-height:0; }
.day-usual { border-top:1px dashed ` + ColorMutedForeground + `; border-bottom:1px solid ` + ColorBorder + `; }
.gap { background-color:` + ColorFallBackground + `; }
.gap-first { border-top-left-radius:6px; }
.gap-last { border-top-right-radius:6px; }
.day-foot { border-bottom:1px solid ` + ColorBorder + `; }
.column { font-size:0; line-height:0; background-color:` + ColorChart + `; }
.column-fall { background-color:` + ColorFall + `; }
.column-others { background-color:` + ColorOthers + `; }
.column-end { border-radius:3px 3px 0 0; }
.column-line { font-size:0; line-height:0; }
.part { margin:0 0 20px; }
.part-title { font-family:` + FontSans + `; font-size:16px; line-height:22px; font-weight:500; color:` + ColorHeading + `; padding-bottom:6px; }
.part-head { font-family:` + FontSans + `; font-size:12px; line-height:18px; color:` + ColorMutedForeground + `; padding-bottom:6px; white-space:nowrap; }
.row { font-family:` + FontSans + `; font-size:15px; line-height:21px; color:` + ColorHeading + `; border-top:1px solid ` + ColorBorder + `; }
.row-count { padding:8px 0; }
.row-told { padding:9px 0 0; }
.row-name { padding-right:8px; word-break:break-word; }
.row-number { white-space:nowrap; }
.row-usual { color:` + ColorMutedForeground + `; }
.row-about { font-family:` + FontSans + `; font-size:14px; line-height:20px; color:` + ColorMutedForeground + `; padding:0 0 9px; }
.row-steady { padding:6px 0 4px; }
.footer { padding:16px 4px 0; }
@media (max-width:600px) {
  .container { padding:16px 12px; }
  .card { padding:20px 16px; }
}
`

// styleTag wraps emailCSS in a <style> element for injection into the layout
// <head> via @templ.Raw. templ treats a literal <style> as a raw-text element
// and will NOT interpret a templ expression placed inside it, so the whole tag
// is emitted as raw HTML instead. go-premailer reads this <style> from the
// rendered document and inlines it.
const styleTag = `<style type="text/css">` + emailCSS + `</style>`
