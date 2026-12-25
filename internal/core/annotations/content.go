package annotations

import (
	"regexp"
	"strings"
	"unicode"
)

// uuidShape matches a UUID.
var uuidShape = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// machineRun is how many letters and digits in a row, both among them, make an
// id one that only a machine reads.
const machineRun = 12

// ReadableID reports whether a person can read id, which an app gave some of its
// content: it isn't a UUID, and has no machineRun letters and digits in a row
// with both among them.
func ReadableID(id string) bool {
	if uuidShape.MatchString(id) {
		return false
	}
	for _, run := range strings.FieldsFunc(id, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) }) {
		if len([]rune(run)) >= machineRun && strings.ContainsFunc(run, unicode.IsLetter) && strings.ContainsFunc(run, unicode.IsDigit) {
			return false
		}
	}
	return true
}
