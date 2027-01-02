package expect

import (
	"time"

	"google.golang.org/protobuf/types/known/structpb"
)

// SameTrait reports whether got, a profile property as the read API or the profiles table shows
// it, shows a trait as sent: a number as the same number, a string as the same string or the same
// RFC 3339 instant, and a struct as one holding the same fields. A null trait may also be gone.
// The hosted check and the replay both judge a trait by it: a capture reaches the replay only once
// the hosted check passed it, so a trait the replay fails is one the server stores differently.
func SameTrait(sent, got *structpb.Value) bool {
	switch s := sent.GetKind().(type) {
	case *structpb.Value_NullValue:
		_, null := got.GetKind().(*structpb.Value_NullValue)
		return got == nil || null
	case *structpb.Value_NumberValue:
		g, ok := got.GetKind().(*structpb.Value_NumberValue)
		return ok && g.NumberValue == s.NumberValue
	case *structpb.Value_StringValue:
		g, ok := got.GetKind().(*structpb.Value_StringValue)
		if !ok {
			return false
		}
		t, err := time.Parse(time.RFC3339Nano, s.StringValue)
		return g.StringValue == s.StringValue || err == nil && SameInstant(t, g.StringValue)
	case *structpb.Value_BoolValue:
		g, ok := got.GetKind().(*structpb.Value_BoolValue)
		return ok && g.BoolValue == s.BoolValue
	case *structpb.Value_StructValue:
		g, ok := got.GetKind().(*structpb.Value_StructValue)
		if !ok {
			return false
		}
		for k, v := range s.StructValue.GetFields() {
			if !SameTrait(v, g.StructValue.GetFields()[k]) {
				return false
			}
		}
		return true
	case *structpb.Value_ListValue:
		g, ok := got.GetKind().(*structpb.Value_ListValue)
		if !ok || len(g.ListValue.GetValues()) != len(s.ListValue.GetValues()) {
			return false
		}
		for i, v := range s.ListValue.GetValues() {
			if !SameTrait(v, g.ListValue.GetValues()[i]) {
				return false
			}
		}
		return true
	}
	return false
}

// SameInstant reports whether s is an RFC 3339 time in the same millisecond as t.
func SameInstant(t time.Time, s string) bool {
	g, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && millis(t) == millis(g)
}

// millis is t in Unix milliseconds, truncated toward zero, as the ClickHouse driver stores a
// DateTime64(3).
func millis(t time.Time) int64 {
	ms := t.UnixMilli() // rounds down
	if t.Unix() < 0 && t.Nanosecond()%1e6 != 0 {
		ms++
	}
	return ms
}
