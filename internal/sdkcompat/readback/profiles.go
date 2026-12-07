package readback

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ReadProfiles reads the traits of the project's live profiles with the given external IDs,
// keyed by external ID. A profile not stored, or deleted, is missing from the map: the profiles
// table keeps a deleted row's last version, marked, so the read API's filter is repeated here.
// Numbers stay json.Number, so a 64-bit trait compares exactly.
func ReadProfiles(ctx context.Context, s Stores, externalIDs []string) (map[string]map[string]any, error) {
	out := make(map[string]map[string]any, len(externalIDs))
	if len(externalIDs) == 0 {
		return out, nil
	}
	rows, err := s.CH.Query(ctx, `select external_id, toJSONString(properties) from profiles final `+
		`where project_id = ? and external_id in ? and is_deleted = 0`, s.ProjectID, externalIDs)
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
