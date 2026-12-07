package autoprop

import (
	"context"
	"testing"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"google.golang.org/protobuf/proto"
)

func TestPropertyValue(t *testing.T) {
	tests := []struct {
		key       string
		value     string
		assertTag func(t *testing.T, pv *commonv1.PropertyValue)
	}{
		{PropMobile, "true", assertBool(true)},
		{PropMobile, "false", assertBool(false)},
		{PropVerifiedBot, "true", assertBool(true)},
		{PropBot, "true", assertBool(true)},
		{PropBotScore, "99", assertInt(99)},
		{PropBotScore, "0", assertInt(0)},
		{PropScreenWidth, "390", assertInt(390)},
		{PropLatitude, "37.7749", assertDouble(37.7749)},
		{PropLongitude, "-122.4194", assertDouble(-122.4194)},
		{"$country", "US", assertString("US")},
	}

	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			got := PropertyValue(context.Background(), "test-project", tt.key, tt.value)
			tt.assertTag(t, got)
		})
	}
}

// TestPropertyValue_ParseFailureFallback pins the silent-fallback semantics:
// when a known typed key's value fails the typed parse, PropertyValue returns
// a StringValue with the original input. Callers observe the failure via the
// events.property_dropped_total counter (verified separately by metric tests).
func TestPropertyValue_ParseFailureFallback(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{PropBotScore, "not-a-number"},
		{PropLatitude, "34.5°N"},
		{PropMobile, "yes"},
		{PropBot, "yes"},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			got := PropertyValue(context.Background(), "test-project", tt.key, tt.value)
			if !got.HasStringValue() {
				t.Fatalf("expected StringValue fallback for %s=%q, got %v", tt.key, tt.value, got.WhichValue())
			}
			if value := got.GetStringValue(); value != tt.value {
				t.Fatalf("StringValue=%q, want %q", value, tt.value)
			}
		})
	}
}

// TestPropertyValue_BackgroundContext verifies non-production callers can use
// context.Background() — the OTel default meter is a no-op without an
// exporter, so seed/test paths can rely on this without setup.
func TestPropertyValue_BackgroundContext(t *testing.T) {
	got := PropertyValue(context.Background(), "", PropBotScore, "not-a-number")
	if !got.HasStringValue() {
		t.Fatalf("expected StringValue fallback, got %v", got.WhichValue())
	}
}

// TestString pins the coercion both sides of the promoted-column contract
// depend on: the SDK handler derives $channel/$pathname from this string while
// applyPromotedPropertyValue files that same value into the column, so a
// divergence here is a row whose derived columns describe a value the row does
// not contain. The ok result is the promote/skip decision — false must mean
// "no slot", never "empty slot", or a client-sent "" would stop reaching the
// column it belongs in.
func TestString(t *testing.T) {
	tests := []struct {
		name   string
		pv     *commonv1.PropertyValue
		want   string
		wantOK bool
	}{
		{"string", stringPV("US"), "US", true},
		{"empty string is present, not absent", stringPV(""), "", true},
		{"int", intPV(99), "99", true},
		{"negative int", intPV(-1), "-1", true},
		{"double", doublePV(37.7749), "37.7749", true},
		{"negative double", doublePV(-122.4194), "-122.4194", true},
		{"double renders without exponent padding", doublePV(390), "390", true},
		{"bool true", boolPV(true), "true", true},
		{"bool false", boolPV(false), "false", true},
		{"nil PropertyValue", nil, "", false},
		{"no slot set", &commonv1.PropertyValue{}, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := String(tt.pv)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("String() = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// TestStringRoundTripsPropertyValue ties String back to PropertyValue: the two
// are inverse directions of one mapping and live together so they cannot
// drift, so a typed key must survive the round trip byte-identical.
func TestStringRoundTripsPropertyValue(t *testing.T) {
	tests := []struct{ key, value string }{
		{PropBotScore, "99"},
		{PropScreenWidth, "390"},
		{PropMobile, "true"},
		{PropMobile, "false"},
		{PropLatitude, "37.7749"},
		{PropLongitude, "-122.4194"},
		{"$country", "US"},
	}

	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			got, ok := String(PropertyValue(context.Background(), "test-project", tt.key, tt.value))
			if !ok {
				t.Fatalf("String() reported no slot for a value PropertyValue just typed")
			}
			if got != tt.value {
				t.Errorf("round trip = %q, want %q", got, tt.value)
			}
		})
	}
}

func stringPV(s string) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{StringValue: proto.String(s)}.Build()
}

func intPV(i int64) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{IntValue: proto.Int64(i)}.Build()
}

func doublePV(f float64) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{DoubleValue: proto.Float64(f)}.Build()
}

func boolPV(b bool) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{BoolValue: proto.Bool(b)}.Build()
}

func assertBool(want bool) func(*testing.T, *commonv1.PropertyValue) {
	return func(t *testing.T, pv *commonv1.PropertyValue) {
		t.Helper()
		if !pv.HasBoolValue() {
			t.Fatalf("expected BoolValue, got %v", pv.WhichValue())
		}
		if got := pv.GetBoolValue(); got != want {
			t.Fatalf("BoolValue=%v, want %v", got, want)
		}
	}
}

func assertInt(want int64) func(*testing.T, *commonv1.PropertyValue) {
	return func(t *testing.T, pv *commonv1.PropertyValue) {
		t.Helper()
		if !pv.HasIntValue() {
			t.Fatalf("expected IntValue, got %v", pv.WhichValue())
		}
		if got := pv.GetIntValue(); got != want {
			t.Fatalf("IntValue=%d, want %d", got, want)
		}
	}
}

func assertDouble(want float64) func(*testing.T, *commonv1.PropertyValue) {
	return func(t *testing.T, pv *commonv1.PropertyValue) {
		t.Helper()
		if !pv.HasDoubleValue() {
			t.Fatalf("expected DoubleValue, got %v", pv.WhichValue())
		}
		if got := pv.GetDoubleValue(); got != want {
			t.Fatalf("DoubleValue=%v, want %v", got, want)
		}
	}
}

func assertString(want string) func(*testing.T, *commonv1.PropertyValue) {
	return func(t *testing.T, pv *commonv1.PropertyValue) {
		t.Helper()
		if !pv.HasStringValue() {
			t.Fatalf("expected StringValue, got %v", pv.WhichValue())
		}
		if got := pv.GetStringValue(); got != want {
			t.Fatalf("StringValue=%q, want %q", got, want)
		}
	}
}
