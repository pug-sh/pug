package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
)

var (
	// Apple never gave an iPhone, iPad or iPod identifier to two models, so two names
	// for one means the cleanup below missed a variant.
	mobileIdentifier = regexp.MustCompile(`^(?:iPhone|iPad|iPod)\d+,\d+$`)
	// Apple did reuse Mac identifiers: MacBookAir7,2 is the 2015 and the 2017 MacBook Air.
	macIdentifier = regexp.MustCompile(`^(?:Mac|MacBook|MacBookAir|MacBookPro|MacPro|Macmini|iMac|iMacPro|VirtualMac)\d+,\d+$`)
	connectivity  = regexp.MustCompile(` Wi-Fi(?: \+ (?:Cellular|3G))?\b| Cellular\b`)
	// The carrier, region or storage size that tells one model's variants apart.
	variant = regexp.MustCompile(` \((?:CDMA|GSM|Global|US|China mainland|MM|VZ|TD-LTE|(?:\d+ or )?\d+ ?TB)\)$`)
)

type appleDevice struct {
	Name       string      `json:"name"`
	Identifier identifiers `json:"identifier"`
	Internal   bool        `json:"internal"`
}

// identifiers reads AppleDB's identifier, which is one string or a list.
type identifiers []string

func (ids *identifiers) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*ids = identifiers{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(ids))
}

// appleNames names the iPhone, iPad, iPod and Mac identifiers in AppleDB's
// deviceFiles/. It skips what AppleDB marks internal, such as prototypes that never
// shipped, and leaves out a Mac identifier AppleDB gives two names.
func appleNames(fsys fs.FS) ([]entry, error) {
	names := map[string]string{}
	// Kept apart from names, so a third file repeating the first name can't bring an
	// identifier back.
	reused := map[string]bool{}
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		b, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		var dev appleDevice
		if err := json.Unmarshal(b, &dev); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		name := clean(variant.ReplaceAllString(connectivity.ReplaceAllString(dev.Name, ""), ""))
		if dev.Internal || name == "" {
			return nil
		}
		for _, id := range dev.Identifier {
			mac := macIdentifier.MatchString(id)
			if !mac && !mobileIdentifier.MatchString(id) {
				continue
			}
			if prev, ok := names[id]; ok && prev != name {
				if !mac {
					return fmt.Errorf("%s is both %q and %q", id, prev, name)
				}
				reused[id] = true
			}
			names[id] = name
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]entry, 0, len(names))
	for id, name := range names {
		if !reused[id] {
			out = append(out, entry{key: id, name: name})
		}
	}
	slices.SortFunc(out, compareKeys)
	return out, nil
}
