package tzx

import (
	"testing"
	"time"
)

func TestIsUTCAndNormalize(t *testing.T) {
	for _, name := range []string{"", "UTC"} {
		if !IsUTC(name) {
			t.Errorf("IsUTC(%q) = false, want true", name)
		}
		if got := Normalize(name); got != StoredUTC {
			t.Errorf("Normalize(%q) = %q, want %q", name, got, StoredUTC)
		}
	}
	if IsUTC(StoredUTC) {
		t.Errorf("IsUTC(%q) = true, want false: a stored UTC must name its zone in SQL", StoredUTC)
	}
	if IsUTC("Asia/Kolkata") {
		t.Error("IsUTC(Asia/Kolkata) = true, want false")
	}
	if got := Normalize("Asia/Kolkata"); got != "Asia/Kolkata" {
		t.Errorf("Normalize(Asia/Kolkata) = %q, want unchanged", got)
	}
}

func TestValidate(t *testing.T) {
	valid := []string{"", "UTC", "Asia/Kolkata", "America/Argentina/Buenos_Aires", "Etc/GMT+5"}
	for _, name := range valid {
		if err := Validate(name); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", name, err)
		}
	}
	invalid := []string{
		"Not/A/Zone",                // well-formed charset but unknown to tzdata
		"Asia/Kolkata'; drop table", // injection attempt: fails charset
		"Asia/Kolkata\"",            // quote: fails charset
		"a much too long timezone name that exceeds the sixty four character cap zzz",
	}
	for _, name := range invalid {
		if err := Validate(name); err == nil {
			t.Errorf("Validate(%q) = nil, want error", name)
		}
	}
}

func TestCoerce(t *testing.T) {
	ctx := t.Context()
	if got := Coerce(ctx, "Asia/Kolkata"); got != "Asia/Kolkata" {
		t.Errorf("Coerce(valid) = %q, want Asia/Kolkata", got)
	}
	for _, name := range []string{"", "UTC"} {
		if got := Coerce(ctx, name); got != StoredUTC {
			t.Errorf("Coerce(%q) = %q, want %q", name, got, StoredUTC)
		}
	}
	// Malformed/unknown coerces to UTC rather than failing.
	for _, name := range []string{"Not/A/Zone", "evil'); drop"} {
		if got := Coerce(ctx, name); got != StoredUTC {
			t.Errorf("Coerce(%q) = %q, want %q (UTC fallback)", name, got, StoredUTC)
		}
	}
}

func TestLoad(t *testing.T) {
	for _, name := range []string{"", "UTC"} {
		loc, err := Load(name)
		if err != nil || loc != time.UTC {
			t.Errorf("Load(%q) = (%v, %v), want (UTC, nil)", name, loc, err)
		}
	}
	stored, err := Load(StoredUTC)
	if err != nil {
		t.Fatalf("Load(%q) error: %v", StoredUTC, err)
	}
	if _, offset := time.Date(2026, 6, 10, 0, 0, 0, 0, stored).Zone(); offset != 0 {
		t.Errorf("%s offset = %ds, want 0", StoredUTC, offset)
	}
	loc, err := Load("Asia/Kolkata")
	if err != nil {
		t.Fatalf("Load(Asia/Kolkata) error: %v", err)
	}
	// Asia/Kolkata is UTC+05:30 with no DST, a stable offset to assert on.
	_, offset := time.Date(2026, 6, 10, 0, 0, 0, 0, loc).Zone()
	if offset != int((5*time.Hour+30*time.Minute)/time.Second) {
		t.Errorf("Asia/Kolkata offset = %ds, want 19800s", offset)
	}
	if _, err := Load("Not/A/Zone"); err == nil {
		t.Error("Load(Not/A/Zone) = nil error, want error")
	}
}

func TestDayStart(t *testing.T) {
	for _, c := range []struct {
		zone string
		y    int
		m    time.Month
		d    int
		want time.Time
	}{
		{"UTC", 2026, 3, 9, time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)},
		{"Asia/Kathmandu", 2026, 3, 9, time.Date(2026, 3, 8, 18, 15, 0, 0, time.UTC)},
		// Its clocks skip from midnight to 1:00 on that day.
		{"America/Santiago", 2026, 9, 6, time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC)},
		{"America/Santiago", 2026, 8, 37, time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC)},
		{"UTC", 2026, 3, 0, time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)},
		// Their clocks go back to midnight on that day. Go picks the second one in Vostok, and the first in Havana.
		{"Antarctica/Vostok", 2023, 12, 18, time.Date(2023, 12, 17, 17, 0, 0, 0, time.UTC)},
		{"America/Havana", 2025, 11, 2, time.Date(2025, 11, 2, 4, 0, 0, 0, time.UTC)},
	} {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := DayStart(loc, c.y, c.m, c.d); !got.Equal(c.want) {
			t.Errorf("DayStart(%s, %d-%d-%d) = %v, want %v", c.zone, c.y, c.m, c.d, got.UTC(), c.want)
		}
	}
}

func TestSinceMonday(t *testing.T) {
	sunday := time.Date(2026, 3, 8, 18, 30, 0, 0, time.UTC)
	for i, want := range []int{6, 0, 1, 2, 3, 4, 5, 6, 0} {
		day := sunday.AddDate(0, 0, i)
		if got := SinceMonday(day); got != want {
			t.Errorf("%s: %d days since Monday, want %d", day.Format("Mon 2 Jan"), got, want)
		}
	}

	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	if got := SinceMonday(sunday.In(kolkata)); got != 0 {
		t.Errorf("%s in Kolkata: %d days since Monday, want 0", sunday.In(kolkata).Format("Mon 15:04"), got)
	}
}

func TestOffsetsAligned(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		zone     string
		from, to time.Time
		want     bool
	}{
		{"UTC", day(2026, 1, 1), day(2026, 12, 31), true},
		{"Asia/Kolkata", day(2026, 1, 1), day(2026, 12, 31), true},
		{"Europe/Helsinki", day(2026, 1, 1), day(2026, 12, 31), true},
		{"America/New_York", day(2026, 3, 1), day(2026, 11, 30), true},
		// +10:30 in winter, +11 in summer: both on a 30-minute grid.
		{"Australia/Lord_Howe", day(2026, 3, 1), day(2026, 10, 31), true},
		{"Asia/Kathmandu", day(2026, 1, 1), day(2026, 1, 2), false},
		{"Pacific/Chatham", day(2026, 1, 1), day(2026, 1, 2), false},
		// Kathmandu was +5:30 until 1986, then +5:45: aligned only while the window
		// stays before the change.
		{"Asia/Kathmandu", day(1984, 1, 1), day(1985, 12, 31), true},
		{"Asia/Kathmandu", day(1985, 6, 1), day(1986, 6, 1), false},
		// St. John's changed offset at 00:01 local until 2011, 02:31 UTC on
		// 2010-11-07: off the grid, though both offsets are on it. Since then it
		// changes at 02:00 local, which is on it.
		{"America/St_Johns", day(2010, 11, 6), day(2010, 11, 8), false},
		{"America/St_Johns", day(2026, 1, 1), day(2026, 12, 31), true},
	}
	for _, c := range cases {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := OffsetsAligned(loc, 30*time.Minute, c.from, c.to); got != c.want {
			t.Errorf("OffsetsAligned(%s, %s..%s) = %v, want %v", c.zone, c.from.Format(time.DateOnly), c.to.Format(time.DateOnly), got, c.want)
		}
	}
}

// Past the transitions a zone lists, Go 1.27.4 among other releases ends a leap
// year's last zone on 31 December, so ZoneBounds there does not move forward.
// With zone data listing transitions through 2037, the first such day is
// 2040-12-31, and a request can name it. OffsetsAligned must return either way.
func TestOffsetsAlignedReturnsPastLastTransition(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		OffsetsAligned(loc, 30*time.Minute, time.Date(2040, 12, 30, 0, 0, 0, 0, time.UTC), time.Date(2041, 1, 2, 0, 0, 0, 0, time.UTC))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("OffsetsAligned did not return for a window across 2040-12-31")
	}
}
