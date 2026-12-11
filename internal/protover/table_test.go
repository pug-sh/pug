package protover

import (
	"os"
	"testing"
)

func TestRenderTableGolden(t *testing.T) {
	want, err := os.ReadFile("testdata/table.proto")
	if err != nil {
		t.Fatal(err)
	}
	got := RenderTable(golden, "2024", "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1;protocolv1")
	if string(got) != string(want) {
		t.Errorf("RenderTable:\n%s\nwant:\n%s", got, want)
	}
}
