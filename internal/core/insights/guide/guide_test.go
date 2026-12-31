package guide_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/insights/guide"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

func TestEveryTypeHasAGuide(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			files = append(files, e.Name())
		}
	}

	values := insightsv1.InsightType(0).Descriptor().Values()
	for i := range values.Len() {
		insight := insightsv1.InsightType(values.Get(i).Number())
		if insight == insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED {
			continue
		}
		file := strings.ToLower(strings.TrimPrefix(insight.String(), "INSIGHT_TYPE_")) + ".md"
		text := guide.Text(insight)
		if strings.TrimSpace(text) == "" {
			t.Errorf("%s has no guide: write internal/core/insights/guide/%s", insight, file)
		}
		if i := strings.IndexAny(text, "<>&"); i >= 0 {
			t.Errorf("%s has a %q, which reaches assistants as an escape such as \\u003c", file, text[i])
		}
		files = slices.DeleteFunc(files, func(f string) bool { return f == file })
	}
	if len(files) > 0 {
		t.Errorf("no type of insight has these guides: %v", files)
	}
}
