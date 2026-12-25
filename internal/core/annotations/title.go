package annotations

import annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"

// PugTitle returns the fixed title of a note pug wrote, by its origin, and "" for a person's. The note's stored text
// says what a pass saw, visitors' words such as a referrer's domain included, so what assistants read shows this in its
// place.
func PugTitle(origin annotationsv1.Origin) string {
	switch origin {
	case annotationsv1.Origin_ORIGIN_BURST:
		return "Likely automated traffic"
	case annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE:
		return "Traffic from one source"
	case annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:
		return "Visitors far below usual"
	case annotationsv1.Origin_ORIGIN_MILESTONE:
		return "A milestone"
	case annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:
		return "A new page drew many visitors"
	case annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT:
		return "Cookieless share shifted"
	case annotationsv1.Origin_ORIGIN_RELEASE:
		return "A new version went out"
	case annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:
		return "New content drew many visitors"
	case annotationsv1.Origin_ORIGIN_PERSON:
	}
	return ""
}
