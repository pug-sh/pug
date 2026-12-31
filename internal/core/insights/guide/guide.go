// Package guide has a text for each type of insight that tells an assistant how to ask for it and
// how to read the answer. Clients cut a tool's description at 4,096 characters, but not what a
// tool answers, so query_insights has a line for each type and get_insights_guide hands out the
// rest. What an assistant has to know about a type goes into the type's file here. An assistant
// reads the whole file each time, so keep one to about 4,000 characters.
package guide

import (
	"embed"
	"strings"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

//go:embed *.md
var files embed.FS

// Text is the guide of one type of insight, in Markdown. The file has the type's name, such as
// user_flow.md for INSIGHT_TYPE_USER_FLOW.
func Text(insight insightsv1.InsightType) string {
	text, err := files.ReadFile(strings.ToLower(strings.TrimPrefix(insight.String(), "INSIGHT_TYPE_")) + ".md")
	if err != nil {
		return ""
	}
	return string(text)
}
