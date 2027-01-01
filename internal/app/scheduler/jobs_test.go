package scheduler

import (
	"path"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/sethvargo/go-envconfig"
)

func table(t *testing.T, env map[string]string) ([]job, error) {
	t.Helper()
	var cfg settings
	if err := envconfig.ProcessWith(t.Context(), &envconfig.Config{Target: &cfg, Lookuper: envconfig.MapLookuper(env)}); err != nil {
		t.Fatal(err)
	}
	return jobs(t.Context(), cfg)
}

func TestEveryJobHasOneRow(t *testing.T) {
	all, err := table(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, ran := map[cron.Job]int{}, map[string]bool{}
	for _, j := range all {
		rows[j.id]++
		if j.every <= 0 || j.run == nil {
			t.Errorf("%s has nothing to run, or no interval", j)
		}
		// A job's package is named after it. "billing" fits both billing jobs, so no package may repeat either.
		pkg := strings.TrimSuffix(path.Base(runtime.FuncForPC(reflect.ValueOf(j.run).Pointer()).Name()), ".Run")
		if ran[pkg] || !strings.Contains(strings.ReplaceAll(j.id.Name, "_", ""), pkg) {
			t.Errorf("%s runs %s.Run", j, pkg)
		}
		ran[pkg] = true
	}
	for _, id := range cron.AllJobs {
		if rows[id] != 1 {
			t.Errorf("job %s has %d rows, want 1", id.Name, rows[id])
		}
	}
	if len(all) != len(cron.AllJobs) {
		t.Errorf("%d rows for %d jobs", len(all), len(cron.AllJobs))
	}
}

func TestSettingsTurnJobsOnAndOff(t *testing.T) {
	byDefault := []string{"purge", "erasure", "expired-tokens", "tiles", "usage", "ideas", "endpoints"}
	storage := map[string]string{
		"PUG_RECORDINGS_S3_ENDPOINT":          "http://localhost:9100",
		"PUG_RECORDINGS_S3_BUCKET":            "pug-recordings",
		"PUG_RECORDINGS_S3_ACCESS_KEY_ID":     "id",
		"PUG_RECORDINGS_S3_SECRET_ACCESS_KEY": "secret",
	}
	for _, tt := range []struct {
		name       string
		env        map[string]string
		more, less []string
	}{
		{name: "nothing set"},
		{name: "settings left empty", env: map[string]string{"PUG_TILE_REFRESH_ENABLED": "", "PUG_USAGE_METERING_ENABLED": "", "PUG_IDEA_TESTS_ENABLED": ""}},
		{name: "no tile refresh", env: map[string]string{"PUG_TILE_REFRESH_ENABLED": "false"}, less: []string{"tiles"}},
		{name: "no usage metering", env: map[string]string{"PUG_USAGE_METERING_ENABLED": "false"}, less: []string{"usage"}},
		{name: "no idea tests", env: map[string]string{"PUG_IDEA_TESTS_ENABLED": "false"}, less: []string{"ideas"}},
		{name: "traffic source notes", env: map[string]string{"PUG_TRAFFIC_SOURCE_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "traffic gap notes", env: map[string]string{"PUG_TRAFFIC_GAP_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "milestone notes", env: map[string]string{"PUG_MILESTONE_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "page launch notes", env: map[string]string{"PUG_PAGE_LAUNCH_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "content launch notes", env: map[string]string{"PUG_CONTENT_LAUNCH_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "cookieless shift notes", env: map[string]string{"PUG_COOKIELESS_SHIFT_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "release notes", env: map[string]string{"PUG_RELEASE_NOTES_ENABLED": "true"}, more: []string{"notes"}},
		{name: "burst notes", env: map[string]string{"PUG_BURST_NOTES_ENABLED": "true"}, more: []string{"bursts"}},
		{name: "traffic gap emails", env: map[string]string{"PUG_ALERT_EMAILS_ENABLED": "true"}, more: []string{"alerts"}},
		{name: "traffic source emails", env: map[string]string{"PUG_TRAFFIC_SOURCE_EMAILS_ENABLED": "true"}, more: []string{"alerts"}},
		{name: "weekly emails", env: map[string]string{"PUG_WEEKLY_EMAILS_ENABLED": "true"}, more: []string{"alerts", "weekly"}},
		{name: "release reader", env: map[string]string{"PUG_RELEASE_READER_ENABLED": "true"}, more: []string{"releases"}},
		{name: "retention", env: map[string]string{"PUG_RETENTION_ENABLED": "true"}, more: []string{"retention"}},
		{name: "replay storage", env: storage, more: []string{"retention", "recordings"}},
		{name: "affiliate program", env: map[string]string{"PUG_ENDORSELY_API_SECRET": "s", "PUG_ENDORSELY_ORG_ID": "o"}, more: []string{"affiliates"}},
		{name: "self analytics", env: map[string]string{"PUG_SELF_ANALYTICS_PROJECT_ID": "p"}, more: []string{"self-analytics"}},
		{name: "rollup repairs", env: map[string]string{"PUG_ROLLUP_REPAIR_ENABLED": "true"}, more: []string{"repair-rollups"}},
		{name: "billing", env: map[string]string{"PUG_BILLING_ENABLED": "true"}, more: []string{"billing-reconcile", "billing-meter"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			all, err := table(t, tt.env)
			if err != nil {
				t.Fatal(err)
			}
			var on []string
			for _, j := range all {
				if j.off == "" {
					on = append(on, j.String())
				}
			}
			want := slices.DeleteFunc(slices.Concat(byDefault, tt.more), func(name string) bool { return slices.Contains(tt.less, name) })
			if !slices.Equal(on, want) {
				t.Errorf("on: %v, want %v", on, want)
			}
		})
	}
}

func TestHalfSetSettingsFail(t *testing.T) {
	for _, env := range []map[string]string{
		{"PUG_RECORDINGS_S3_BUCKET": "pug-recordings"},
		{"PUG_ENDORSELY_ORG_ID": "o"},
	} {
		if _, err := table(t, env); err == nil {
			t.Errorf("%v: no error", env)
		}
	}
}
