package dlq

import "testing"

func TestOneLine(t *testing.T) {
	for reason, want := range map[string]string{
		"validation error: session_id: must be a valid UUID":                                   "session_id: must be a valid UUID",
		"validation errors:\n - event_id: must be a valid UUID\n - session_id: must be a UUID": "event_id: must be a valid UUID; session_id: must be a UUID",
		"code: 16, message: No such column page_kind in table pug.events\n":                    "code: 16, message: No such column page_kind in table pug.events ",
		`clickhouse [Append]: value her address
 cannot be stored in variant column Variant(Bool) with requested type String`: "clickhouse [Append]: a value cannot be stored in variant column Variant(Bool) with requested type String",
		`send batch: code: 117, message: Cannot parse JSON object here: {"email":"her address","n":{"n":{"n`:                                                                                          "send batch: code: 117, message: Cannot parse JSON object",
		`upsert: failed to encode args[2]: unable to encode map[string]interface {}{"email":"her address into text format", "age":NaN} into text format for jsonb (OID 3802): unsupported value: NaN`: "upsert: failed to encode args[2]: unable to encode a value into text format for jsonb (OID 3802): unsupported value: NaN",
	} {
		if got := OneLine(reason); got != want {
			t.Errorf("OneLine(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestNum(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 310552: "310,552", 1234567: "1,234,567"} {
		if got := Num(n); got != want {
			t.Errorf("Num(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestNumberList(t *testing.T) {
	numbers := make([]uint64, 12)
	for i := range numbers {
		numbers[i] = uint64(len(numbers) - 1 - i)
	}
	if got, want := NumberList(numbers), "?, 1, 2, 3, 4, 5, 6, 7, 8, 9 and 2 more"; got != want {
		t.Errorf("NumberList = %q, want %q", got, want)
	}
}
