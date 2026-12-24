package templates

// WeekSummary is what the weekly email says about a project's week, in words that
// email.NewWeekSummary chose.
type WeekSummary struct {
	Subject, Preview string
	Headline, Lead   string
	// Each day's visitors, Monday first, and none for no chart.
	Days []int64
	// The usual day's, and 0 while it isn't known: the chart then has no line.
	UsualDay                 int64
	Parts                    []WeekPart
	Footer                   string
	ChartURL, UnsubscribeURL string
}

// WeekPart is a titled part of the weekly email.
type WeekPart struct {
	Title string
	// Its rows have last week's number beside the usual one. The others have one
	// number, or none, and a line under it.
	Counts bool
	Rows   []WeekRow
	// What stayed about the same, by names a visitor can make up.
	Steady []string
}

// WeekRow is one thing that happened in the week, or one count.
type WeekRow struct {
	Name, Number, Usual, About string
	// A visitor can make the name up. It then links to the chart, since a mail app
	// makes a link of its own out of a name such as evil.example.
	FromVisitors bool
}

// afterSteady is what follows the name at i in the sentence on what stayed about
// the same.
func (p WeekPart) afterSteady(i int) string {
	if i < len(p.Steady)-1 {
		return " and "
	}
	return " stayed about the same."
}
