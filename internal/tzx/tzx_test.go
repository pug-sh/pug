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
