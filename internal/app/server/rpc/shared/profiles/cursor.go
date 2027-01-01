package profiles

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
)

// profileListCursor is a page token: the order it was issued under, the
// request's conditionDigest, and the key of the last person it returned, which
// the next page seeks past.
type profileListCursor struct {
	Order     coreprofiles.ListOrder
	Condition string
	Key       coreprofiles.ListKey
}

// profileListCursorVersion is the version encode writes. A token without one
// is version 1.
const profileListCursorVersion = 2

// profileListCursorJSON is a page token's wire form. Version 2 carries the
// whole order and key; the text is bytes, so a value that is not valid UTF-8
// comes back exactly. Version 1 was minted when the list only ran descending
// on a time: t is its key and s its sort, empty for create time.
type profileListCursorJSON struct {
	V         int                         `json:"v"`
	Sort      coreprofiles.ListSort       `json:"s"`
	Asc       bool                        `json:"a,omitempty"`
	Property  string                      `json:"p,omitempty"`
	Source    coreprofiles.PropertySource `json:"ps,omitempty"`
	Condition string                      `json:"e,omitempty"`
	HasValue  bool                        `json:"h,omitempty"`
	Int       int64                       `json:"k,omitempty"`
	IsText    bool                        `json:"x,omitempty"`
	Number    float64                     `json:"n,omitempty"`
	Text      []byte                      `json:"b,omitempty"`
	Time      time.Time                   `json:"t,omitzero"`
	ID        string                      `json:"i"`
}

// encode returns the cursor as a base64url-encoded JSON string for use as a page token.
func (c profileListCursor) encode() (string, error) {
	b, err := json.Marshal(profileListCursorJSON{
		V:         profileListCursorVersion,
		Sort:      c.Order.Sort,
		Asc:       c.Order.Ascending,
		Property:  c.Order.Property.Name,
		Source:    c.Order.Property.Source,
		Condition: c.Condition,
		HasValue:  c.Key.HasValue,
		Int:       c.Key.Int,
		IsText:    c.Key.IsText,
		Number:    c.Key.Number,
		Text:      []byte(c.Key.Text),
		ID:        c.Key.ID,
	})
	if err != nil {
		return "", fmt.Errorf("encode profile list cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// decodeProfileListCursor decodes a base64url-encoded JSON page token. It
// checks the token's form, not its order or condition: the handler refuses a
// token whose order or condition is not the request's.
func decodeProfileListCursor(token string) (profileListCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return profileListCursor{}, fmt.Errorf("invalid page token: %w", err)
	}
	var w profileListCursorJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return profileListCursor{}, fmt.Errorf("invalid page token: %w", err)
	}
	if w.ID == "" {
		return profileListCursor{}, errors.New("invalid page token: missing id")
	}
	switch w.V {
	case 0:
		return decodeProfileListCursorV1(w)
	case profileListCursorVersion:
		if len(w.Text) > coreprofiles.MaxListKeyTextBytes {
			return profileListCursor{}, fmt.Errorf("invalid page token: key text over %d bytes", coreprofiles.MaxListKeyTextBytes)
		}
		return profileListCursor{
			Order: coreprofiles.ListOrder{
				Sort:      w.Sort,
				Ascending: w.Asc,
				Property:  coreprofiles.ListProperty{Name: w.Property, Source: w.Source},
			},
			Condition: w.Condition,
			Key: coreprofiles.ListKey{
				ID:       w.ID,
				HasValue: w.HasValue,
				Int:      w.Int,
				IsText:   w.IsText,
				Number:   w.Number,
				Text:     string(w.Text),
			},
		}, nil
	default:
		return profileListCursor{}, fmt.Errorf("invalid page token: unknown version %d", w.V)
	}
}

// decodeProfileListCursorV1 reads a version 1 token, which the list still
// accepts so a client paging across the deploy resumes where it was. Its key
// is a time in epoch milliseconds, and it ran descending. Under an activity
// sort a person with no activity sorted on the epoch, so a token there is
// among the people with no value.
func decodeProfileListCursorV1(w profileListCursorJSON) (profileListCursor, error) {
	if w.Time.IsZero() {
		return profileListCursor{}, errors.New("invalid page token: missing time")
	}
	sort := w.Sort
	switch sort {
	case "":
		// Minted before the list took a sort, when every page was in create time order.
		sort = coreprofiles.ListSortCreateTime
	case coreprofiles.ListSortCreateTime, coreprofiles.ListSortFirstSeen, coreprofiles.ListSortLastSeen:
	case coreprofiles.ListSortLastPassiveEvent, coreprofiles.ListSortLastEvent,
		coreprofiles.ListSortPageviews, coreprofiles.ListSortTotalEvents, coreprofiles.ListSortSessions,
		coreprofiles.ListSortProperty, coreprofiles.ListSortEventCount, coreprofiles.ListSortEventValue:
		return profileListCursor{}, fmt.Errorf("invalid page token: version 1 never carried sort %q", sort)
	default:
		return profileListCursor{}, fmt.Errorf("invalid page token: unknown sort %q", sort)
	}
	key := w.Time.UnixMilli()
	return profileListCursor{
		Order: coreprofiles.ListOrder{Sort: sort},
		Key: coreprofiles.ListKey{
			ID:       w.ID,
			HasValue: sort == coreprofiles.ListSortCreateTime || key != 0,
			Int:      key,
		},
	}, nil
}
