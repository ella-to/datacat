package source

import (
	"os"
	"strings"
	"testing"
	"time"
)

// DATACAT_GEN=path go test ./internal/source -run TestGenerate writes demo logs.
func TestGenerate(t *testing.T) {
	path := os.Getenv("DATACAT_GEN")
	if path == "" {
		t.Skip("set DATACAT_GEN to write a demo log")
	}
	lines := DemoLines(200000, 3*time.Hour)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
