package lint

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

var deadcodeLine = regexp.MustCompile(`^(.+\.go):\d+:\d+: unreachable func: (.+)$`)

// checkDeadcode drops line numbers and groups by file so a knownFindings pin
// survives edits elsewhere in the file.
func checkDeadcode(root string) ([]string, error) {
	ctx := context.Background()
	bin, err := exec.CommandContext(ctx, "go", "tool", "-n", "deadcode").Output()
	if err != nil {
		return nil, fmt.Errorf("locating deadcode: %w", err)
	}
	cmd := exec.CommandContext(ctx, strings.TrimSpace(string(bin)), "-test", "./...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("deadcode: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var files []string
	funcs := map[string][]string{}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := deadcodeLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("deadcode: unexpected output %q", line)
		}
		if funcs[m[1]] == nil {
			files = append(files, m[1])
		}
		funcs[m[1]] = append(funcs[m[1]], m[2])
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, fmt.Sprintf("%s: unreachable: %s", f, strings.Join(funcs[f], ", ")))
	}
	return out, nil
}
