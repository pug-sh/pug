package readback

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/pug-sh/pug/internal/sdkcompat/expect"
)

// ReadProfiles reads the traits of the project's live profiles with the given external IDs,
// keyed by external ID. A profile not stored, or deleted, is missing from the map: the profiles
// table keeps a deleted row's last version, marked, so the read API's filter is repeated here.
// Numbers stay json.Number, written as stored. The table types a trait it can, an RFC 3339
// string as a DateTime, so the read asks for DateTimes in ISO 8601, which writes one back in RFC
// 3339 in UTC, as the read API shows it.
func ReadProfiles(ctx context.Context, s Stores, externalIDs []string) (map[string]map[string]any, error) {
	out := make(map[string]map[string]any, len(externalIDs))
	if len(externalIDs) == 0 {
		return out, nil
	}
	rows, err := s.CH.Query(ctx, `select external_id, toJSONString(properties) from profiles final `+
		`where project_id = ? and external_id in ? and is_deleted = 0 `+
		`settings date_time_output_format = 'iso'`, s.ProjectID, externalIDs)
	if err != nil {
		return nil, fmt.Errorf("read profiles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, doc string
		if err := rows.Scan(&id, &doc); err != nil {
			return nil, fmt.Errorf("read profiles: %w", err)
		}
		dec := json.NewDecoder(strings.NewReader(doc))
		dec.UseNumber()
		var traits map[string]any
		if err := dec.Decode(&traits); err != nil {
			return nil, fmt.Errorf("read profile %s: %w", id, err)
		}
		out[id] = traits
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read profiles: %w", err)
	}
	return out, nil
}

// CompareProfile holds a stored profile's properties, as ReadProfiles reads them, to the traits
// an identify set, and returns each difference. It judges a trait as the hosted check does
// (expect.SameTrait), and a capture passed that check before its replay: the properties need
// hold only the traits set, a number as the same double, since a trait carries no other number,
// and an RFC 3339 string as the same instant, whatever zone the profiles table writes it in.
func CompareProfile(sent expect.Identify, props map[string]any) []string {
	var problems []string
	traits := sent.Traits.GetFields()
	for _, k := range slices.Sorted(maps.Keys(traits)) {
		v, has := props[k]
		var got *structpb.Value // nil for a trait not stored
		var err error
		if has {
			got, err = structpb.NewValue(v) // fails on a number beyond a double
		}
		if err == nil && expect.SameTrait(traits[k], got) {
			continue
		}
		stored := "none"
		if has {
			stored = render(v)
		}
		problems = append(problems, fmt.Sprintf("properties%s: want %s; stored %s", bracket(k), render(traits[k].AsInterface()), stored))
	}
	return problems
}

// render writes a trait, or a property as stored, in JSON.
func render(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
